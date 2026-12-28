package proxmox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

const (
	// poolProbeTimeout bounds each per-node probe (cluster resources or Exists)
	// so an offline secondary node never stalls a scheduling or lookup call.
	poolProbeTimeout = 8 * time.Second

	// poolEnsureTimeout bounds each per-node EnsureProject during a multi-node
	// project reconciliation.
	poolEnsureTimeout = 10 * time.Second

	// poolDefaultCapacityMiB is the effective memory capacity assumed when a
	// node has no MaxMemoryMB cap, used only to rank utilization.
	poolDefaultCapacityMiB = 64 * 1024
)

// NodeUsage is a single-call snapshot of one node's Proxmox cluster resources
// used by Pool for scheduling. All fields are derived from one
// GET /cluster/resources?type=vm call, which needs no extra RBAC privileges.
type NodeUsage struct {
	// Node is the Proxmox node name the snapshot was filtered to.
	Node string
	// UsedMemMiB sums MaxMem of running non-template guests on the node,
	// including non-Homehost workloads so host load is respected.
	UsedMemMiB int64
	// GuestCount is the number of non-template qemu/lxc guests on the node.
	GuestCount int

	templates map[string]struct{} // "<type>\x00<name|vmid>" -> present
	instances map[string]struct{} // "<pool>\x00<name>" -> present
}

// HasTemplate reports whether the node has a template matching ref (name or
// numeric VMID) of wantType ("qemu" or "lxc") outside the managed VMID range.
func (u NodeUsage) HasTemplate(ref, wantType string) bool {
	if ref == "" {
		return false
	}
	_, ok := u.templates[wantType+"\x00"+ref]
	return ok
}

// HasInstance reports whether the node holds a managed Homehost guest named
// name in pool project.
func (u NodeUsage) HasInstance(project, name string) bool {
	if project == "" || name == "" {
		return false
	}
	_, ok := u.instances[project+"\x00"+name]
	return ok
}

// NodeName reports the Proxmox node this client targets.
func (c *Client) NodeName() string {
	return c.cfg.Node
}

// NodeUsage probes the node's cluster resources once and summarizes template
// availability, managed instances, and running guest memory.
func (c *Client) NodeUsage(ctx context.Context) (NodeUsage, error) {
	resources, err := c.listResources(ctx)
	if err != nil {
		return NodeUsage{}, err
	}
	usage := NodeUsage{
		Node:      c.cfg.Node,
		templates: make(map[string]struct{}),
		instances: make(map[string]struct{}),
	}
	for _, r := range resources {
		if r.Node != c.cfg.Node {
			continue
		}
		if r.Template == 1 {
			if r.Type != "qemu" && r.Type != "lxc" {
				continue
			}
			if r.VMID >= c.cfg.VMIDMin && r.VMID <= c.cfg.VMIDMax {
				// Mirrors findTemplate: a template inside the tenant fence is
				// unusable, so it does not count as available.
				continue
			}
			if r.Name != "" {
				usage.templates[r.Type+"\x00"+r.Name] = struct{}{}
			}
			usage.templates[r.Type+"\x00"+strconv.Itoa(r.VMID)] = struct{}{}
			continue
		}
		if r.Type != "qemu" && r.Type != "lxc" {
			continue
		}
		usage.GuestCount++
		if strings.EqualFold(r.Status, "running") {
			usage.UsedMemMiB += r.MaxMem >> 20
		}
		if r.VMID >= c.cfg.VMIDMin && r.VMID <= c.cfg.VMIDMax &&
			hasTag(r.Tags, HomehostTag) && r.Pool != "" && r.Name != "" {
			usage.instances[r.Pool+"\x00"+r.Name] = struct{}{}
		}
	}
	return usage, nil
}

// PoolNode is one Proxmox node in a multi-node Pool.
type PoolNode struct {
	Client *Client
	// GPU marks nodes that can host GPU containers (nvidia host driver).
	GPU bool
	// MaxMemoryMB caps scheduled guest memory on this node; 0 means uncapped
	// (no capacity check, ranked with a generous default capacity).
	MaxMemoryMB int
	// Weight scales the node's effective capacity when ranking utilization;
	// values <= 0 default to 1.
	Weight int
}

// Pool is a worker.Runtime that schedules tenant guests across multiple
// Proxmox nodes and routes every subsequent guest operation to the owning
// node.
type Pool struct {
	nodes  []PoolNode
	logger *log.Logger

	mu    sync.RWMutex
	cache map[string]int // "project/name" -> node index
}

var _ worker.Runtime = (*Pool)(nil)

// NewPool validates nodes and constructs a multi-node Pool.
func NewPool(nodes []PoolNode, logger *log.Logger) (*Pool, error) {
	if len(nodes) == 0 {
		return nil, errors.New("proxmox pool: at least one node is required")
	}
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	seen := make(map[string]struct{}, len(nodes))
	normalized := make([]PoolNode, len(nodes))
	for i, n := range nodes {
		if n.Client == nil {
			return nil, fmt.Errorf("proxmox pool: node[%d] has nil Client", i)
		}
		name := n.Client.NodeName()
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("proxmox pool: duplicate node name %q", name)
		}
		seen[name] = struct{}{}
		if n.MaxMemoryMB < 0 {
			return nil, fmt.Errorf("proxmox pool: node %q: MaxMemoryMB %d must be >= 0", name, n.MaxMemoryMB)
		}
		if n.Weight <= 0 {
			n.Weight = 1
		}
		normalized[i] = n
	}
	return &Pool{
		nodes:  normalized,
		logger: logger,
		cache:  make(map[string]int),
	}, nil
}

// Capabilities reports the primary node's provisioning behaviors.
func (p *Pool) Capabilities() worker.Capabilities {
	return p.nodes[0].Client.Capabilities()
}

// EnsureProject creates the project pool on every reachable node, succeeding
// when at least one node accepts it. Unreachable nodes are logged and skipped
// so an offline secondary never blocks launches on healthy nodes.
func (p *Pool) EnsureProject(ctx context.Context, project string) error {
	if !reProject.MatchString(project) {
		return fmt.Errorf("proxmox pool: invalid project %q", project)
	}
	type ensureResult struct {
		idx int
		err error
	}
	results := make([]ensureResult, len(p.nodes))
	var wg sync.WaitGroup
	for i := range p.nodes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			nctx, cancel := context.WithTimeout(ctx, poolEnsureTimeout)
			defer cancel()
			results[i] = ensureResult{idx: i, err: p.nodes[i].Client.EnsureProject(nctx, project)}
		}(i)
	}
	wg.Wait()

	succeeded := 0
	var errs []error
	for _, r := range results {
		if r.err == nil {
			succeeded++
			continue
		}
		name := p.nodes[r.idx].Client.NodeName()
		p.logger.Printf("proxmox pool: ensure project %s: node %s unavailable: %v", project, name, r.err)
		errs = append(errs, fmt.Errorf("node %s: %w", name, r.err))
	}
	if succeeded == 0 {
		return fmt.Errorf("proxmox pool: ensure project %s failed on all nodes: %w", project, errors.Join(errs...))
	}
	return nil
}

type poolProbe struct {
	idx   int
	usage NodeUsage
	err   error
}

// probeAll probes every node concurrently, one cluster-resources call each.
func (p *Pool) probeAll(ctx context.Context) []poolProbe {
	probes := make([]poolProbe, len(p.nodes))
	var wg sync.WaitGroup
	for i := range p.nodes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			nctx, cancel := context.WithTimeout(ctx, poolProbeTimeout)
			defer cancel()
			usage, err := p.nodes[i].Client.NodeUsage(nctx)
			probes[i] = poolProbe{idx: i, usage: usage, err: err}
		}(i)
	}
	wg.Wait()
	return probes
}

func (p *Pool) probeErrors(probes []poolProbe) error {
	var errs []error
	for _, pr := range probes {
		if pr.err != nil {
			errs = append(errs, fmt.Errorf("node %s: %w", p.nodes[pr.idx].Client.NodeName(), pr.err))
		}
	}
	return errors.Join(errs...)
}

// templateRefFor mirrors Client.Launch's template resolution so scheduling
// checks the exact template that Launch will clone.
func templateRefFor(c *Client, spec worker.LaunchSpec) (ref, wantType string) {
	wantType = "lxc"
	if spec.VM {
		wantType = "qemu"
	}
	if !spec.VM && spec.GPU {
		if r, ok := c.cfg.Templates[spec.Image+"-gpu"]; ok && r != "" {
			return r, wantType
		}
		if r, ok := c.cfg.Templates["homehost/ubuntu-24.04/container-gpu"]; ok && r != "" {
			return r, wantType
		}
		return spec.Image + "-gpu", wantType
	}
	if r, ok := c.cfg.Templates[spec.Image]; ok && r != "" {
		return r, wantType
	}
	return spec.Image, wantType
}

// Launch schedules a new guest onto the least-utilized eligible node and
// delegates to that node's Client.Launch. An instance that already exists on
// a reachable node is delegated to that node to preserve single-node
// idempotency.
func (p *Pool) Launch(ctx context.Context, project, name string, spec worker.LaunchSpec) error {
	if !reName.MatchString(name) {
		return fmt.Errorf("proxmox launch: invalid instance name %q", name)
	}
	if !reProject.MatchString(project) {
		return fmt.Errorf("proxmox launch %s: invalid project %q", name, project)
	}
	if spec.VM && spec.GPU {
		return fmt.Errorf("proxmox launch %s: a VM cannot share the GPU", name)
	}

	probes := p.probeAll(ctx)

	cachedIdx, hasCached := p.cachedNode(project, name)
	if hasCached {
		if probes[cachedIdx].err != nil {
			// The guest may still exist on the cached node; refuse to create a
			// duplicate elsewhere while we cannot verify its absence.
			return fmt.Errorf("proxmox launch %s: node %s unreachable: %w",
				name, p.nodes[cachedIdx].Client.NodeName(), probes[cachedIdx].err)
		}
		if !probes[cachedIdx].usage.HasInstance(project, name) {
			p.evict(project, name)
			hasCached = false
		}
	}
	for _, pr := range probes {
		if pr.err != nil {
			p.logger.Printf("proxmox pool: launch %s: node %s unreachable: %v", name, p.nodes[pr.idx].Client.NodeName(), pr.err)
			continue
		}
		if pr.usage.HasInstance(project, name) {
			p.setCached(project, name, pr.idx)
			return p.nodes[pr.idx].Client.Launch(ctx, project, name, spec)
		}
	}

	type candidate struct {
		idx         int
		utilization float64
		weight      int
	}
	var (
		reachable          int
		reachableNames     []string
		withTemplate       []int
		gpuCapableReach    bool
		firstRef, firstTyp string
		candidates         []candidate
	)
	for _, pr := range probes {
		if pr.err != nil {
			continue
		}
		node := p.nodes[pr.idx]
		reachable++
		reachableNames = append(reachableNames, node.Client.NodeName())
		if node.GPU {
			gpuCapableReach = true
		}
		ref, wantType := templateRefFor(node.Client, spec)
		if firstRef == "" {
			firstRef, firstTyp = ref, wantType
		}
		if !pr.usage.HasTemplate(ref, wantType) {
			p.logger.Printf("proxmox pool: launch %s: node %s missing template %q (%s)",
				name, node.Client.NodeName(), ref, wantType)
			continue
		}
		withTemplate = append(withTemplate, pr.idx)
		if spec.GPU && !node.GPU {
			continue
		}
		if node.MaxMemoryMB > 0 && pr.usage.UsedMemMiB+int64(spec.MemoryMiB) > int64(node.MaxMemoryMB) {
			p.logger.Printf("proxmox pool: launch %s: node %s at capacity (used=%d MiB, request=%d MiB, max=%d MiB)",
				name, node.Client.NodeName(), pr.usage.UsedMemMiB, spec.MemoryMiB, node.MaxMemoryMB)
			continue
		}
		effectiveCap := node.MaxMemoryMB
		if effectiveCap <= 0 {
			effectiveCap = poolDefaultCapacityMiB
		}
		utilization := float64(pr.usage.UsedMemMiB) / float64(int64(effectiveCap)*int64(node.Weight))
		candidates = append(candidates, candidate{idx: pr.idx, utilization: utilization, weight: node.Weight})
	}

	if reachable == 0 {
		return fmt.Errorf("proxmox launch %s: no reachable Proxmox nodes: %w", name, p.probeErrors(probes))
	}
	if spec.GPU && !gpuCapableReach {
		return fmt.Errorf("proxmox launch %s: no GPU-capable Proxmox node is reachable among %v",
			name, reachableNames)
	}
	if len(withTemplate) == 0 {
		return fmt.Errorf("proxmox launch %s: template %q (%s) missing on all reachable nodes %v: %w",
			name, firstRef, firstTyp, reachableNames, worker.ErrImageMissing)
	}
	if spec.GPU {
		gpuWithTemplate := 0
		for _, idx := range withTemplate {
			if p.nodes[idx].GPU {
				gpuWithTemplate++
			}
		}
		if gpuWithTemplate == 0 {
			return fmt.Errorf("proxmox launch %s: GPU template %q missing on all GPU-capable nodes: %w",
				name, firstRef, worker.ErrImageMissing)
		}
	}
	if len(candidates) == 0 {
		return fmt.Errorf("proxmox launch %s: insufficient memory capacity for %d MiB on reachable nodes %v",
			name, spec.MemoryMiB, reachableNames)
	}

	slices.SortStableFunc(candidates, func(a, b candidate) int {
		if a.utilization < b.utilization {
			return -1
		}
		if a.utilization > b.utilization {
			return 1
		}
		if a.weight != b.weight {
			if a.weight > b.weight {
				return -1
			}
			return 1
		}
		return a.idx - b.idx
	})
	chosenIdx := candidates[0].idx
	chosen := p.nodes[chosenIdx]

	ensureCtx, cancel := context.WithTimeout(ctx, poolEnsureTimeout)
	err := chosen.Client.EnsureProject(ensureCtx, project)
	cancel()
	if err != nil {
		return fmt.Errorf("proxmox launch %s: node %s ensure project: %w", name, chosen.Client.NodeName(), err)
	}
	if err := chosen.Client.Launch(ctx, project, name, spec); err != nil {
		return err
	}
	p.setCached(project, name, chosenIdx)
	return nil
}

func validateInstanceKey(project, name string) error {
	if !reProject.MatchString(project) {
		return fmt.Errorf("proxmox instance %q: invalid project %q", name, project)
	}
	if !reName.MatchString(name) {
		return fmt.Errorf("proxmox instance: invalid name %q", name)
	}
	return nil
}

func (p *Pool) cachedNode(project, name string) (int, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	idx, ok := p.cache[project+"/"+name]
	return idx, ok
}

func (p *Pool) setCached(project, name string, idx int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cache[project+"/"+name] = idx
}

func (p *Pool) evict(project, name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cache, project+"/"+name)
}

type nodeExists struct {
	idx    int
	exists bool
	err    error
}

// scanNode checks every node except skipIdx for the instance. It never
// reports ErrNotFound when a node was unreachable, because that node could
// hold the guest.
func (p *Pool) scanNode(ctx context.Context, project, name string, skipIdx int) (int, error) {
	results := make([]nodeExists, len(p.nodes))
	var wg sync.WaitGroup
	for i := range p.nodes {
		if i == skipIdx {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			nctx, cancel := context.WithTimeout(ctx, poolProbeTimeout)
			defer cancel()
			exists, err := p.nodes[i].Client.Exists(nctx, project, name)
			results[i] = nodeExists{idx: i, exists: exists, err: err}
		}(i)
	}
	wg.Wait()

	found := -1
	var errs []error
	for i, r := range results {
		if i == skipIdx {
			continue
		}
		if r.err != nil {
			errs = append(errs, fmt.Errorf("node %s: %w", p.nodes[r.idx].Client.NodeName(), r.err))
			continue
		}
		if r.exists {
			if found >= 0 {
				p.logger.Printf("proxmox pool: warning: instance %s/%s exists on multiple nodes (%s, %s); using %s",
					project, name, p.nodes[found].Client.NodeName(), p.nodes[r.idx].Client.NodeName(),
					p.nodes[found].Client.NodeName())
				continue
			}
			found = r.idx
		}
	}
	if found >= 0 {
		p.setCached(project, name, found)
		return found, nil
	}
	if len(errs) > 0 {
		return 0, fmt.Errorf("proxmox: locate instance %q in %q: %w", name, project, errors.Join(errs...))
	}
	return 0, fmt.Errorf("proxmox instance %s: %w", name, worker.ErrNotFound)
}

// findNode returns the index of the node holding project/name. A cached node
// is verified first; on cache miss or a missing guest the other nodes are
// scanned. A transport failure on the cached node is returned as-is because
// the guest is not expected on any other node.
func (p *Pool) findNode(ctx context.Context, project, name string) (int, error) {
	if err := validateInstanceKey(project, name); err != nil {
		return 0, err
	}
	if idx, ok := p.cachedNode(project, name); ok {
		nctx, cancel := context.WithTimeout(ctx, poolProbeTimeout)
		exists, err := p.nodes[idx].Client.Exists(nctx, project, name)
		cancel()
		if err != nil {
			return 0, fmt.Errorf("proxmox node %s: %w", p.nodes[idx].Client.NodeName(), err)
		}
		if exists {
			return idx, nil
		}
		p.evict(project, name)
		return p.scanNode(ctx, project, name, idx)
	}
	return p.scanNode(ctx, project, name, -1)
}

// dispatch routes fn to the node owning project/name. A cached node is tried
// first; an ErrNotFound from it falls back to scanning the remaining nodes.
func (p *Pool) dispatch(ctx context.Context, project, name string, fn func(*Client) error) error {
	if err := validateInstanceKey(project, name); err != nil {
		return err
	}
	if idx, ok := p.cachedNode(project, name); ok {
		err := fn(p.nodes[idx].Client)
		if err == nil {
			return nil
		}
		if !errors.Is(err, worker.ErrNotFound) {
			return err
		}
		p.evict(project, name)
		idx2, findErr := p.scanNode(ctx, project, name, idx)
		if findErr != nil {
			if errors.Is(findErr, worker.ErrNotFound) {
				return err
			}
			return findErr
		}
		err = fn(p.nodes[idx2].Client)
		if err == nil {
			p.setCached(project, name, idx2)
			return nil
		}
		if errors.Is(err, worker.ErrNotFound) {
			p.evict(project, name)
		}
		return err
	}
	idx, err := p.scanNode(ctx, project, name, -1)
	if err != nil {
		return err
	}
	err = fn(p.nodes[idx].Client)
	if err == nil {
		p.setCached(project, name, idx)
		return nil
	}
	if errors.Is(err, worker.ErrNotFound) {
		p.evict(project, name)
	}
	return err
}

// Exists reports whether the instance exists on any node. It returns an error
// (never false,nil) when a node was unreachable and the instance was not found
// on the reachable ones.
func (p *Pool) Exists(ctx context.Context, project, name string) (bool, error) {
	if _, err := p.findNode(ctx, project, name); err != nil {
		if errors.Is(err, worker.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// State returns the guest's status and IPv4 from its owning node.
func (p *Pool) State(ctx context.Context, project, name string) (worker.InstanceState, error) {
	var state worker.InstanceState
	err := p.dispatch(ctx, project, name, func(c *Client) error {
		var err error
		state, err = c.State(ctx, project, name)
		return err
	})
	if err != nil {
		return worker.InstanceState{}, err
	}
	return state, nil
}

// SetPower runs "start" or "stop" on the owning node.
func (p *Pool) SetPower(ctx context.Context, project, name, action string) error {
	return p.dispatch(ctx, project, name, func(c *Client) error {
		return c.SetPower(ctx, project, name, action)
	})
}

// Delete removes the instance from its owning node and evicts the cache entry.
func (p *Pool) Delete(ctx context.Context, project, name string) error {
	err := p.dispatch(ctx, project, name, func(c *Client) error {
		return c.Delete(ctx, project, name)
	})
	if err == nil || errors.Is(err, worker.ErrNotFound) {
		p.evict(project, name)
	}
	return err
}

// Exec runs argv in the guest on its owning node.
func (p *Pool) Exec(ctx context.Context, project, name string, argv []string, timeout time.Duration) worker.ExecResult {
	idx, err := p.findNode(ctx, project, name)
	if err != nil {
		return worker.ExecResult{Output: fmt.Sprintf("proxmox exec %s: %v", name, err)}
	}
	return p.nodes[idx].Client.Exec(ctx, project, name, argv, timeout)
}

// Run executes one agent command in the guest on its owning node.
func (p *Pool) Run(ctx context.Context, project, name string, spec worker.RunSpec) worker.RunResult {
	idx, err := p.findNode(ctx, project, name)
	if err != nil {
		return worker.RunResult{Err: fmt.Errorf("proxmox exec %s: %w", name, err)}
	}
	return p.nodes[idx].Client.Run(ctx, project, name, spec)
}

// ReadFile reads up to maxBytes of the guest file on its owning node.
func (p *Pool) ReadFile(ctx context.Context, project, name, path string, maxBytes int) ([]byte, bool, error) {
	var (
		data      []byte
		truncated bool
	)
	err := p.dispatch(ctx, project, name, func(c *Client) error {
		var err error
		data, truncated, err = c.ReadFile(ctx, project, name, path, maxBytes)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return data, truncated, nil
}

// WriteFile replaces the guest file on its owning node.
func (p *Pool) WriteFile(ctx context.Context, project, name, path string, content []byte, mode int) error {
	return p.dispatch(ctx, project, name, func(c *Client) error {
		return c.WriteFile(ctx, project, name, path, content, mode)
	})
}
