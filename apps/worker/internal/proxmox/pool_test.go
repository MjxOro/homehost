package proxmox

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

// seedTemplate seeds a stopped template guest on a mock node.
func seedTemplate(m *mockPVE, node, kind string, vmid int, name string) {
	m.seedGuest(resource{
		Type:     kind,
		Node:     node,
		VMID:     vmid,
		Name:     name,
		Status:   "stopped",
		Template: 1,
		MaxDisk:  8 << 30,
	})
}

func nodeClient(t *testing.T, m *mockPVE, node string) *Client {
	t.Helper()
	return m.newClient(t, func(cfg *Config) {
		cfg.Node = node
	})
}

// newOfflinePVE starts a TLS server that immediately fails every request with
// a 503 so the node is treated as unreachable by the pool.
func newOfflinePVE(t *testing.T, node string) *Client {
	t.Helper()
	m := newMockPVE(t)
	m.mu.Lock()
	m.overrideHandler = func(w http.ResponseWriter, _ *http.Request) bool {
		writePVEError(w, http.StatusServiceUnavailable, "node offline", nil)
		return true
	}
	m.mu.Unlock()
	return nodeClient(t, m, node)
}

func TestNewPoolValidation(t *testing.T) {
	pve := newMockPVE(t)
	c := pve.newClient(t, nil)

	if _, err := NewPool(nil, nil); err == nil {
		t.Fatal("NewPool(nil) succeeded, want error")
	}
	if _, err := NewPool([]PoolNode{{Client: nil}}, nil); err == nil {
		t.Fatal("NewPool with nil Client succeeded, want error")
	}
	if _, err := NewPool([]PoolNode{{Client: c}, {Client: c}}, nil); err == nil {
		t.Fatal("NewPool with duplicate node names succeeded, want error")
	}
	if _, err := NewPool([]PoolNode{{Client: c, MaxMemoryMB: -1}}, nil); err == nil {
		t.Fatal("NewPool with negative MaxMemoryMB succeeded, want error")
	}

	pool, err := NewPool([]PoolNode{{Client: c, Weight: 0}}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if pool.nodes[0].Weight != 1 {
		t.Fatalf("default Weight = %d, want 1", pool.nodes[0].Weight)
	}
	if pool.Capabilities().Name != "proxmox" {
		t.Fatalf("Capabilities().Name = %q, want proxmox", pool.Capabilities().Name)
	}
}

func TestPoolEnsureProjectSurvivesOfflineNode(t *testing.T) {
	primaryPVE := newMockPVE(t)
	primary := nodeClient(t, primaryPVE, "pve1")
	offline := newOfflinePVE(t, "gaming-pve")

	var logs bytes.Buffer
	pool, err := NewPool([]PoolNode{{Client: primary}, {Client: offline}}, log.New(&logs, "", 0))
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if err := pool.EnsureProject(context.Background(), "tenant-alice"); err != nil {
		t.Fatalf("EnsureProject with one offline node failed: %v", err)
	}
	if _, ok := primaryPVE.pools["tenant-alice"]; !ok {
		t.Fatal("primary node did not create tenant-alice pool")
	}
	if !strings.Contains(logs.String(), "gaming-pve") {
		t.Fatalf("logs = %q, want offline node warning", logs.String())
	}

	// All nodes offline must return a combined error.
	offlinePool, err := NewPool([]PoolNode{{Client: offline}, {Client: newOfflinePVE(t, "other-pve")}}, nil)
	if err != nil {
		t.Fatalf("NewPool(all offline): %v", err)
	}
	if err := offlinePool.EnsureProject(context.Background(), "tenant-alice"); err == nil {
		t.Fatal("EnsureProject succeeded with all nodes offline, want error")
	}
}

func TestPoolLaunchSpreadsByUtilization(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	gamingPVE := newMockPVE(t)
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	seedTemplate(gamingPVE, "gaming-pve", "lxc", 9001, "homehost-ubuntu-2404-container")
	// Primary already has running guests; gaming node is empty.
	primaryPVE.seedGuest(resource{
		Type: "qemu", Node: "pve1", VMID: 500, Name: "other-vm",
		Status: "running", MaxMem: 12 << 30,
	})
	// Gaming node is standalone: different templates map.
	gaming := gamingPVE.newClient(t, func(cfg *Config) {
		cfg.Node = "gaming-pve"
		cfg.Templates = map[string]string{
			"homehost/ubuntu-24.04/container": "homehost-ubuntu-2404-container",
		}
	})
	primary := nodeClient(t, primaryPVE, "pve1")

	pool, err := NewPool([]PoolNode{
		{Client: primary, MaxMemoryMB: 0, Weight: 1},
		{Client: gaming, MaxMemoryMB: 12288, Weight: 1},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	spec := worker.LaunchSpec{
		Image:     "homehost/ubuntu-24.04/container",
		MemoryMiB: 1024,
	}
	// First launch must land on the empty gaming node (0% utilization).
	if err := pool.Launch(ctx, "tenant-alice", "req-spread1", spec); err != nil {
		t.Fatalf("Launch 1: %v", err)
	}
	if _, ok := gamingPVE.guestSnapshot(10000); !ok {
		t.Fatal("Launch 1 did not land on empty gaming-pve node")
	}
	if _, ok := primaryPVE.guestSnapshot(10000); ok {
		t.Fatal("Launch 1 unexpectedly landed on busy primary node")
	}

	// Mark the gaming guest running at 6 GiB: gaming utilization is
	// 6144/12288 = 50%, primary is 12288/65536 = 18.75% (uncapped default
	// capacity), so the next launch must return to primary.
	gamingPVE.mu.Lock()
	gamingPVE.guests[10000].res.Status = "running"
	gamingPVE.guests[10000].res.MaxMem = 6 << 30
	gamingPVE.mu.Unlock()

	if err := pool.Launch(ctx, "tenant-alice", "req-spread2", spec); err != nil {
		t.Fatalf("Launch 2: %v", err)
	}
	if _, ok := primaryPVE.guestSnapshot(10000); !ok {
		t.Fatal("Launch 2 did not return to primary node once gaming utilization rose")
	}

	// Re-launching an existing instance must delegate to its owning node
	// (gaming-pve), never create a copy on primary.
	if err := pool.Launch(ctx, "tenant-alice", "req-spread1", spec); err != nil {
		t.Fatalf("idempotent re-launch of req-spread1: %v", err)
	}
	onGaming := 0
	for _, vmid := range []int{10000, 10001} {
		if g, ok := gamingPVE.guestSnapshot(vmid); ok && g.res.Name == "req-spread1" {
			onGaming++
		}
	}
	if onGaming != 2 {
		t.Fatalf("re-launch did not delegate to gaming-pve (req-spread1 guests on gaming = %d, want 2)", onGaming)
	}
	for _, vmid := range []int{10000, 10001} {
		if g, ok := primaryPVE.guestSnapshot(vmid); ok && g.res.Name == "req-spread1" {
			t.Fatalf("re-launch unexpectedly created req-spread1 on primary at vmid %d", vmid)
		}
	}
}

func TestPoolLaunchRespectsMaxMemoryCap(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	gamingPVE := newMockPVE(t)
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	seedTemplate(gamingPVE, "gaming-pve", "lxc", 9001, "homehost-ubuntu-2404-container")
	// Gaming node has 10 GiB used against a 12 GiB cap (only 2 GiB free).
	gamingPVE.seedGuest(resource{
		Type: "qemu", Node: "gaming-pve", VMID: 600, Name: "gpu-passthrough-vm",
		Status: "running", MaxMem: 10 << 30,
	})
	// Primary has plenty of room.
	primaryPVE.seedGuest(resource{
		Type: "lxc", Node: "pve1", VMID: 700, Name: "existing",
		Pool: "tenant-other", Status: "running", Tags: "homehost", MaxMem: 2 << 30,
	})

	pool, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1"), MaxMemoryMB: 16384},
		{Client: nodeClient(t, gamingPVE, "gaming-pve"), MaxMemoryMB: 12288},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	// Request 4 GiB: gaming (0% free enough? 10+4=14 > 12) is skipped even
	// though its utilization (10/12) is higher than primary's (2/16).
	if err := pool.Launch(ctx, "tenant-bob", "req-cap1", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", MemoryMiB: 4096,
	}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if _, ok := primaryPVE.guestSnapshot(10000); !ok {
		t.Fatal("Launch did not place guest on node with room")
	}
	if _, ok := gamingPVE.guestSnapshot(10000); ok {
		t.Fatal("Launch placed guest on over-capacity gaming node")
	}

	// A request that fits on neither node returns a capacity error.
	if err := pool.Launch(ctx, "tenant-bob", "req-cap2", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", MemoryMiB: 15000,
	}); err == nil || !strings.Contains(err.Error(), "insufficient memory capacity") {
		t.Fatalf("expected capacity error, got %v", err)
	}
}

func TestPoolLaunchGPURouting(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	gamingPVE := newMockPVE(t)
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	seedTemplate(gamingPVE, "gaming-pve", "lxc", 9001, "homehost-ubuntu-2404-container")
	seedTemplate(gamingPVE, "gaming-pve", "lxc", 9002, "homehost-ubuntu-2404-container-gpu")

	pool, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1"), GPU: false},
		{Client: nodeClient(t, gamingPVE, "gaming-pve"), GPU: true},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	// GPU launch must go to gaming-pve even though primary is less utilized.
	if err := pool.Launch(ctx, "tenant-gpu", "req-gpu1", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", GPU: true, MemoryMiB: 2048,
	}); err != nil {
		t.Fatalf("GPU Launch: %v", err)
	}
	if _, ok := gamingPVE.guestSnapshot(10000); !ok {
		t.Fatal("GPU launch did not land on GPU node")
	}
	if _, ok := primaryPVE.guestSnapshot(10000); ok {
		t.Fatal("GPU launch landed on non-GPU node")
	}

	// When the only GPU-capable node is offline, GPU launch fails with a
	// clear error rather than silently placing on primary.
	offlineGaming := newOfflinePVE(t, "gaming-pve")
	poolOffline, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1"), GPU: false},
		{Client: offlineGaming, GPU: true},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	err = poolOffline.Launch(ctx, "tenant-gpu", "req-gpu2", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", GPU: true, MemoryMiB: 2048,
	})
	if err == nil || !strings.Contains(err.Error(), "no GPU-capable Proxmox node") {
		t.Fatalf("expected GPU-unavailable error, got %v", err)
	}

	// Non-GPU launch still works while the GPU node is offline.
	if err := poolOffline.Launch(ctx, "tenant-gpu", "req-plain", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", MemoryMiB: 2048,
	}); err != nil {
		t.Fatalf("plain launch with offline GPU node: %v", err)
	}

	// GPU template missing on a GPU-capable node wraps ErrImageMissing.
	noGpuTemplate := newMockPVE(t)
	seedTemplate(noGpuTemplate, "gaming-pve", "lxc", 9001, "homehost-ubuntu-2404-container")
	poolNoTmpl, err := NewPool([]PoolNode{
		{Client: nodeClient(t, noGpuTemplate, "gaming-pve"), GPU: true},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	err = poolNoTmpl.Launch(ctx, "tenant-gpu", "req-gpu3", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", GPU: true, MemoryMiB: 2048,
	})
	if !errors.Is(err, worker.ErrImageMissing) {
		t.Fatalf("missing GPU template err = %v, want ErrImageMissing", err)
	}
}

func TestPoolLaunchTemplateMissingAllNodes(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	gamingPVE := newMockPVE(t)
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	seedTemplate(gamingPVE, "gaming-pve", "lxc", 9001, "homehost-ubuntu-2404-container")
	pool, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1")},
		{Client: nodeClient(t, gamingPVE, "gaming-pve")},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	err = pool.Launch(ctx, "tenant-x", "req-vm1", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/vm", VM: true, MemoryMiB: 2048,
	})
	if !errors.Is(err, worker.ErrImageMissing) {
		t.Fatalf("missing VM template err = %v, want ErrImageMissing", err)
	}
}

func TestPoolLaunchSurvivesOfflineSecondary(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	offline := newOfflinePVE(t, "gaming-pve")
	pool, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1")},
		{Client: offline},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	if err := pool.Launch(ctx, "tenant-alice", "req-off1", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", MemoryMiB: 1024,
	}); err != nil {
		t.Fatalf("Launch with offline secondary: %v", err)
	}
	if _, ok := primaryPVE.guestSnapshot(10000); !ok {
		t.Fatal("launch did not land on primary while secondary offline")
	}

	exists, err := pool.Exists(ctx, "tenant-alice", "req-off1")
	if err != nil || !exists {
		t.Fatalf("Exists = (%v, %v), want (true, nil)", exists, err)
	}
	state, err := pool.State(ctx, "tenant-alice", "req-off1")
	if err != nil || state.Status != "Running" {
		t.Fatalf("State = (%+v, %v), want Running", state, err)
	}
	if err := pool.SetPower(ctx, "tenant-alice", "req-off1", "stop"); err != nil {
		t.Fatalf("SetPower stop: %v", err)
	}
	if err := pool.Delete(ctx, "tenant-alice", "req-off1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	g, ok := primaryPVE.guestSnapshot(10000)
	if !ok || !g.deleted {
		t.Fatal("guest was not deleted on primary node")
	}
}

func TestPoolDoesNotFalseNotFoundWhenNodeUnreachable(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	offline := newOfflinePVE(t, "gaming-pve")
	pool, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1")},
		{Client: offline},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	// Guest is not on online primary and offline node might hold it.
	if _, err := pool.State(ctx, "tenant-alice", "req-missing"); errors.Is(err, worker.ErrNotFound) {
		t.Fatalf("State returned ErrNotFound while a node was unreachable: %v", err)
	} else if err == nil {
		t.Fatal("State succeeded for missing guest, want error")
	}
	if exists, err := pool.Exists(ctx, "tenant-alice", "req-missing"); err == nil {
		t.Fatalf("Exists = (%v, nil), want error while node unreachable", exists)
	}
	if err := pool.Delete(ctx, "tenant-alice", "req-missing"); errors.Is(err, worker.ErrNotFound) {
		t.Fatalf("Delete returned ErrNotFound while a node was unreachable: %v", err)
	} else if err == nil {
		t.Fatal("Delete succeeded for missing guest, want error")
	}

	// When all nodes are reachable and the guest is absent, ErrNotFound is correct.
	otherPVE := newMockPVE(t)
	poolOnline, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1")},
		{Client: nodeClient(t, otherPVE, "gaming-pve")},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if exists, err := poolOnline.Exists(ctx, "tenant-alice", "req-missing"); err != nil || exists {
		t.Fatalf("Exists(all online, missing) = (%v, %v), want (false, nil)", exists, err)
	}
	if _, err := poolOnline.State(ctx, "tenant-alice", "req-missing"); !errors.Is(err, worker.ErrNotFound) {
		t.Fatalf("State(all online, missing) err = %v, want ErrNotFound", err)
	}
	if err := poolOnline.Delete(ctx, "tenant-alice", "req-missing"); !errors.Is(err, worker.ErrNotFound) {
		t.Fatalf("Delete(all online, missing) err = %v, want ErrNotFound", err)
	}
}

func TestPoolRoutesOperationsToSecondaryNode(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	gamingPVE := newMockPVE(t)
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	seedTemplate(gamingPVE, "gaming-pve", "lxc", 9001, "homehost-ubuntu-2404-container")
	// Seed a running QEMU guest on the secondary node with QGA files.
	gamingPVE.seedGuest(resource{
		Type: "qemu", Node: "gaming-pve", VMID: 10050, Name: "req-qga",
		Pool: "tenant-gqa", Status: "running", Tags: "homehost", MaxMem: 2 << 30,
	})
	gamingPVE.setGuestQGANet(10050, 0, []qgaInterface{
		{Name: "eth0", HardwareAddress: "aa:bb:cc:dd:ee:01", IPAddresses: []qgaIPAddress{
			{IPAddress: "10.10.0.50", IPAddressType: "ipv4"},
		}},
	})
	gamingPVE.mu.Lock()
	gamingPVE.qgaFiles["/etc/homehost-test"] = &mockQGAFile{data: []byte("hello"), mode: "0644"}
	gamingPVE.mu.Unlock()

	pool, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1")},
		{Client: nodeClient(t, gamingPVE, "gaming-pve")},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	// Cold cache: every operation must scan and find the guest on gaming-pve.
	state, err := pool.State(ctx, "tenant-gqa", "req-qga")
	if err != nil || state.Status != "Running" {
		t.Fatalf("State = (%+v, %v), want Running", state, err)
	}
	if state.IPv4 != "10.10.0.50" {
		t.Fatalf("State.IPv4 = %q, want 10.10.0.50", state.IPv4)
	}
	if err := pool.SetPower(ctx, "tenant-gqa", "req-qga", "stop"); err != nil {
		t.Fatalf("SetPower stop: %v", err)
	}
	g, _ := gamingPVE.guestSnapshot(10050)
	if g.res.Status != "stopped" {
		t.Fatalf("guest status on gaming-pve = %q, want stopped", g.res.Status)
	}
	if err := pool.SetPower(ctx, "tenant-gqa", "req-qga", "start"); err != nil {
		t.Fatalf("SetPower start: %v", err)
	}

	// ReadFile and WriteFile route via QGA on the owning node.
	data, truncated, err := pool.ReadFile(ctx, "tenant-gqa", "req-qga", "/etc/homehost-test", 1024)
	if err != nil || truncated || string(data) != "hello" {
		t.Fatalf("ReadFile = (%q, %v, %v), want hello", data, truncated, err)
	}
	if err := pool.WriteFile(ctx, "tenant-gqa", "req-qga", "/etc/homehost-new", []byte("world"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got, ok := gamingPVE.qgaFileSnapshot("/etc/homehost-new"); !ok || string(got.data) != "world" {
		t.Fatalf("WriteFile did not reach gaming-pve QGA file store: ok=%v data=%q", ok, got.data)
	}

	// Exec and Run resolve the owning node first.
	execRes := pool.Exec(ctx, "tenant-gqa", "req-qga", []string{"/bin/true"}, 2*time.Second)
	if execRes.ExitCode == nil || *execRes.ExitCode != 0 {
		t.Fatalf("Exec = %+v, want exit 0", execRes)
	}
	runRes := pool.Run(ctx, "tenant-gqa", "req-qga", worker.RunSpec{Argv: []string{"/bin/true"}, Timeout: 2 * time.Second})
	if runRes.Err != nil || runRes.ExitCode == nil || *runRes.ExitCode != 0 {
		t.Fatalf("Run = %+v, want exit 0", runRes)
	}

	// Exec/Run on a missing guest return failure results, not panics.
	if res := pool.Exec(ctx, "tenant-gqa", "req-absent", []string{"/bin/true"}, time.Second); res.ExitCode != nil || !strings.Contains(res.Output, "not found") {
		t.Fatalf("Exec missing = %+v, want not-found output", res)
	}
	if res := pool.Run(ctx, "tenant-gqa", "req-absent", worker.RunSpec{Argv: []string{"/bin/true"}}); res.Err == nil || !errors.Is(res.Err, worker.ErrNotFound) {
		t.Fatalf("Run missing = %+v, want ErrNotFound", res)
	}

	// Delete routes to the secondary node and evicts cache.
	if err := pool.Delete(ctx, "tenant-gqa", "req-qga"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	g, _ = gamingPVE.guestSnapshot(10050)
	if !g.deleted {
		t.Fatal("guest was not deleted on gaming-pve")
	}
	if _, ok := pool.cache["tenant-gqa/req-qga"]; ok {
		t.Fatal("cache entry was not evicted after Delete")
	}
}

func TestPoolCachedNodeDispatch(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	gamingPVE := newMockPVE(t)
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	seedTemplate(gamingPVE, "gaming-pve", "lxc", 9001, "homehost-ubuntu-2404-container")
	// Force launch onto the gaming node (primary busy).
	primaryPVE.seedGuest(resource{
		Type: "qemu", Node: "pve1", VMID: 500, Name: "busy",
		Status: "running", MaxMem: 48 << 30,
	})
	pool, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1")},
		{Client: nodeClient(t, gamingPVE, "gaming-pve"), MaxMemoryMB: 16384},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if err := pool.Launch(ctx, "tenant-cache", "req-cache1", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", MemoryMiB: 1024,
	}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if idx, ok := pool.cachedNode("tenant-cache", "req-cache1"); !ok || idx != 1 {
		t.Fatalf("cache after Launch = (%d, %v), want (1, true)", idx, ok)
	}
	// Cache hit path for State.
	if state, err := pool.State(ctx, "tenant-cache", "req-cache1"); err != nil || state.Status != "Running" {
		t.Fatalf("State = (%+v, %v), want Running", state, err)
	}

	// Simulate a restart: fresh pool with an empty cache must find the guest
	// on the secondary node via scan.
	fresh, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1")},
		{Client: nodeClient(t, gamingPVE, "gaming-pve")},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool fresh: %v", err)
	}
	if state, err := fresh.State(ctx, "tenant-cache", "req-cache1"); err != nil || state.Status != "Running" {
		t.Fatalf("fresh State = (%+v, %v), want Running", state, err)
	}
	if idx, ok := fresh.cachedNode("tenant-cache", "req-cache1"); !ok || idx != 1 {
		t.Fatalf("cache after fresh scan = (%d, %v), want (1, true)", idx, ok)
	}
}

func TestPoolCachedNodeUnreachableFailsClosed(t *testing.T) {
	ctx := context.Background()
	primaryPVE := newMockPVE(t)
	offline := newOfflinePVE(t, "gaming-pve")
	seedTemplate(primaryPVE, "pve1", "lxc", 9001, "homehost-ubuntu-2404-container")
	pool, err := NewPool([]PoolNode{
		{Client: nodeClient(t, primaryPVE, "pve1")},
		{Client: offline},
	}, nil)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	// Seed the cache pointing at the offline node.
	pool.setCached("tenant-cache", "req-offline", 1)
	if _, err := pool.State(ctx, "tenant-cache", "req-offline"); err == nil {
		t.Fatal("State succeeded on cached offline node, want error")
	}
	if err := pool.Launch(ctx, "tenant-cache", "req-offline", worker.LaunchSpec{
		Image: "homehost/ubuntu-24.04/container", MemoryMiB: 1024,
	}); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("Launch on cached offline node err = %v, want unreachable error", err)
	}
	if _, ok := primaryPVE.guestSnapshot(10000); ok {
		t.Fatal("Launch created a duplicate guest on primary while cached node was unreachable")
	}
}

func TestNodeUsageFiltersAndMemory(t *testing.T) {
	pve := newMockPVE(t)
	pve.seedGuest(resource{
		Type: "lxc", Node: "pve1", VMID: 9001, Name: "tmpl-ct",
		Status: "stopped", Template: 1, MaxMem: 8 << 30,
	})
	// Template inside tenant range must not count as usable.
	pve.seedGuest(resource{
		Type: "lxc", Node: "pve1", VMID: 10001, Name: "bad-tmpl",
		Status: "stopped", Template: 1,
	})
	// Running non-homehost guest counts toward host memory.
	pve.seedGuest(resource{
		Type: "qemu", Node: "pve1", VMID: 200, Name: "other",
		Status: "running", MaxMem: 4 << 30,
	})
	// Stopped guest does not count.
	pve.seedGuest(resource{
		Type: "lxc", Node: "pve1", VMID: 10002, Name: "stopped",
		Pool: "tenant-a", Status: "stopped", Tags: "homehost", MaxMem: 2 << 30,
	})
	// Guest on a different node is ignored.
	pve.seedGuest(resource{
		Type: "lxc", Node: "pve2", VMID: 10003, Name: "elsewhere",
		Pool: "tenant-a", Status: "running", Tags: "homehost", MaxMem: 2 << 30,
	})
	// Running homehost guest on pve1 counts.
	pve.seedGuest(resource{
		Type: "lxc", Node: "pve1", VMID: 10004, Name: "req-a",
		Pool: "tenant-a", Status: "running", Tags: "homehost", MaxMem: 1 << 30,
	})

	c := nodeClient(t, pve, "pve1")
	usage, err := c.NodeUsage(context.Background())
	if err != nil {
		t.Fatalf("NodeUsage: %v", err)
	}
	if usage.Node != "pve1" {
		t.Fatalf("Node = %q, want pve1", usage.Node)
	}
	if usage.UsedMemMiB != 5*1024 {
		t.Fatalf("UsedMemMiB = %d, want %d", usage.UsedMemMiB, 5*1024)
	}
	if usage.GuestCount != 3 {
		t.Fatalf("GuestCount = %d, want 3", usage.GuestCount)
	}
	if !usage.HasTemplate("tmpl-ct", "lxc") || !usage.HasTemplate(strconv.Itoa(9001), "lxc") {
		t.Fatal("expected template 9001 available by name and vmid")
	}
	if usage.HasTemplate("bad-tmpl", "lxc") || usage.HasTemplate("10001", "lxc") {
		t.Fatal("template inside tenant VMID range must not count as available")
	}
	if !usage.HasInstance("tenant-a", "req-a") {
		t.Fatal("expected req-a instance present")
	}
	if !usage.HasInstance("tenant-a", "stopped") {
		t.Fatal("stopped homehost guest should still be discoverable as an instance")
	}
	if usage.HasInstance("tenant-a", "elsewhere") {
		t.Fatal("guest on another node must not be reported")
	}
}
