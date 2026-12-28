package proxmox

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

const ipv6Nameservers = "2606:4700:4700::1111 2001:4860:4860::8888"

// resource matches one VM/CT entry from GET /api2/json/cluster/resources?type=vm.
type resource struct {
	ID       string  `json:"id"`
	Type     string  `json:"type"` // "qemu" or "lxc"
	Node     string  `json:"node"`
	VMID     int     `json:"vmid"`
	Name     string  `json:"name"`
	Pool     string  `json:"pool"`
	Status   string  `json:"status"`
	Template int     `json:"template"`
	Tags     string  `json:"tags"`
	MaxDisk  int64   `json:"maxdisk"`
	MaxMem   int64   `json:"maxmem"`
	MaxCPU   float64 `json:"maxcpu"`
}

// hasTag reports whether Proxmox's tag list contains want as an exact token.
// PVE separates tags with ';', ',', or whitespace.
func hasTag(tags, want string) bool {
	if tags == "" || want == "" {
		return false
	}
	for _, tok := range strings.FieldsFunc(tags, func(r rune) bool {
		return r == ';' || r == ',' || unicode.IsSpace(r)
	}) {
		if tok == want {
			return true
		}
	}
	return false
}

func (c *Client) listResources(ctx context.Context) ([]resource, error) {
	var resources []resource
	if err := c.doJSON(ctx, http.MethodGet, "/cluster/resources?type=vm", nil, &resources); err != nil {
		return nil, err
	}
	return resources, nil
}

// findInstance resolves a managed Homehost guest on this node, enforcing the
// blast-radius guard: valid project/name, non-template, inside [VMIDMin, VMIDMax],
// carrying the HomehostTag, matching name, and belonging strictly to project.
func (c *Client) findInstance(ctx context.Context, project, name string) (resource, error) {
	if !reProject.MatchString(project) {
		return resource{}, fmt.Errorf("proxmox instance %q: invalid project %q", name, project)
	}
	if !reName.MatchString(name) {
		return resource{}, fmt.Errorf("proxmox instance: invalid name %q", name)
	}
	resources, err := c.listResources(ctx)
	if err != nil {
		return resource{}, err
	}
	var matches []resource
	for _, r := range resources {
		if r.Node != c.cfg.Node {
			continue
		}
		if r.Template != 0 {
			continue
		}
		if r.Type != "qemu" && r.Type != "lxc" {
			continue
		}
		if r.VMID < c.cfg.VMIDMin || r.VMID > c.cfg.VMIDMax {
			continue
		}
		if !hasTag(r.Tags, HomehostTag) {
			continue
		}
		if r.Name != name {
			continue
		}
		if r.Pool != project {
			continue
		}
		matches = append(matches, r)
	}
	if len(matches) == 0 {
		return resource{}, fmt.Errorf("proxmox instance %s: %w", name, worker.ErrNotFound)
	}
	if len(matches) > 1 {
		return resource{}, fmt.Errorf("proxmox: multiple instances named %q in pool %q", name, project)
	}
	return matches[0], nil
}

// findTemplate resolves a template by name or numeric VMID on the configured
// node and refuses any template whose VMID overlaps the managed tenant range.
func (c *Client) findTemplate(ctx context.Context, ref, wantType string) (resource, error) {
	resources, err := c.listResources(ctx)
	if err != nil {
		return resource{}, err
	}
	for _, r := range resources {
		if r.Node != c.cfg.Node || r.Template != 1 || r.Type != wantType {
			continue
		}
		if r.Name != ref && strconv.Itoa(r.VMID) != ref {
			continue
		}
		if r.VMID >= c.cfg.VMIDMin && r.VMID <= c.cfg.VMIDMax {
			return resource{}, fmt.Errorf(
				"proxmox template %q has VMID %d inside managed tenant range [%d, %d]: move template outside tenant range",
				ref, r.VMID, c.cfg.VMIDMin, c.cfg.VMIDMax,
			)
		}
		return r, nil
	}
	return resource{}, fmt.Errorf(
		"proxmox template %q (%s) missing on node %s (build with infra/proxmox/build-templates.sh): %w",
		ref, wantType, c.cfg.Node, worker.ErrImageMissing,
	)
}

// EnsureProject creates the Proxmox resource pool for a tenant project if it
// does not already exist.
func (c *Client) EnsureProject(ctx context.Context, project string) error {
	if !reProject.MatchString(project) {
		return fmt.Errorf("proxmox pool: invalid project %q", project)
	}
	poolPath := "/pools/" + url.PathEscape(project)
	if err := c.doJSON(ctx, http.MethodGet, poolPath, nil, nil); err == nil {
		return nil
	} else if !errors.Is(err, worker.ErrNotFound) {
		return fmt.Errorf("proxmox pool %s: %w", project, err)
	}

	form := url.Values{
		"poolid":  {project},
		"comment": {"Homehost tenant pool"},
	}
	if err := c.doForm(ctx, http.MethodPost, "/pools", form, nil); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "already exists") {
			if getErr := c.doJSON(ctx, http.MethodGet, poolPath, nil, nil); getErr == nil {
				return nil
			}
		}
		return fmt.Errorf("proxmox pool create %s: %w", project, err)
	}
	return nil
}

// proxmoxURLEncode encodes s for PVE's cloud-init sshkeys parameter, which
// uses RFC 3986 percent-encoding (%20 for spaces rather than '+').
func proxmoxURLEncode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func isVMIDConflict(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "already exists") || strings.Contains(lower, "already in use")
}

func (c *Client) allocateAndClone(ctx context.Context, kind string, tmplVMID int, project, name string, tried map[int]bool) (int, string, error) {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()

	resources, err := c.listResources(ctx)
	if err != nil {
		return 0, "", err
	}
	used := make(map[int]struct{}, len(resources))
	for _, r := range resources {
		if r.VMID > 0 {
			used[r.VMID] = struct{}{}
		}
	}
	newID := 0
	for id := c.cfg.VMIDMin; id <= c.cfg.VMIDMax; id++ {
		if _, taken := used[id]; taken || tried[id] {
			continue
		}
		newID = id
		break
	}
	if newID == 0 {
		return 0, "", fmt.Errorf("no free VMID in range [%d, %d]", c.cfg.VMIDMin, c.cfg.VMIDMax)
	}

	form := url.Values{
		"newid": {strconv.Itoa(newID)},
	}
	if kind == "qemu" {
		form.Set("name", name)
	} else {
		form.Set("hostname", name)
	}
	if project != "" {
		form.Set("pool", project)
	}
	if c.cfg.FullClone {
		form.Set("full", "1")
		form.Set("storage", c.cfg.Storage)
	} else {
		form.Set("full", "0")
	}

	clonePath := fmt.Sprintf("/nodes/%s/%s/%d/clone", url.PathEscape(c.cfg.Node), kind, tmplVMID)
	var upid string
	if err := c.doForm(ctx, http.MethodPost, clonePath, form, &upid); err != nil {
		return newID, "", err
	}
	return newID, upid, nil
}

// cleanupPartial removes a partially-provisioned guest only after confirming
// via cluster resources that vmid lies in the managed range and belongs to
// this node, type, name, and tenant pool.
func (c *Client) cleanupPartial(ctx context.Context, project, name, kind string, vmid int) {
	if vmid < c.cfg.VMIDMin || vmid > c.cfg.VMIDMax {
		return
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	cleanCtx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
	defer cancel()

	resources, err := c.listResources(cleanCtx)
	if err != nil {
		return
	}
	var owned *resource
	for i := range resources {
		r := &resources[i]
		if r.VMID == vmid && r.Node == c.cfg.Node && r.Template == 0 && r.Type == kind && r.Name == name && r.Pool == project {
			owned = r
			break
		}
	}
	if owned == nil {
		return
	}

	node := url.PathEscape(c.cfg.Node)
	if !strings.EqualFold(owned.Status, "stopped") {
		var stopUPID string
		if err := c.doForm(cleanCtx, http.MethodPost, fmt.Sprintf("/nodes/%s/%s/%d/status/stop", node, kind, vmid), nil, &stopUPID); err == nil {
			_ = c.waitTask(cleanCtx, stopUPID)
		}
	}
	var delUPID string
	if err := c.doJSON(cleanCtx, http.MethodDelete, fmt.Sprintf("/nodes/%s/%s/%d?purge=1&destroy-unreferenced-disks=1", node, kind, vmid), nil, &delUPID); err == nil {
		_ = c.waitTask(cleanCtx, delUPID)
	}
}

// Launch clones a baked Proxmox template, applies hardware/network/cloud-init
// config, resizes the root disk when needed, and starts the guest.
func (c *Client) Launch(ctx context.Context, project, name string, spec worker.LaunchSpec) (retErr error) {
	if !reName.MatchString(name) {
		return fmt.Errorf("proxmox launch: invalid instance name %q", name)
	}
	if !reProject.MatchString(project) {
		return fmt.Errorf("proxmox launch %s: invalid project %q", name, project)
	}
	if spec.VM && spec.GPU {
		return fmt.Errorf("proxmox launch %s: a VM cannot share the GPU", name)
	}

	var ipv6Str, gw6Str string
	if spec.IPv6 != "" {
		addr, err := netip.ParseAddr(spec.IPv6)
		if err != nil || !addr.Is6() || addr.Is4In6() || addr.Zone() != "" {
			return fmt.Errorf("proxmox launch %s: invalid IPv6 address %q", name, spec.IPv6)
		}
		ipv6Str = addr.String()
	}
	if spec.IPv6Gateway != "" {
		gw, err := netip.ParseAddr(spec.IPv6Gateway)
		if err != nil || !gw.Is6() || gw.Is4In6() || gw.Zone() != "" {
			return fmt.Errorf("proxmox launch %s: invalid IPv6 gateway %q", name, spec.IPv6Gateway)
		}
		gw6Str = gw.String()
	}

	var normalizedKey string
	if spec.SSHPubkey != "" {
		if strings.ContainsAny(spec.SSHPubkey, "\r\n") {
			return fmt.Errorf("proxmox launch %s: invalid SSH public key: must be a single line", name)
		}
		pub, _, opts, rest, err := ssh.ParseAuthorizedKey([]byte(spec.SSHPubkey))
		if err != nil || len(opts) > 0 || len(bytes.TrimSpace(rest)) > 0 {
			return fmt.Errorf("proxmox launch %s: invalid SSH public key", name)
		}
		normalizedKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	}

	wantType := "lxc"
	if spec.VM {
		wantType = "qemu"
	}
	var tmplRef string
	if !spec.VM && spec.GPU {
		if ref, ok := c.cfg.Templates[spec.Image+"-gpu"]; ok && ref != "" {
			tmplRef = ref
		} else if ref, ok := c.cfg.Templates["homehost/ubuntu-24.04/container-gpu"]; ok && ref != "" {
			tmplRef = ref
		} else {
			tmplRef = spec.Image + "-gpu"
		}
	} else {
		if ref, ok := c.cfg.Templates[spec.Image]; ok && ref != "" {
			tmplRef = ref
		} else {
			tmplRef = spec.Image
		}
	}

	tmpl, err := c.findTemplate(ctx, tmplRef, wantType)
	if err != nil {
		return fmt.Errorf("proxmox launch %s: %w", name, err)
	}

	const maxCloneAttempts = 3
	tried := make(map[int]bool, maxCloneAttempts)
	var newID int
	var lastCloneErr error
	for attempt := 0; attempt < maxCloneAttempts; attempt++ {
		candID, upid, err := c.allocateAndClone(ctx, wantType, tmpl.VMID, project, name, tried)
		if err != nil {
			if candID > 0 {
				tried[candID] = true
			}
			if isVMIDConflict(err) && attempt+1 < maxCloneAttempts {
				lastCloneErr = err
				continue
			}
			return fmt.Errorf("proxmox launch %s: clone: %w", name, err)
		}
		tried[candID] = true
		if err := c.waitTask(ctx, upid); err != nil {
			if isVMIDConflict(err) && attempt+1 < maxCloneAttempts {
				lastCloneErr = err
				continue
			}
			if !isVMIDConflict(err) {
				c.cleanupPartial(ctx, project, name, wantType, candID)
			}
			return fmt.Errorf("proxmox launch %s: clone task: %w", name, err)
		}
		newID = candID
		lastCloneErr = nil
		break
	}
	if lastCloneErr != nil {
		return fmt.Errorf("proxmox launch %s: clone: %w", name, lastCloneErr)
	}

	// On any error after clone completes, remove the partial guest so no orphans leak.
	defer func() {
		if retErr != nil {
			c.cleanupPartial(ctx, project, name, wantType, newID)
		}
	}()

	tags := HomehostTag
	if c.cfg.EnvTag != "" {
		tags += ";env-" + c.cfg.EnvTag
	}

	node := url.PathEscape(c.cfg.Node)
	cfgForm := url.Values{
		"tags": {tags},
	}
	if spec.CPU > 0 {
		cfgForm.Set("cores", strconv.Itoa(spec.CPU))
	}
	if spec.MemoryMiB > 0 {
		cfgForm.Set("memory", strconv.Itoa(spec.MemoryMiB))
	}

	if spec.VM {
		cfgForm.Set("agent", "enabled=1,fstrim_cloned_disks=1")
		net0 := "virtio,bridge=" + c.cfg.Bridge
		if c.cfg.VLANTag > 0 {
			net0 += ",tag=" + strconv.Itoa(c.cfg.VLANTag)
		}
		if c.firewall {
			net0 += ",firewall=1"
		}
		cfgForm.Set("net0", net0)
		cfgForm.Set("ciuser", "root")

		ipcfg := "ip=dhcp"
		if ipv6Str != "" {
			ipcfg += ",ip6=" + ipv6Str + "/64"
			if gw6Str != "" {
				ipcfg += ",gw6=" + gw6Str
			}
			cfgForm.Set("nameserver", ipv6Nameservers)
		}
		cfgForm.Set("ipconfig0", ipcfg)
		if normalizedKey != "" {
			cfgForm.Set("sshkeys", proxmoxURLEncode(normalizedKey))
		}
	} else {
		// Leave features and dev0..devN untouched so template-baked nesting=1
		// and GPU device mounts stay intact under the least-privilege API token.
		net0 := "name=eth0,bridge=" + c.cfg.Bridge + ",ip=dhcp"
		if ipv6Str != "" {
			net0 += ",ip6=" + ipv6Str + "/64"
			if gw6Str != "" {
				net0 += ",gw6=" + gw6Str
			}
			cfgForm.Set("nameserver", ipv6Nameservers)
		}
		if c.cfg.VLANTag > 0 {
			net0 += ",tag=" + strconv.Itoa(c.cfg.VLANTag)
		}
		if c.firewall {
			net0 += ",firewall=1"
		}
		cfgForm.Set("net0", net0)
	}

	cfgPath := fmt.Sprintf("/nodes/%s/%s/%d/config", node, wantType, newID)
	if err := c.doForm(ctx, http.MethodPut, cfgPath, cfgForm, nil); err != nil {
		return fmt.Errorf("proxmox launch %s: configure: %w", name, err)
	}

	if spec.RootSizeGiB > 0 && (tmpl.MaxDisk == 0 || int64(spec.RootSizeGiB)<<30 > tmpl.MaxDisk) {
		disk := "rootfs"
		if spec.VM {
			disk = "scsi0"
		}
		resizeForm := url.Values{
			"disk": {disk},
			"size": {fmt.Sprintf("%dG", spec.RootSizeGiB)},
		}
		var resizeUPID string
		resizePath := fmt.Sprintf("/nodes/%s/%s/%d/resize", node, wantType, newID)
		if err := c.doForm(ctx, http.MethodPut, resizePath, resizeForm, &resizeUPID); err != nil {
			return fmt.Errorf("proxmox launch %s: resize %s: %w", name, disk, err)
		}
		if resizeUPID != "" {
			if err := c.waitTask(ctx, resizeUPID); err != nil {
				return fmt.Errorf("proxmox launch %s: resize task: %w", name, err)
			}
		}
	}

	var startUPID string
	startPath := fmt.Sprintf("/nodes/%s/%s/%d/status/start", node, wantType, newID)
	if err := c.doForm(ctx, http.MethodPost, startPath, nil, &startUPID); err != nil {
		return fmt.Errorf("proxmox launch %s: start: %w", name, err)
	}
	if err := c.waitTask(ctx, startUPID); err != nil {
		return fmt.Errorf("proxmox launch %s: start task: %w", name, err)
	}

	c.clearTOFUKey(project, name)
	return nil
}

// Exists reports whether a managed instance exists in project.
func (c *Client) Exists(ctx context.Context, project, name string) (bool, error) {
	_, err := c.findInstance(ctx, project, name)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, worker.ErrNotFound) {
		return false, nil
	}
	return false, fmt.Errorf("proxmox exists %s: %w", name, err)
}

func mapStatus(s string) string {
	switch s {
	case "running":
		return "Running"
	case "stopped":
		return "Stopped"
	case "":
		return ""
	default:
		r, size := utf8.DecodeRuneInString(s)
		return string(unicode.ToUpper(r)) + s[size:]
	}
}

type currentStatusResp struct {
	Status string `json:"status"`
}

type guestNetConfig struct {
	Net0 string `json:"net0"`
}

type qgaIPAddress struct {
	IPAddress     string `json:"ip-address"`
	IPAddressType string `json:"ip-address-type"`
}

type qgaInterface struct {
	Name            string         `json:"name"`
	HardwareAddress string         `json:"hardware-address"`
	IPAddresses     []qgaIPAddress `json:"ip-addresses"`
}

type qgaNetResp struct {
	Result []qgaInterface `json:"result"`
}

type lxcIPAddress struct {
	IPAddress     string `json:"ip-address"`
	IPAddressType string `json:"ip-address-type"`
}

type lxcInterface struct {
	Name            string         `json:"name"`
	HWAddr          string         `json:"hwaddr"`
	HardwareAddress string         `json:"hardware-address"`
	Inet            string         `json:"inet"`
	IPAddresses     []lxcIPAddress `json:"ip-addresses"`
}

func (i lxcInterface) mac() string {
	if m := normalizeMAC(i.HWAddr); m != "" {
		return m
	}
	return normalizeMAC(i.HardwareAddress)
}

func normalizeMAC(raw string) string {
	hw, err := net.ParseMAC(strings.TrimSpace(raw))
	if err != nil || len(hw) != 6 {
		return ""
	}
	return strings.ToLower(hw.String())
}

// parseNet0MAC extracts the hypervisor-configured MAC address from a Proxmox
// net0 config string (e.g. "virtio=AA:BB:CC:DD:EE:FF,..." for QEMU or
// "name=eth0,hwaddr=AA:BB:CC:DD:EE:FF,..." for LXC).
func parseNet0MAC(net0 string) string {
	for _, part := range strings.Split(net0, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "hwaddr", "macaddr", "virtio", "e1000", "e1000e", "rtl8139", "vmxnet3", "ne2k_pci", "pcnet", "i82551", "i82557b", "i82559er":
			if mac := normalizeMAC(v); mac != "" {
				return mac
			}
		}
	}
	return ""
}

// validGuestIPv4 parses raw (with optional /prefix) and verifies it is a
// usable, non-loopback, non-link-local, non-unspecified unicast IPv4 address
// that honors ExcludeIP and TenantCIDR when configured.
func (c *Client) validGuestIPv4(raw string) (string, bool) {
	ip, _, _ := strings.Cut(strings.TrimSpace(raw), "/")
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "", false
	}
	if !addr.Is4() || addr.Zone() != "" || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() || addr.IsMulticast() {
		return "", false
	}
	if c.cfg.ExcludeIP.IsValid() && addr == c.cfg.ExcludeIP {
		return "", false
	}
	if c.cfg.TenantCIDR.IsValid() && !c.cfg.TenantCIDR.Contains(addr) {
		return "", false
	}
	return addr.String(), true
}

// State returns the guest's current status and its private IPv4 address (empty
// while booting or before the guest agent/interface reports one).
func (c *Client) State(ctx context.Context, project, name string) (worker.InstanceState, error) {
	inst, err := c.findInstance(ctx, project, name)
	if err != nil {
		return worker.InstanceState{}, fmt.Errorf("proxmox state %s: %w", name, err)
	}
	node := url.PathEscape(c.cfg.Node)
	var cur currentStatusResp
	curPath := fmt.Sprintf("/nodes/%s/%s/%d/status/current", node, inst.Type, inst.VMID)
	if err := c.doJSON(ctx, http.MethodGet, curPath, nil, &cur); err != nil {
		return worker.InstanceState{}, fmt.Errorf("proxmox state %s: %w", name, err)
	}

	result := worker.InstanceState{Status: mapStatus(cur.Status)}
	if result.Status != "Running" {
		return result, nil
	}

	var net0MAC string
	var guestCfg guestNetConfig
	cfgPath := fmt.Sprintf("/nodes/%s/%s/%d/config", node, inst.Type, inst.VMID)
	if err := c.doJSON(ctx, http.MethodGet, cfgPath, nil, &guestCfg); err == nil {
		net0MAC = parseNet0MAC(guestCfg.Net0)
	} else if ctx.Err() != nil {
		return worker.InstanceState{}, fmt.Errorf("proxmox state %s: %w", name, err)
	} else {
		var apiErr *apiError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
			return worker.InstanceState{}, fmt.Errorf("proxmox state %s: %w", name, err)
		}
	}

	switch inst.Type {
	case "qemu":
		var netResp qgaNetResp
		netPath := fmt.Sprintf("/nodes/%s/qemu/%d/agent/network-get-interfaces", node, inst.VMID)
		if err := c.doJSON(ctx, http.MethodGet, netPath, nil, &netResp); err != nil {
			var apiErr *apiError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusInternalServerError {
				// Guest agent not booted yet; let waitForAddress keep polling.
				return result, nil
			}
			return worker.InstanceState{}, fmt.Errorf("proxmox state %s: %w", name, err)
		}
		slices.SortFunc(netResp.Result, func(a, b qgaInterface) int {
			return cmp.Compare(a.Name, b.Name)
		})
		for _, iface := range netResp.Result {
			if iface.Name == "lo" {
				continue
			}
			if net0MAC != "" && normalizeMAC(iface.HardwareAddress) != net0MAC {
				continue
			}
			for _, addr := range iface.IPAddresses {
				if addr.IPAddressType != "ipv4" {
					continue
				}
				if ip, ok := c.validGuestIPv4(addr.IPAddress); ok {
					result.IPv4 = ip
					break
				}
			}
			if result.IPv4 != "" {
				break
			}
		}

	case "lxc":
		var ifaces []lxcInterface
		netPath := fmt.Sprintf("/nodes/%s/lxc/%d/interfaces", node, inst.VMID)
		if err := c.doJSON(ctx, http.MethodGet, netPath, nil, &ifaces); err != nil {
			var apiErr *apiError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusInternalServerError {
				// Container network not ready yet; let waitForAddress keep polling.
				return result, nil
			}
			return worker.InstanceState{}, fmt.Errorf("proxmox state %s: %w", name, err)
		}
		slices.SortFunc(ifaces, func(a, b lxcInterface) int {
			return cmp.Compare(a.Name, b.Name)
		})
		for _, iface := range ifaces {
			if iface.Name == "lo" {
				continue
			}
			if net0MAC != "" && iface.mac() != net0MAC {
				continue
			}
			for _, addr := range iface.IPAddresses {
				if addr.IPAddressType != "inet" && addr.IPAddressType != "ipv4" {
					continue
				}
				if ip, ok := c.validGuestIPv4(addr.IPAddress); ok {
					result.IPv4 = ip
					break
				}
			}
			if result.IPv4 == "" && iface.Inet != "" {
				if ip, ok := c.validGuestIPv4(iface.Inet); ok {
					result.IPv4 = ip
				}
			}
			if result.IPv4 != "" {
				break
			}
		}
	}

	return result, nil
}

// SetPower runs the "start" or "stop" power action on a managed guest.
func (c *Client) SetPower(ctx context.Context, project, name, action string) error {
	if action != "start" && action != "stop" {
		return fmt.Errorf("proxmox power %s: unsupported action %q", name, action)
	}
	inst, err := c.findInstance(ctx, project, name)
	if err != nil {
		return fmt.Errorf("proxmox %s %s: %w", action, name, err)
	}
	node := url.PathEscape(c.cfg.Node)

	if action == "start" {
		var upid string
		path := fmt.Sprintf("/nodes/%s/%s/%d/status/start", node, inst.Type, inst.VMID)
		if err := c.doForm(ctx, http.MethodPost, path, nil, &upid); err != nil {
			return fmt.Errorf("proxmox start %s: %w", name, err)
		}
		if err := c.waitTask(ctx, upid); err != nil {
			return fmt.Errorf("proxmox start %s: %w", name, err)
		}
		return nil
	}

	// Graceful shutdown first, with fallback to hard stop if ACPI/guest agent fails.
	shutdownForm := url.Values{
		"timeout":   {"30"},
		"forceStop": {"1"},
	}
	var upid string
	shutdownPath := fmt.Sprintf("/nodes/%s/%s/%d/status/shutdown", node, inst.Type, inst.VMID)
	shutdownErr := c.doForm(ctx, http.MethodPost, shutdownPath, shutdownForm, &upid)
	if shutdownErr == nil {
		shutdownErr = c.waitTask(ctx, upid)
	}
	if shutdownErr == nil {
		return nil
	}
	if ctx.Err() != nil || errors.Is(shutdownErr, worker.ErrNotFound) {
		return fmt.Errorf("proxmox stop %s: %w", name, shutdownErr)
	}

	var stopUPID string
	stopPath := fmt.Sprintf("/nodes/%s/%s/%d/status/stop", node, inst.Type, inst.VMID)
	if err := c.doForm(ctx, http.MethodPost, stopPath, nil, &stopUPID); err != nil {
		return fmt.Errorf("proxmox stop %s: %w", name, err)
	}
	if err := c.waitTask(ctx, stopUPID); err != nil {
		return fmt.Errorf("proxmox stop %s: %w", name, err)
	}
	return nil
}

// Delete force-stops (if running) and purges a managed guest.
func (c *Client) Delete(ctx context.Context, project, name string) error {
	inst, err := c.findInstance(ctx, project, name)
	if err != nil {
		return fmt.Errorf("proxmox delete %s: %w", name, err)
	}
	node := url.PathEscape(c.cfg.Node)
	if strings.EqualFold(inst.Status, "running") {
		var stopUPID string
		stopPath := fmt.Sprintf("/nodes/%s/%s/%d/status/stop", node, inst.Type, inst.VMID)
		if err := c.doForm(ctx, http.MethodPost, stopPath, nil, &stopUPID); err != nil {
			return fmt.Errorf("proxmox delete %s: force stop: %w", name, err)
		}
		if err := c.waitTask(ctx, stopUPID); err != nil {
			return fmt.Errorf("proxmox delete %s: force stop task: %w", name, err)
		}
	}

	var delUPID string
	delPath := fmt.Sprintf("/nodes/%s/%s/%d?purge=1&destroy-unreferenced-disks=1", node, inst.Type, inst.VMID)
	if err := c.doJSON(ctx, http.MethodDelete, delPath, nil, &delUPID); err != nil {
		return fmt.Errorf("proxmox delete %s: %w", name, err)
	}
	if err := c.waitTask(ctx, delUPID); err != nil {
		return fmt.Errorf("proxmox delete %s: %w", name, err)
	}
	c.clearTOFUKey(project, name)
	return nil
}

func validateGuestPath(path string) error {
	if path == "" || path[0] != '/' || strings.ContainsRune(path, 0) {
		return fmt.Errorf("invalid guest path %q: must be an absolute path without NUL bytes", path)
	}
	return nil
}

func normalizeFileMode(mode int) (string, error) {
	if mode < 0 || mode > 0o7777 {
		return "", fmt.Errorf("invalid file mode %o: must be in range 0..07777", mode)
	}
	if mode == 0 {
		mode = 0o644
	}
	return fmt.Sprintf("%04o", mode), nil
}

// Exec runs argv in the guest with stdin closed, dispatching to QGA for VMs
// and pinned SSH for LXC containers.
func (c *Client) Exec(ctx context.Context, project, name string, argv []string, timeout time.Duration) worker.ExecResult {
	inst, err := c.findInstance(ctx, project, name)
	if err != nil {
		return worker.ExecResult{Output: fmt.Sprintf("proxmox exec %s: %v", name, err)}
	}
	switch inst.Type {
	case "qemu":
		return c.agentExecResult(ctx, inst.VMID, name, argv, timeout)
	case "lxc":
		return c.sshExec(ctx, project, name, argv, timeout)
	default:
		return worker.ExecResult{Output: fmt.Sprintf("proxmox exec %s: unsupported instance type %q", name, inst.Type)}
	}
}

// Run executes one agent command with bounded separate stdout/stderr streams.
func (c *Client) Run(ctx context.Context, project, name string, spec worker.RunSpec) worker.RunResult {
	inst, err := c.findInstance(ctx, project, name)
	if err != nil {
		return worker.RunResult{Err: fmt.Errorf("proxmox exec %s: %w", name, err)}
	}
	switch inst.Type {
	case "qemu":
		return c.agentRun(ctx, inst.VMID, name, spec)
	case "lxc":
		return c.sshRun(ctx, project, name, spec)
	default:
		return worker.RunResult{Err: fmt.Errorf("proxmox exec %s: unsupported instance type %q", name, inst.Type)}
	}
}

// ReadFile returns up to maxBytes of the guest file at path, keeping its head.
func (c *Client) ReadFile(ctx context.Context, project, name, path string, maxBytes int) ([]byte, bool, error) {
	if err := validateGuestPath(path); err != nil {
		return nil, false, fmt.Errorf("proxmox read %s: %w", name, err)
	}
	inst, err := c.findInstance(ctx, project, name)
	if err != nil {
		return nil, false, fmt.Errorf("proxmox read %s %s: %w", name, path, err)
	}
	switch inst.Type {
	case "qemu":
		return c.agentReadFile(ctx, inst.VMID, name, path, maxBytes)
	case "lxc":
		return c.sshReadFile(ctx, project, name, path, maxBytes)
	default:
		return nil, false, fmt.Errorf("proxmox read %s %s: unsupported instance type %q", name, path, inst.Type)
	}
}

// WriteFile atomically replaces the guest file at path (uid/gid 0). A zero mode means 0644.
func (c *Client) WriteFile(ctx context.Context, project, name, path string, content []byte, mode int) error {
	if err := validateGuestPath(path); err != nil {
		return fmt.Errorf("proxmox write %s: %w", name, err)
	}
	if _, err := normalizeFileMode(mode); err != nil {
		return fmt.Errorf("proxmox write %s %s: %w", name, path, err)
	}
	inst, err := c.findInstance(ctx, project, name)
	if err != nil {
		return fmt.Errorf("proxmox write %s %s: %w", name, path, err)
	}
	switch inst.Type {
	case "qemu":
		return c.agentWriteFile(ctx, inst.VMID, name, path, content, mode)
	case "lxc":
		return c.sshWriteFile(ctx, project, name, path, content, mode)
	default:
		return fmt.Errorf("proxmox write %s %s: unsupported instance type %q", name, path, inst.Type)
	}
}
