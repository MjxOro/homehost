package worker

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MjxOro/homehost/apps/worker/internal/contract"
)

// imageMissingRuntime fails every launch the way internal/incus does when the
// plan's baked image was never built.
type imageMissingRuntime struct {
	Runtime
}

func (imageMissingRuntime) Capabilities() Capabilities {
	return Capabilities{Name: "incus", CloudInitUserData: true}
}

func (imageMissingRuntime) EnsureProject(context.Context, string) error { return nil }

func (imageMissingRuntime) Delete(context.Context, string, string) error { return ErrNotFound }

func (imageMissingRuntime) Launch(_ context.Context, _, name string, spec LaunchSpec) error {
	return fmt.Errorf("incus launch %s: image %s missing: %w", name, spec.Image, ErrImageMissing)
}

func TestProvisionFailsAtOnceWhenBakedImageMissing(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	o := fixture(t, db, "approved", nil)
	if _, err := db.Exec(ctx, `UPDATE server_requests SET ssh_host_keys = 'ssh-ed25519 STALE', ssh_gateway_key = 'SHA256:stale' WHERE id = $1`, o.requestID); err != nil {
		t.Fatal(err)
	}
	w := New(Config{ProvisionAttempts: 5, RoutesDir: os.TempDir()}, db, imageMissingRuntime{}, nil, log.New(io.Discard, "", 0))
	j := &job{requestID: o.requestID, action: "provision", attempts: 1}
	if err := db.QueryRow(ctx, `INSERT INTO provision_jobs (request_id, action, status, attempts)
		VALUES ($1, 'provision', 'leased', 1) RETURNING id::text`, o.requestID).Scan(&j.id); err != nil {
		t.Fatal(err)
	}
	if err := w.handleProvision(ctx, j); err != nil {
		t.Fatal(err)
	}
	var status, lastError, requestStatus string
	var hostKeys, gatewayKey *string
	if err := db.QueryRow(ctx, `SELECT status, last_error FROM provision_jobs WHERE id = $1`, j.id).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !strings.Contains(lastError, "homehost/ubuntu-24.04/container missing") {
		t.Fatalf("job = %s %q, want failed on the first attempt naming the image", status, lastError)
	}
	if err := db.QueryRow(ctx, `SELECT status, ssh_host_keys, ssh_gateway_key FROM server_requests WHERE id = $1`, o.requestID).Scan(&requestStatus, &hostKeys, &gatewayKey); err != nil {
		t.Fatal(err)
	}
	if requestStatus != "approved" || hostKeys != nil || gatewayKey != nil {
		t.Fatalf("request = %s keys=%v gw=%v, want approved with cleared ssh keys", requestStatus, hostKeys, gatewayKey)
	}
}

type writtenFile struct {
	path    string
	content []byte
	mode    int
}

// bootingRuntime launches every box straight to Running at a private IPv4
// and answers each guest script like a box would: baseline runs print
// hostKeyOutput after the marker.
type bootingRuntime struct {
	Runtime
	caps          Capabilities
	hostKeyOutput string
	onLaunch      func()

	mu      sync.Mutex
	spec    LaunchSpec
	scripts []string
	files   []writtenFile
}

func (f *bootingRuntime) Capabilities() Capabilities {
	if f.caps.Name != "" || f.caps.CloudInitUserData || f.caps.ContainerNetworkManaged {
		return f.caps
	}
	return Capabilities{Name: "incus", CloudInitUserData: true}
}

func (*bootingRuntime) EnsureProject(context.Context, string) error { return nil }

func (*bootingRuntime) Delete(context.Context, string, string) error { return ErrNotFound }

func (f *bootingRuntime) Launch(_ context.Context, _, _ string, spec LaunchSpec) error {
	if f.onLaunch != nil {
		f.onLaunch()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spec = spec
	return nil
}

func (*bootingRuntime) State(context.Context, string, string) (InstanceState, error) {
	return InstanceState{Status: "Running", IPv4: "10.0.0.9"}, nil
}

func (f *bootingRuntime) Exec(_ context.Context, _, _ string, argv []string, _ time.Duration) ExecResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts = append(f.scripts, argv[len(argv)-1])
	code := 0
	return ExecResult{ExitCode: &code, Output: "Generating keys\n" + hostKeysMarker + "\n" + f.hostKeyOutput}
}

func (f *bootingRuntime) WriteFile(_ context.Context, _, _, path string, content []byte, mode int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files = append(f.files, writtenFile{path: path, content: slices.Clone(content), mode: mode})
	return nil
}

func TestProvisionStoresSSHAccess(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	gw, _ := testGatewayKey(t)
	ed, ec := ed25519Key(t), ecdsaKey(t)
	wantKeys := keyLine(ec) + "\n" + keyLine(ed)
	if keyLine(ed) < keyLine(ec) {
		wantKeys = keyLine(ed) + "\n" + keyLine(ec)
	}
	for _, tc := range []struct {
		name    string
		plan    string
		gateway GatewayKey
	}{
		{name: "container", plan: "container-small", gateway: gw},
		{name: "vm", plan: "vm-medium", gateway: gw},
		{name: "vm without gateway", plan: "vm-medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := fixture(t, db, "approved", nil)
			if _, err := db.Exec(ctx, `UPDATE server_requests SET plan_id = $2 WHERE id = $1`, o.requestID, tc.plan); err != nil {
				t.Fatal(err)
			}
			fake := &bootingRuntime{hostKeyOutput: keyLine(ed) + " root@box\n" + keyLine(ec) + " root@box\n" + keyLine(ed) + " root@box\n"}
			w := New(Config{
				ProvisionAttempts: 5, RoutesDir: t.TempDir(), BootTimeout: 5 * time.Second, ReadyTimeout: time.Second,
				GatewayKey: tc.gateway, GatewaySourceIP: netip.MustParseAddr("10.0.0.1"),
			}, db, fake, nil, log.New(io.Discard, "", 0))
			var probed []string
			w.probeTCP = func(_ context.Context, host string, port int) bool {
				probed = append(probed, net.JoinHostPort(host, strconv.Itoa(port)))
				return true
			}
			j := &job{requestID: o.requestID, action: "provision", attempts: 1, timer: newPhaseTimer(0)}
			if err := db.QueryRow(ctx, `INSERT INTO provision_jobs (request_id, action, status, attempts)
				VALUES ($1, 'provision', 'leased', 1) RETURNING id::text`, o.requestID).Scan(&j.id); err != nil {
				t.Fatal(err)
			}
			if err := w.handleProvision(ctx, j); err != nil {
				t.Fatal(err)
			}

			var jobStatus, status string
			var lastError, password, hash, hostKeys, gatewayKey *string
			if err := db.QueryRow(ctx, `SELECT j.status, j.last_error, r.status, r.instance_password,
					r.ssh_password_hash, r.ssh_host_keys, r.ssh_gateway_key
				FROM provision_jobs j JOIN server_requests r ON r.id = j.request_id WHERE j.id = $1`, j.id).
				Scan(&jobStatus, &lastError, &status, &password, &hash, &hostKeys, &gatewayKey); err != nil {
				t.Fatal(err)
			}
			if jobStatus != "done" || status != "running" {
				t.Fatalf("job %s (%v), request %s; want done, running", jobStatus, deref(lastError), status)
			}
			if password == nil || len(*password) != 24 {
				t.Fatalf("instance_password = %v, want a fresh one-read password", password)
			}
			sum := sha256.Sum256([]byte(*password))
			if hash == nil || *hash != hex.EncodeToString(sum[:]) {
				t.Fatalf("ssh_password_hash = %v, want sha256 of the password", hash)
			}
			if hostKeys == nil || *hostKeys != wantKeys {
				t.Fatalf("ssh_host_keys = %v, want %q", hostKeys, wantKeys)
			}
			if (gatewayKey == nil) != (tc.gateway.Fingerprint == "") || (gatewayKey != nil && *gatewayKey != tc.gateway.Fingerprint) {
				t.Fatalf("ssh_gateway_key = %v, want %q", gatewayKey, tc.gateway.Fingerprint)
			}
			// v4-only host: sshd on the private address gates the baseline.
			if len(probed) == 0 || probed[0] != "10.0.0.9:22" {
				t.Fatalf("probed %v, want the private IPv4 port 22", probed)
			}

			// The box never sees the password, and the baseline runs last.
			guestInput := strings.Join(fake.scripts, "\n") + fake.spec.UserData
			if strings.Contains(guestInput, *password) || strings.Contains(guestInput, "chpasswd") {
				t.Fatal("password reached the guest")
			}
			if len(fake.scripts) == 0 || fake.scripts[len(fake.scripts)-1] != w.sshBaseline {
				t.Fatalf("last guest script is not the baseline (%d scripts)", len(fake.scripts))
			}
			if fake.spec.CPU <= 0 || fake.spec.MemoryMiB <= 0 || fake.spec.RootSizeGiB <= 0 {
				t.Fatalf("structured launch resources missing: %+v", fake.spec)
			}
			if tc.plan == "container-small" {
				if !fake.spec.Nesting || fake.spec.VM {
					t.Fatalf("container launch spec = %+v, want Nesting=true VM=false", fake.spec)
				}
				if len(fake.scripts) != 2 || !strings.HasSuffix(fake.scripts[0], w.sshBaseline) {
					t.Fatal("container sshd setup must apply the baseline before the readiness gate")
				}
			} else if userData := fake.spec.UserData; !strings.Contains(userData, "\nssh_pwauth: false\n") {
				t.Fatalf("vm user-data must disable password SSH:\n%s", userData)
			}
		})
	}
}

func TestProvisionProxmoxStyleRuntime(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	gw, _ := testGatewayKey(t)
	wk, err := PinPublicKey(ed25519Key(t), netip.MustParseAddr("10.0.0.2"), "homehost-worker")
	if err != nil {
		t.Fatal(err)
	}
	ownerKey := keyLine(ed25519Key(t)) + " owner@laptop"
	hostKey := ed25519Key(t)
	const prefix = "2001:db8:abcd:1"
	proxmoxCaps := Capabilities{
		Name:                    "proxmox",
		CloudInitUserData:       false,
		ContainerNetworkManaged: true,
	}

	t.Run("desktop vm", func(t *testing.T) {
		o := fixture(t, db, "approved", nil)
		if _, err := db.Exec(ctx, `UPDATE server_requests SET plan_id = 'desktop-ubuntu', ssh_pubkey = $2, ssh_host_keys = 'ssh-ed25519 STALE', ssh_gateway_key = 'SHA256:stale' WHERE id = $1`, o.requestID, ownerKey); err != nil {
			t.Fatal(err)
		}
		routesDir := t.TempDir()
		var keysClearedBeforeLaunch bool
		fake := &bootingRuntime{
			caps:          proxmoxCaps,
			hostKeyOutput: keyLine(hostKey) + " root@box\n",
			onLaunch: func() {
				var hk, gk *string
				if err := db.QueryRow(ctx, `SELECT ssh_host_keys, ssh_gateway_key FROM server_requests WHERE id = $1`, o.requestID).Scan(&hk, &gk); err != nil {
					t.Errorf("check keys before launch: %v", err)
					return
				}
				keysClearedBeforeLaunch = hk == nil && gk == nil
			},
		}
		w := New(Config{
			ProvisionAttempts: 5, RoutesDir: routesDir, BootTimeout: 5 * time.Second, ReadyTimeout: time.Second,
			IPv6Prefix: prefix, GatewayKey: gw, GatewaySourceIP: netip.MustParseAddr("10.0.0.1"), WorkerKey: wk,
			TenantCIDR: netip.MustParsePrefix("10.0.0.0/24"),
		}, db, fake, nil, log.New(io.Discard, "", 0))
		var probed []string
		w.probeTCP = func(_ context.Context, host string, port int) bool {
			probed = append(probed, net.JoinHostPort(host, strconv.Itoa(port)))
			return true
		}
		j := &job{requestID: o.requestID, action: "provision", attempts: 1, timer: newPhaseTimer(0)}
		if err := db.QueryRow(ctx, `INSERT INTO provision_jobs (request_id, action, status, attempts)
			VALUES ($1, 'provision', 'leased', 1) RETURNING id::text`, o.requestID).Scan(&j.id); err != nil {
			t.Fatal(err)
		}
		if err := w.handleProvision(ctx, j); err != nil {
			t.Fatal(err)
		}

		var jobStatus, status string
		var rawTimings []byte
		var lastError, instanceName, ipv6, sshPass, desktopPass *string
		if err := db.QueryRow(ctx, `SELECT j.status, j.last_error, j.timings, r.status, r.instance_name, r.ipv6, r.instance_password, r.desktop_password
			FROM provision_jobs j JOIN server_requests r ON r.id = j.request_id WHERE j.id = $1`, j.id).
			Scan(&jobStatus, &lastError, &rawTimings, &status, &instanceName, &ipv6, &sshPass, &desktopPass); err != nil {
			t.Fatal(err)
		}
		if jobStatus != "done" || status != "running" {
			t.Fatalf("job %s (%v), request %s; want done, running", jobStatus, deref(lastError), status)
		}
		if !keysClearedBeforeLaunch {
			t.Fatal("stale ssh_host_keys/ssh_gateway_key were not cleared before Launch")
		}
		wantIPv6 := contract.Ipv6ForInstance(prefix, o.requestID)
		if wantIPv6 == "" {
			t.Fatalf("Ipv6ForInstance(%q, %q) returned empty address", prefix, o.requestID)
		}
		if ipv6 == nil || *ipv6 != wantIPv6 {
			t.Fatalf("db ipv6 = %v, want %q", ipv6, wantIPv6)
		}
		if sshPass == nil || desktopPass == nil {
			t.Fatalf("passwords missing: ssh=%v desktop=%v", sshPass, desktopPass)
		}
		if fake.spec.UserData != "" || fake.spec.NetworkConfig != "" {
			t.Fatalf("proxmox VM launch must not carry raw cloud-init payloads: %+v", fake.spec)
		}
		if !fake.spec.VM || fake.spec.Nesting || fake.spec.SSHPubkey != ownerKey || fake.spec.IPv6 != wantIPv6 || fake.spec.IPv6Gateway != gatewayOf(prefix) {
			t.Fatalf("proxmox VM spec = %+v", fake.spec)
		}
		if len(fake.files) != 1 || fake.files[0].path != desktopPasswordFile || fake.files[0].mode != 0o600 ||
			string(fake.files[0].content) != *desktopPass+"\n"+*desktopPass+"\n" {
			t.Fatalf("desktop password file write = %+v, want path %q mode 0600 with password twice", fake.files, desktopPasswordFile)
		}
		if len(fake.scripts) != 2 {
			t.Fatalf("expected 2 guest scripts (desktop bootstrap + ssh baseline), got %d", len(fake.scripts))
		}
		if !strings.Contains(fake.scripts[0], desktopService) || !strings.Contains(fake.scripts[0], "kasmvncpasswd") || !strings.Contains(fake.scripts[0], desktopPasswordFile) {
			t.Fatalf("first script is not desktop bootstrap:\n%s", fake.scripts[0])
		}
		for _, leaked := range []string{
			*desktopPass,
			base64.StdEncoding.EncodeToString([]byte(*desktopPass)),
			base64.StdEncoding.EncodeToString([]byte(*desktopPass + "\n" + *desktopPass + "\n")),
		} {
			if strings.Contains(fake.scripts[0], leaked) {
				t.Fatal("desktop password leaked into desktop bootstrap script argv")
			}
		}
		if fake.scripts[1] != w.sshBaseline {
			t.Fatal("second script is not ssh baseline")
		}
		if !strings.Contains(w.sshBaseline, base64.StdEncoding.EncodeToString([]byte(gw.Line+wk.Line))) {
			t.Fatal("ssh baseline did not preserve both gateway and worker keys")
		}
		guestInput := strings.Join(fake.scripts, "\n") + fake.spec.UserData
		if strings.Contains(guestInput, *sshPass) || strings.Contains(guestInput, "chpasswd") {
			t.Fatal("SSH password reached the guest")
		}
		if !slices.Contains(probed, net.JoinHostPort(wantIPv6, "22")) {
			t.Fatalf("probed %v, want IPv6 %s:22", probed, wantIPv6)
		}
		var timings jobTimings
		if err := json.Unmarshal(rawTimings, &timings); err != nil {
			t.Fatal(err)
		}
		var phases []string
		for _, p := range timings.Phases {
			phases = append(phases, p.Name)
		}
		if !slices.Contains(phases, "desktop_bootstrap") {
			t.Fatalf("timings phases = %v, want desktop_bootstrap", phases)
		}
		if instanceName == nil {
			t.Fatal("instance_name not stored")
		}
		if _, err := os.Stat(filepath.Join(routesDir, desktopRouteFileName(*instanceName))); err != nil {
			t.Fatalf("desktop route file missing: %v", err)
		}
	})

	t.Run("container", func(t *testing.T) {
		o := fixture(t, db, "approved", nil)
		if _, err := db.Exec(ctx, `UPDATE server_requests SET plan_id = 'container-small', ssh_pubkey = $2 WHERE id = $1`, o.requestID, ownerKey); err != nil {
			t.Fatal(err)
		}
		fake := &bootingRuntime{caps: proxmoxCaps, hostKeyOutput: keyLine(hostKey) + " root@box\n"}
		w := New(Config{
			ProvisionAttempts: 5, RoutesDir: t.TempDir(), BootTimeout: 5 * time.Second, ReadyTimeout: time.Second,
			IPv6Prefix: prefix, GatewayKey: gw, GatewaySourceIP: netip.MustParseAddr("10.0.0.1"), WorkerKey: wk,
		}, db, fake, nil, log.New(io.Discard, "", 0))
		var probed []string
		scriptsAtFirstIPv4Probe := -1
		w.probeTCP = func(_ context.Context, host string, port int) bool {
			target := net.JoinHostPort(host, strconv.Itoa(port))
			probed = append(probed, target)
			if target == "10.0.0.9:22" && scriptsAtFirstIPv4Probe < 0 {
				fake.mu.Lock()
				scriptsAtFirstIPv4Probe = len(fake.scripts)
				fake.mu.Unlock()
			}
			return true
		}
		j := &job{requestID: o.requestID, action: "provision", attempts: 1, timer: newPhaseTimer(0)}
		if err := db.QueryRow(ctx, `INSERT INTO provision_jobs (request_id, action, status, attempts)
			VALUES ($1, 'provision', 'leased', 1) RETURNING id::text`, o.requestID).Scan(&j.id); err != nil {
			t.Fatal(err)
		}
		if err := w.handleProvision(ctx, j); err != nil {
			t.Fatal(err)
		}

		var jobStatus, status string
		var lastError, ipv6, sshPass *string
		if err := db.QueryRow(ctx, `SELECT j.status, j.last_error, r.status, r.ipv6, r.instance_password
			FROM provision_jobs j JOIN server_requests r ON r.id = j.request_id WHERE j.id = $1`, j.id).
			Scan(&jobStatus, &lastError, &status, &ipv6, &sshPass); err != nil {
			t.Fatal(err)
		}
		if jobStatus != "done" || status != "running" {
			t.Fatalf("job %s (%v), request %s; want done, running", jobStatus, deref(lastError), status)
		}
		wantIPv6 := contract.Ipv6ForInstance(prefix, o.requestID)
		if wantIPv6 == "" {
			t.Fatalf("Ipv6ForInstance(%q, %q) returned empty address", prefix, o.requestID)
		}
		if ipv6 == nil || *ipv6 != wantIPv6 {
			t.Fatalf("db ipv6 = %v, want %q", ipv6, wantIPv6)
		}
		if fake.spec.VM || !fake.spec.Nesting || fake.spec.IPv6 != wantIPv6 || fake.spec.IPv6Gateway != gatewayOf(prefix) {
			t.Fatalf("proxmox container spec = %+v", fake.spec)
		}
		if scriptsAtFirstIPv4Probe != 0 {
			t.Fatalf("managed container must probe IPv4:22 before first exec (scripts run before probe = %d)", scriptsAtFirstIPv4Probe)
		}
		if !slices.Contains(probed, net.JoinHostPort(wantIPv6, "22")) {
			t.Fatalf("probed %v, want IPv6 %s:22", probed, wantIPv6)
		}
		if len(fake.scripts) != 2 {
			t.Fatalf("expected 2 guest scripts (container ssh + baseline), got %d", len(fake.scripts))
		}
		if strings.Contains(fake.scripts[0], "netplan") || strings.Contains(fake.scripts[0], "60-homehost-v6.yaml") {
			t.Fatalf("managed container network must skip in-guest netplan:\n%s", fake.scripts[0])
		}
		if !strings.HasSuffix(fake.scripts[0], w.sshBaseline) || fake.scripts[1] != w.sshBaseline {
			t.Fatal("container scripts must apply the configured ssh baseline")
		}
		if sshPass == nil || strings.Contains(strings.Join(fake.scripts, "\n"), *sshPass) {
			t.Fatal("SSH password reached the guest")
		}
	})
}

func TestProvisionFailsAttemptWithoutHostKeys(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	o := fixture(t, db, "approved", nil)
	fake := &bootingRuntime{hostKeyOutput: "cat: '/etc/ssh/ssh_host_*_key.pub': No such file or directory\n"}
	w := New(Config{ProvisionAttempts: 5, RoutesDir: t.TempDir(), BootTimeout: 5 * time.Second, ReadyTimeout: time.Second},
		db, fake, nil, log.New(io.Discard, "", 0))
	w.probeTCP = func(context.Context, string, int) bool { return true }
	j := &job{requestID: o.requestID, action: "provision", attempts: 1, timer: newPhaseTimer(0)}
	if err := db.QueryRow(ctx, `INSERT INTO provision_jobs (request_id, action, status, attempts)
		VALUES ($1, 'provision', 'leased', 1) RETURNING id::text`, o.requestID).Scan(&j.id); err != nil {
		t.Fatal(err)
	}
	if err := w.handleProvision(ctx, j); err != nil {
		t.Fatal(err)
	}
	var jobStatus, status string
	var hostKeys *string
	if err := db.QueryRow(ctx, `SELECT j.status, r.status, r.ssh_host_keys
		FROM provision_jobs j JOIN server_requests r ON r.id = j.request_id WHERE j.id = $1`, j.id).
		Scan(&jobStatus, &status, &hostKeys); err != nil {
		t.Fatal(err)
	}
	if jobStatus != "queued" || status != "provisioning" || hostKeys != nil {
		t.Fatalf("job %s, request %s, keys %v; want the attempt requeued before running", jobStatus, status, hostKeys)
	}
}
