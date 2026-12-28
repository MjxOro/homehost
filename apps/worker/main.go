// Command homehost-worker is the host-side provisioning loop. It runs under
// systemd (infra/worker/homehost-worker.service on Incus hosts, or
// infra/worker/homehost-worker.proxmox.service on a Proxmox control-plane VM)
// with the repo checkout as its working directory.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/worker/internal/incus"
	"github.com/MjxOro/homehost/apps/worker/internal/proxmox"
	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

const (
	providerIncus   = "incus"
	providerProxmox = "proxmox"

	defaultProxmoxVMIDMin = 10000
	defaultProxmoxVMIDMax = 19999

	// maxSecretFileBytes caps secret and private-key file reads.
	maxSecretFileBytes = 64 << 10
)

func main() {
	logger := log.New(os.Stderr, "", 0)
	if err := run(logger); err != nil {
		logger.Fatal(err)
	}
}

func envIntFrom(getenv func(string) string, name string, fallback int) (int, error) {
	raw := getenv(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return n, nil
}

func envInt(name string, fallback int) (int, error) {
	return envIntFrom(os.Getenv, name, fallback)
}

func envBoolFrom(getenv func(string) string, name string, fallback bool) (bool, error) {
	raw := getenv(name)
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func resolveProvider(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", providerIncus:
		return providerIncus, nil
	case providerProxmox:
		return providerProxmox, nil
	default:
		return "", fmt.Errorf("WORKER_PROVIDER: unsupported provider %q (want incus or proxmox)", raw)
	}
}

func parseTenantCIDR(envName, raw string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(raw)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%s: %q is not a CIDR prefix: %w", envName, raw, err)
	}
	if !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%s: %q must be an IPv4 CIDR", envName, raw)
	}
	return prefix.Masked(), nil
}

// tenantCIDRFromEnv parses the optional tenant IPv4 CIDR from
// WORKER_TENANT_CIDR, falling back to PROXMOX_TENANT_CIDR when running the
// Proxmox provider and WORKER_TENANT_CIDR is unset.
func tenantCIDRFromEnv(getenv func(string) string, provider string) (netip.Prefix, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if raw := strings.TrimSpace(getenv("WORKER_TENANT_CIDR")); raw != "" {
		return parseTenantCIDR("WORKER_TENANT_CIDR", raw)
	}
	if provider == providerProxmox {
		if raw := strings.TrimSpace(getenv("PROXMOX_TENANT_CIDR")); raw != "" {
			return parseTenantCIDR("PROXMOX_TENANT_CIDR", raw)
		}
	}
	return netip.Prefix{}, nil
}

// readPrivateFile reads a secret or private key from path after verifying
// with os.Lstat that it is a regular file (never a symlink) with no group or
// world permission bits set (e.g. 0600 or 0400). Errors never include file
// contents.
func readPrivateFile(envName, path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("%s: stat %q: %w", envName, path, err)
	}
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %q must be a regular file, not a symlink", envName, path)
	}
	if !mode.IsRegular() {
		return nil, fmt.Errorf("%s: %q must be a regular file", envName, path)
	}
	if perm := mode.Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("%s: %q has insecure permissions %04o (must not be group- or world-accessible, e.g. 0600 or 0400)", envName, path, perm)
	}

	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: open %q: %w", envName, path, err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s: stat %q: %w", envName, path, err)
	}
	if !os.SameFile(info, finfo) || !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %q must be a regular file", envName, path)
	}
	if perm := finfo.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("%s: %q has insecure permissions %04o (must not be group- or world-accessible, e.g. 0600 or 0400)", envName, path, perm)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: read %q: %w", envName, path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s: %q exceeds maximum allowed size (%d bytes)", envName, path, maxBytes)
	}
	return data, nil
}

// proxmoxConfigFromEnv parses and validates the Proxmox VE environment
// contract (docs/proxmox.md, infra/proxmox/worker.proxmox.env.example). Secret
// values and private key material are never written to logs or errors.
func proxmoxConfigFromEnv(
	getenv func(string) string,
	envTag string,
	gatewaySourceIP netip.Addr,
	hostKeys worker.HostKeyLookup,
	logger *log.Logger,
) (proxmox.Config, worker.GatewayKey, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	apiURL := strings.TrimSpace(getenv("PROXMOX_API_URL"))
	if apiURL == "" {
		return proxmox.Config{}, worker.GatewayKey{}, errors.New("PROXMOX_API_URL is required")
	}
	node := strings.TrimSpace(getenv("PROXMOX_NODE"))
	if node == "" {
		return proxmox.Config{}, worker.GatewayKey{}, errors.New("PROXMOX_NODE is required")
	}
	tokenID := strings.TrimSpace(getenv("PROXMOX_TOKEN_ID"))
	if tokenID == "" {
		return proxmox.Config{}, worker.GatewayKey{}, errors.New("PROXMOX_TOKEN_ID is required")
	}

	secretFile := strings.TrimSpace(getenv("PROXMOX_TOKEN_SECRET_FILE"))
	secretInline := getenv("PROXMOX_TOKEN_SECRET")
	if secretFile != "" && secretInline != "" {
		return proxmox.Config{}, worker.GatewayKey{}, errors.New("PROXMOX_TOKEN_SECRET_FILE and PROXMOX_TOKEN_SECRET cannot both be set")
	}
	var tokenSecret string
	switch {
	case secretFile != "":
		raw, err := readPrivateFile("PROXMOX_TOKEN_SECRET_FILE", secretFile, maxSecretFileBytes)
		if err != nil {
			return proxmox.Config{}, worker.GatewayKey{}, err
		}
		tokenSecret = strings.TrimSpace(string(raw))
		if tokenSecret == "" {
			return proxmox.Config{}, worker.GatewayKey{}, fmt.Errorf("PROXMOX_TOKEN_SECRET_FILE: %q is empty", secretFile)
		}
	case secretInline != "":
		if strings.TrimSpace(secretInline) == "" {
			return proxmox.Config{}, worker.GatewayKey{}, errors.New("PROXMOX_TOKEN_SECRET is empty")
		}
		tokenSecret = secretInline
	default:
		return proxmox.Config{}, worker.GatewayKey{}, errors.New("PROXMOX_TOKEN_SECRET_FILE or PROXMOX_TOKEN_SECRET is required")
	}

	storage := strings.TrimSpace(getenv("PROXMOX_STORAGE"))
	if storage == "" {
		return proxmox.Config{}, worker.GatewayKey{}, errors.New("PROXMOX_STORAGE is required")
	}
	bridge := strings.TrimSpace(getenv("PROXMOX_BRIDGE"))

	vlanTag, err := envIntFrom(getenv, "PROXMOX_VLAN_TAG", 0)
	if err != nil {
		return proxmox.Config{}, worker.GatewayKey{}, err
	}
	vmidMin, err := envIntFrom(getenv, "PROXMOX_VMID_MIN", defaultProxmoxVMIDMin)
	if err != nil {
		return proxmox.Config{}, worker.GatewayKey{}, err
	}
	if vmidMin < 100 {
		return proxmox.Config{}, worker.GatewayKey{}, fmt.Errorf("PROXMOX_VMID_MIN: %d must be >= 100", vmidMin)
	}
	vmidMax, err := envIntFrom(getenv, "PROXMOX_VMID_MAX", defaultProxmoxVMIDMax)
	if err != nil {
		return proxmox.Config{}, worker.GatewayKey{}, err
	}
	if vmidMax <= vmidMin || vmidMax > 999999999 {
		return proxmox.Config{}, worker.GatewayKey{}, fmt.Errorf("PROXMOX_VMID_MAX: %d must be > PROXMOX_VMID_MIN (%d) and <= 999999999", vmidMax, vmidMin)
	}

	caCertFile := strings.TrimSpace(getenv("PROXMOX_CA_CERT_FILE"))
	tlsInsecure, err := envBoolFrom(getenv, "PROXMOX_TLS_INSECURE", false)
	if err != nil {
		return proxmox.Config{}, worker.GatewayKey{}, err
	}
	fullClone, err := envBoolFrom(getenv, "PROXMOX_FULL_CLONE", false)
	if err != nil {
		return proxmox.Config{}, worker.GatewayKey{}, err
	}
	firewall, err := envBoolFrom(getenv, "PROXMOX_FIREWALL", true)
	if err != nil {
		return proxmox.Config{}, worker.GatewayKey{}, err
	}

	templateEnvs := []struct {
		env   string
		alias string
	}{
		{"PROXMOX_TEMPLATE_CONTAINER", "homehost/ubuntu-24.04/container"},
		{"PROXMOX_TEMPLATE_CONTAINER_GPU", "homehost/ubuntu-24.04/container-gpu"},
		{"PROXMOX_TEMPLATE_VM", "homehost/ubuntu-24.04/vm"},
		{"PROXMOX_TEMPLATE_DESKTOP_XFCE", "homehost/ubuntu-24.04/desktop-xfce"},
	}
	var templates map[string]string
	for _, te := range templateEnvs {
		if v := strings.TrimSpace(getenv(te.env)); v != "" {
			if templates == nil {
				templates = make(map[string]string)
			}
			templates[te.alias] = v
		}
	}

	tenantCIDR, err := tenantCIDRFromEnv(getenv, providerProxmox)
	if err != nil {
		return proxmox.Config{}, worker.GatewayKey{}, err
	}

	workerKeyFile := strings.TrimSpace(getenv("PROXMOX_WORKER_SSH_KEY_FILE"))
	workerSourceRaw := strings.TrimSpace(getenv("PROXMOX_WORKER_SSH_SOURCE_IP"))
	if (workerKeyFile == "") != (workerSourceRaw == "") {
		return proxmox.Config{}, worker.GatewayKey{}, errors.New("PROXMOX_WORKER_SSH_KEY_FILE and PROXMOX_WORKER_SSH_SOURCE_IP must either both be set or both be unset")
	}
	var (
		workerSSHKey   ssh.Signer
		workerKey      worker.GatewayKey
		workerSourceIP netip.Addr
	)
	if workerKeyFile != "" {
		sourceIP, err := netip.ParseAddr(workerSourceRaw)
		if err != nil || sourceIP.Zone() != "" {
			return proxmox.Config{}, worker.GatewayKey{}, fmt.Errorf("PROXMOX_WORKER_SSH_SOURCE_IP: %q is not an IP address", workerSourceRaw)
		}
		sourceIP = sourceIP.Unmap()

		rawKey, err := readPrivateFile("PROXMOX_WORKER_SSH_KEY_FILE", workerKeyFile, maxSecretFileBytes)
		if err != nil {
			return proxmox.Config{}, worker.GatewayKey{}, err
		}
		signer, err := ssh.ParsePrivateKey(rawKey)
		if err != nil {
			return proxmox.Config{}, worker.GatewayKey{}, fmt.Errorf("PROXMOX_WORKER_SSH_KEY_FILE: parse %q: %w", workerKeyFile, err)
		}
		pinned, err := worker.PinPublicKey(signer.PublicKey(), sourceIP, "homehost-worker")
		if err != nil {
			return proxmox.Config{}, worker.GatewayKey{}, fmt.Errorf("PROXMOX_WORKER_SSH_KEY_FILE: %w", err)
		}
		workerSSHKey = signer
		workerKey = pinned
		workerSourceIP = sourceIP
	}

	var excludeIP netip.Addr
	switch {
	case workerSourceIP.IsValid() && workerSourceIP.Is4():
		excludeIP = workerSourceIP
	case gatewaySourceIP.IsValid() && gatewaySourceIP.Unmap().Is4():
		excludeIP = gatewaySourceIP.Unmap()
	}

	if tlsInsecure && logger != nil {
		logger.Print("WARNING: PROXMOX_TLS_INSECURE=true disables TLS certificate verification; never use in production")
	}

	pveCfg := proxmox.Config{
		APIURL:             apiURL,
		Node:               node,
		TokenID:            tokenID,
		TokenSecret:        tokenSecret,
		Storage:            storage,
		Bridge:             bridge,
		VLANTag:            vlanTag,
		VMIDMin:            vmidMin,
		VMIDMax:            vmidMax,
		CACertFile:         caCertFile,
		InsecureSkipVerify: tlsInsecure,
		FullClone:          fullClone,
		Firewall:           &firewall,
		EnvTag:             envTag,
		Templates:          templates,
		WorkerSSHKey:       workerSSHKey,
		HostKeys:           hostKeys,
		TenantCIDR:         tenantCIDR,
		ExcludeIP:          excludeIP,
	}
	return pveCfg, workerKey, nil
}

// proxmoxExtraNodeSpec is one entry in the JSON array file referenced by
// PROXMOX_EXTRA_NODES_FILE. Omitted optional fields inherit from the primary
// Proxmox node config; shared fields (EnvTag, WorkerSSHKey, HostKeys,
// TenantCIDR, ExcludeIP) are always inherited and never accepted from the file.
type proxmoxExtraNodeSpec struct {
	APIURL          string            `json:"apiUrl"`
	Node            string            `json:"node"`
	TokenID         string            `json:"tokenId"`
	TokenSecretFile string            `json:"tokenSecretFile"`
	TokenSecret     string            `json:"tokenSecret"`
	CACertFile      string            `json:"caCertFile"`
	TLSInsecure     *bool             `json:"tlsInsecure"`
	Storage         string            `json:"storage"`
	Bridge          string            `json:"bridge"`
	VLANTag         *int              `json:"vlanTag"`
	VMIDMin         *int              `json:"vmidMin"`
	VMIDMax         *int              `json:"vmidMax"`
	FullClone       *bool             `json:"fullClone"`
	Firewall        *bool             `json:"firewall"`
	GPU             bool              `json:"gpu"`
	MaxMemoryMB     int               `json:"maxMemoryMb"`
	Weight          int               `json:"weight"`
	Templates       map[string]string `json:"templates"`
}

// buildProxmoxPool constructs the multi-node pool when
// PROXMOX_EXTRA_NODES_FILE is set, or returns (nil, nil) for single-node mode.
// The primary node's optional scheduling attributes come from PROXMOX_GPU,
// PROXMOX_MAX_MEMORY_MB, and PROXMOX_WEIGHT.
func buildProxmoxPool(
	getenv func(string) string,
	primaryCfg proxmox.Config,
	primaryClient *proxmox.Client,
	logger *log.Logger,
) (*proxmox.Pool, error) {
	file := strings.TrimSpace(getenv("PROXMOX_EXTRA_NODES_FILE"))
	if file == "" {
		return nil, nil
	}

	primaryGPU, err := envBoolFrom(getenv, "PROXMOX_GPU", false)
	if err != nil {
		return nil, err
	}
	primaryMaxMem, err := envIntFrom(getenv, "PROXMOX_MAX_MEMORY_MB", 0)
	if err != nil {
		return nil, err
	}
	if primaryMaxMem < 0 {
		return nil, fmt.Errorf("PROXMOX_MAX_MEMORY_MB: %d must be >= 0", primaryMaxMem)
	}
	primaryWeight, err := envIntFrom(getenv, "PROXMOX_WEIGHT", 1)
	if err != nil {
		return nil, err
	}
	if primaryWeight < 0 {
		return nil, fmt.Errorf("PROXMOX_WEIGHT: %d must be >= 0", primaryWeight)
	}

	nodes := []proxmox.PoolNode{{
		Client:      primaryClient,
		GPU:         primaryGPU,
		MaxMemoryMB: primaryMaxMem,
		Weight:      primaryWeight,
	}}

	raw, err := readPrivateFile("PROXMOX_EXTRA_NODES_FILE", file, maxSecretFileBytes)
	if err != nil {
		return nil, err
	}
	var specs []proxmoxExtraNodeSpec
	if err := json.Unmarshal(raw, &specs); err != nil {
		return nil, fmt.Errorf("PROXMOX_EXTRA_NODES_FILE: parse %q: %w", file, err)
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("PROXMOX_EXTRA_NODES_FILE: %q contains no nodes", file)
	}

	primaryFirewall := true
	if primaryCfg.Firewall != nil {
		primaryFirewall = *primaryCfg.Firewall
	}

	for i, spec := range specs {
		label := fmt.Sprintf("PROXMOX_EXTRA_NODES_FILE[%d]", i)
		apiURL := strings.TrimSpace(spec.APIURL)
		if apiURL == "" {
			return nil, fmt.Errorf("%s: apiUrl is required", label)
		}
		nodeName := strings.TrimSpace(spec.Node)
		if nodeName == "" {
			return nil, fmt.Errorf("%s: node is required", label)
		}
		tokenID := strings.TrimSpace(spec.TokenID)
		if tokenID == "" {
			tokenID = primaryCfg.TokenID
		}
		if strings.HasPrefix(strings.ToLower(tokenID), "root@pam!") {
			return nil, fmt.Errorf("%s: refusing root@pam API token for node %q", label, nodeName)
		}

		secretFile := strings.TrimSpace(spec.TokenSecretFile)
		secretInline := spec.TokenSecret
		if secretFile != "" && secretInline != "" {
			return nil, fmt.Errorf("%s: tokenSecretFile and tokenSecret cannot both be set", label)
		}
		var tokenSecret string
		switch {
		case secretFile != "":
			secretRaw, err := readPrivateFile(label+" tokenSecretFile", secretFile, maxSecretFileBytes)
			if err != nil {
				return nil, err
			}
			tokenSecret = strings.TrimSpace(string(secretRaw))
			if tokenSecret == "" {
				return nil, fmt.Errorf("%s: tokenSecretFile %q is empty", label, secretFile)
			}
		case secretInline != "":
			if strings.TrimSpace(secretInline) == "" {
				return nil, fmt.Errorf("%s: tokenSecret is empty", label)
			}
			tokenSecret = secretInline
		default:
			return nil, fmt.Errorf("%s: tokenSecretFile or tokenSecret is required", label)
		}

		storage := strings.TrimSpace(spec.Storage)
		if storage == "" {
			return nil, fmt.Errorf("%s: storage is required", label)
		}
		if spec.MaxMemoryMB < 0 {
			return nil, fmt.Errorf("%s: maxMemoryMb %d must be >= 0", label, spec.MaxMemoryMB)
		}
		if spec.Weight < 0 {
			return nil, fmt.Errorf("%s: weight %d must be >= 0", label, spec.Weight)
		}

		bridge := strings.TrimSpace(spec.Bridge)
		if bridge == "" {
			bridge = primaryCfg.Bridge
		}
		vlanTag := primaryCfg.VLANTag
		if spec.VLANTag != nil {
			vlanTag = *spec.VLANTag
		}
		vmidMin := primaryCfg.VMIDMin
		if spec.VMIDMin != nil {
			vmidMin = *spec.VMIDMin
		}
		vmidMax := primaryCfg.VMIDMax
		if spec.VMIDMax != nil {
			vmidMax = *spec.VMIDMax
		}
		fullClone := primaryCfg.FullClone
		if spec.FullClone != nil {
			fullClone = *spec.FullClone
		}
		firewall := primaryFirewall
		if spec.Firewall != nil {
			firewall = *spec.Firewall
		}
		tlsInsecure := primaryCfg.InsecureSkipVerify
		if spec.TLSInsecure != nil {
			tlsInsecure = *spec.TLSInsecure
		}
		caCertFile := strings.TrimSpace(spec.CACertFile)
		if caCertFile == "" {
			caCertFile = primaryCfg.CACertFile
		}
		var templates map[string]string
		if len(primaryCfg.Templates) > 0 {
			templates = make(map[string]string, len(primaryCfg.Templates))
			for k, v := range primaryCfg.Templates {
				templates[k] = v
			}
		}
		for k, v := range spec.Templates {
			if v == "" {
				continue
			}
			if templates == nil {
				templates = make(map[string]string)
			}
			templates[k] = v
		}

		if tlsInsecure && logger != nil {
			logger.Printf("WARNING: %s: tlsInsecure=true disables TLS certificate verification for node %q; never use in production", label, nodeName)
		}

		cfg := proxmox.Config{
			APIURL:             apiURL,
			Node:               nodeName,
			TokenID:            tokenID,
			TokenSecret:        tokenSecret,
			Storage:            storage,
			Bridge:             bridge,
			VLANTag:            vlanTag,
			VMIDMin:            vmidMin,
			VMIDMax:            vmidMax,
			CACertFile:         caCertFile,
			InsecureSkipVerify: tlsInsecure,
			FullClone:          fullClone,
			Firewall:           &firewall,
			EnvTag:             primaryCfg.EnvTag,
			Templates:          templates,
			WorkerSSHKey:       primaryCfg.WorkerSSHKey,
			HostKeys:           primaryCfg.HostKeys,
			TenantCIDR:         primaryCfg.TenantCIDR,
			ExcludeIP:          primaryCfg.ExcludeIP,
		}
		client, err := proxmox.New(cfg)
		if err != nil {
			return nil, fmt.Errorf("%s (node %q): %w", label, nodeName, err)
		}
		nodes = append(nodes, proxmox.PoolNode{
			Client:      client,
			GPU:         spec.GPU,
			MaxMemoryMB: spec.MaxMemoryMB,
			Weight:      spec.Weight,
		})
	}

	pool, err := proxmox.NewPool(nodes, logger)
	if err != nil {
		return nil, err
	}
	if logger != nil {
		for _, n := range nodes {
			capDesc := "uncapped"
			if n.MaxMemoryMB > 0 {
				capDesc = fmt.Sprintf("maxMemoryMb=%d", n.MaxMemoryMB)
			}
			weight := n.Weight
			if weight <= 0 {
				weight = 1
			}
			logger.Printf("proxmox pool node: name=%s gpu=%t %s weight=%d", n.Client.NodeName(), n.GPU, capDesc, weight)
		}
	}
	return pool, nil
}

// openRuntime selects and constructs the configured compute provider
// (WORKER_PROVIDER: "incus" default, or "proxmox").
func openRuntime(
	getenv func(string) string,
	envTag string,
	gatewaySourceIP netip.Addr,
	hostKeys worker.HostKeyLookup,
	logger *log.Logger,
	connectIncus func() (worker.Runtime, error),
) (worker.Runtime, worker.GatewayKey, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	provider, err := resolveProvider(getenv("WORKER_PROVIDER"))
	if err != nil {
		return nil, worker.GatewayKey{}, err
	}
	switch provider {
	case providerIncus:
		if connectIncus == nil {
			connectIncus = func() (worker.Runtime, error) {
				c, err := incus.Connect()
				if err != nil {
					return nil, err
				}
				return c, nil
			}
		}
		rt, err := connectIncus()
		if err != nil {
			return nil, worker.GatewayKey{}, err
		}
		return rt, worker.GatewayKey{}, nil
	case providerProxmox:
		pveCfg, workerKey, err := proxmoxConfigFromEnv(getenv, envTag, gatewaySourceIP, hostKeys, logger)
		if err != nil {
			return nil, worker.GatewayKey{}, err
		}
		client, err := proxmox.New(pveCfg)
		if err != nil {
			return nil, worker.GatewayKey{}, err
		}
		pool, err := buildProxmoxPool(getenv, pveCfg, client, logger)
		if err != nil {
			return nil, worker.GatewayKey{}, err
		}
		if pool != nil {
			return pool, workerKey, nil
		}
		return client, workerKey, nil
	default:
		return nil, worker.GatewayKey{}, fmt.Errorf("WORKER_PROVIDER: unsupported provider %q (want incus or proxmox)", provider)
	}
}

// gatewayEnv reads the optional SSH gateway settings: SSH_GATEWAY_SOURCE_IP
// (the gateway's upstream source address, pinned with from= on boxes) and
// SSH_GATEWAY_PUBKEY_FILE (the gateway's client public key, installed on
// every box). Either one set but unusable fails startup, and so does a key
// without a source IP: the gateway key is only ever installed pinned.
func gatewayEnv() (worker.GatewayKey, netip.Addr, error) {
	var sourceIP netip.Addr
	if raw := os.Getenv("SSH_GATEWAY_SOURCE_IP"); raw != "" {
		addr, err := netip.ParseAddr(raw)
		if err != nil || addr.Zone() != "" {
			return worker.GatewayKey{}, netip.Addr{}, fmt.Errorf("SSH_GATEWAY_SOURCE_IP: %q is not an IP address", raw)
		}
		sourceIP = addr.Unmap()
	}
	path := os.Getenv("SSH_GATEWAY_PUBKEY_FILE")
	if path == "" {
		return worker.GatewayKey{}, sourceIP, nil
	}
	if !sourceIP.IsValid() {
		return worker.GatewayKey{}, netip.Addr{}, errors.New("SSH_GATEWAY_PUBKEY_FILE is set but SSH_GATEWAY_SOURCE_IP is not: the gateway key is only installed pinned to its source IP")
	}
	pub, err := os.ReadFile(path)
	if err != nil {
		return worker.GatewayKey{}, netip.Addr{}, fmt.Errorf("SSH_GATEWAY_PUBKEY_FILE: %w", err)
	}
	key, err := worker.ParseGatewayKey(pub, sourceIP)
	if err != nil {
		return worker.GatewayKey{}, netip.Addr{}, fmt.Errorf("SSH_GATEWAY_PUBKEY_FILE %s: %w", path, err)
	}
	return key, sourceIP, nil
}

func run(logger *log.Logger) error {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	ints := map[string]int{
		"WORKER_POLL_MS":            2000,
		"WORKER_PROVISION_ATTEMPTS": 5,
		"WORKER_TEARDOWN_ATTEMPTS":  25,
		"WORKER_POWER_ATTEMPTS":     5,
		"WORKER_BOOT_TIMEOUT_MS":    240000,
		"WORKER_READY_TIMEOUT_MS":   120000,
		"WORKER_SETUP_ATTEMPTS":     3,
		"WORKER_EXEC_CONCURRENCY":   8,
	}
	for name, fallback := range ints {
		n, err := envInt(name, fallback)
		if err != nil {
			return err
		}
		ints[name] = n
	}
	gatewayKey, gatewaySourceIP, err := gatewayEnv()
	if err != nil {
		return err
	}
	provider, err := resolveProvider(os.Getenv("WORKER_PROVIDER"))
	if err != nil {
		return err
	}
	tenantCIDR, err := tenantCIDRFromEnv(os.Getenv, provider)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cfg := worker.Config{
		PollInterval:      time.Duration(ints["WORKER_POLL_MS"]) * time.Millisecond,
		ProvisionAttempts: ints["WORKER_PROVISION_ATTEMPTS"],
		TeardownAttempts:  ints["WORKER_TEARDOWN_ATTEMPTS"],
		PowerAttempts:     ints["WORKER_POWER_ATTEMPTS"],
		SetupAttempts:     ints["WORKER_SETUP_ATTEMPTS"],
		BootTimeout:       time.Duration(ints["WORKER_BOOT_TIMEOUT_MS"]) * time.Millisecond,
		ReadyTimeout:      time.Duration(ints["WORKER_READY_TIMEOUT_MS"]) * time.Millisecond,
		IPv6Prefix:        os.Getenv("IPV6_PREFIX"),
		Env:               envOr("WORKER_ENV", "prod"),
		BaseDomain:        os.Getenv("WORKER_BASE_DOMAIN"),
		// Route files live in the checkout: the worker's cwd is the repo root.
		RoutesDir:       filepath.Join(cwd, "infra", "traefik", "routes"),
		ExecConcurrency: ints["WORKER_EXEC_CONCURRENCY"],
		GatewayKey:      gatewayKey,
		GatewaySourceIP: gatewaySourceIP,
		TenantCIDR:      tenantCIDR,
	}

	poolCfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return fmt.Errorf("DATABASE_URL: %w", err)
	}
	poolCfg.MaxConns = 4
	db, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		return err
	}
	defer db.Close()

	runtime, workerKey, err := openRuntime(
		os.Getenv,
		cfg.Env,
		cfg.GatewaySourceIP,
		worker.LookupSSHHostKeys(db, cfg.BaseDomain),
		logger,
		nil,
	)
	if err != nil {
		return err
	}
	cfg.WorkerKey = workerKey
	var dns worker.DNS
	if token := os.Getenv("CF_DNS_API_TOKEN"); token != "" {
		dns = worker.NewCloudflare(token)
	}

	w := worker.New(cfg, db, runtime, dns, logger)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signals
		w.Shutdown()
	}()
	return w.Run()
}
