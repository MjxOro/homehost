// Package proxmox implements worker.Runtime against the Proxmox VE REST API.
// VMs execute guest operations through the QEMU Guest Agent API; LXC
// containers use an SSH worker key with strict host-key pinning.
package proxmox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

// HomehostTag marks every Proxmox guest owned by Homehost. The blast-radius
// guard refuses to touch any guest without this tag.
const HomehostTag = "homehost"

const (
	// callTimeout bounds every asynchronous Proxmox task and guest file op,
	// matching the 5-minute ceiling used by the Incus runtime.
	callTimeout = 5 * time.Minute

	// outputTail is how much combined guest output Exec keeps.
	outputTail = 8000

	// maxResponseBytes caps every Proxmox API response body read.
	maxResponseBytes = 8 << 20

	defaultBridge       = "vmbr1"
	defaultVMIDMin      = 10000
	defaultVMIDMax      = 19999
	defaultSSHPort      = 22
	defaultPollInterval = 500 * time.Millisecond

	// hostKeysMarker matches worker's SSH baseline output marker for
	// first-boot TOFU cross-verification on LXC containers.
	hostKeysMarker = "HOMEHOST_SSH_HOST_KEYS"
)

var (
	reNode        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	reTokenID     = regexp.MustCompile(`^[a-zA-Z0-9._-]+@[a-zA-Z0-9._-]+![a-zA-Z0-9._-]+$`)
	reStorage     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	reBridge      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,15}$`)
	reEnvTag      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	reProject     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	reName        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	rePVENotFound = regexp.MustCompile(`(?i)(configuration file .* does not exist|pool .* does not exist|vm [0-9]+ does not exist|container [0-9]+ does not exist)`)

	defaultTemplates = map[string]string{
		"homehost/ubuntu-24.04/container":     "homehost-ubuntu-2404-container",
		"homehost/ubuntu-24.04/container-gpu": "homehost-ubuntu-2404-container-gpu",
		"homehost/ubuntu-24.04/vm":            "homehost-ubuntu-2404-vm",
		"homehost/ubuntu-24.04/desktop-xfce":  "homehost-ubuntu-2404-desktop-xfce",
	}
)

// Config configures a Proxmox VE worker.Runtime client.
type Config struct {
	// APIURL is the base HTTPS URL of the Proxmox VE API (e.g. https://pve.local:8006).
	APIURL string
	// Node is the target Proxmox node name.
	Node string
	// TokenID is the API token identifier (user@realm!tokenid). root@pam! tokens are refused.
	TokenID string
	// TokenSecret is the API token secret UUID. Never logged or included in errors.
	TokenSecret string
	// Storage is the Proxmox storage ID used for full clones.
	Storage string
	// Bridge is the guest network bridge; defaults to "vmbr1".
	Bridge string
	// VLANTag is an optional 802.1Q VLAN tag (1..4094). Zero leaves VLAN untagged.
	VLANTag int
	// TenantCIDR optionally restricts accepted guest IPv4 addresses to a tenant subnet.
	TenantCIDR netip.Prefix
	// ExcludeIP optionally excludes a host/gateway IPv4 address from guest State results.
	ExcludeIP netip.Addr
	// VMIDMin and VMIDMax bound the managed tenant VMID range (defaults 10000..19999).
	VMIDMin int
	VMIDMax int
	// CACertFile is an optional PEM CA bundle for verifying Proxmox's TLS certificate.
	CACertFile string
	// InsecureSkipVerify disables TLS verification when true (default false).
	InsecureSkipVerify bool
	// FullClone requests full clones instead of linked clones when true (default false).
	FullClone bool
	// Firewall toggles firewall=1 on guest NICs; nil defaults to true.
	Firewall *bool
	// EnvTag optionally adds an env-<EnvTag> tag to launched guests.
	EnvTag string
	// Templates maps canonical Homehost image aliases to PVE template names or numeric VMIDs.
	Templates map[string]string
	// WorkerSSHKey signs worker-to-LXC SSH connections for exec and file operations.
	WorkerSSHKey ssh.Signer
	// HostKeys looks up persisted ssh_host_keys for strict host-key pinning on LXC SSH.
	HostKeys worker.HostKeyLookup
	// SSHPort is the SSH port used for LXC exec; defaults to 22.
	SSHPort int
	// PollInterval controls UPID and QGA exec polling cadence; defaults to 500ms.
	PollInterval time.Duration
	// HTTPClient optionally overrides the HTTP client (primarily for tests).
	HTTPClient *http.Client
}

// Client is a worker.Runtime backed by a Proxmox VE node.
type Client struct {
	cfg      Config
	http     *http.Client
	firewall bool

	allocMu  sync.Mutex
	tofuMu   sync.Mutex
	tofuKeys map[string][]byte
}

var _ worker.Runtime = (*Client)(nil)

// New validates cfg and constructs a Proxmox VE runtime client.
func New(cfg Config) (*Client, error) {
	rawURL := strings.TrimSpace(cfg.APIURL)
	if rawURL == "" {
		return nil, errors.New("proxmox config: APIURL is required")
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("proxmox config: invalid APIURL: %w", err)
	}
	if parsedURL.Scheme != "https" || parsedURL.Host == "" {
		return nil, errors.New("proxmox config: APIURL must use https scheme with a non-empty host")
	}
	if parsedURL.User != nil || parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
		return nil, errors.New("proxmox config: APIURL must not contain userinfo, query, or fragment")
	}
	cfg.APIURL = strings.TrimRight(parsedURL.String(), "/")

	if !reNode.MatchString(cfg.Node) {
		return nil, fmt.Errorf("proxmox config: invalid Node %q", cfg.Node)
	}
	if cfg.TokenID == "" {
		return nil, errors.New("proxmox config: TokenID is required")
	}
	if strings.HasPrefix(strings.ToLower(cfg.TokenID), "root@pam!") {
		return nil, errors.New("refusing root@pam API token: create a least-privilege token with infra/proxmox/setup-proxmox.sh")
	}
	if !reTokenID.MatchString(cfg.TokenID) {
		return nil, fmt.Errorf("proxmox config: invalid TokenID %q", cfg.TokenID)
	}
	if cfg.TokenSecret == "" {
		return nil, errors.New("proxmox config: TokenSecret is required")
	}
	if strings.ContainsAny(cfg.TokenSecret, "\r\n") {
		return nil, errors.New("proxmox config: TokenSecret must not contain CR or LF")
	}
	if !reStorage.MatchString(cfg.Storage) {
		return nil, fmt.Errorf("proxmox config: invalid Storage %q", cfg.Storage)
	}
	if cfg.Bridge == "" {
		cfg.Bridge = defaultBridge
	}
	if !reBridge.MatchString(cfg.Bridge) {
		return nil, fmt.Errorf("proxmox config: invalid Bridge %q", cfg.Bridge)
	}
	if cfg.VLANTag != 0 && (cfg.VLANTag < 1 || cfg.VLANTag > 4094) {
		return nil, fmt.Errorf("proxmox config: VLANTag %d out of range 1..4094", cfg.VLANTag)
	}
	if cfg.TenantCIDR.IsValid() && !cfg.TenantCIDR.Addr().Is4() {
		return nil, fmt.Errorf("proxmox config: TenantCIDR %q must be an IPv4 prefix", cfg.TenantCIDR)
	}
	if cfg.ExcludeIP.IsValid() {
		cfg.ExcludeIP = cfg.ExcludeIP.Unmap()
		if !cfg.ExcludeIP.Is4() || cfg.ExcludeIP.Zone() != "" {
			return nil, fmt.Errorf("proxmox config: ExcludeIP %q must be an IPv4 address", cfg.ExcludeIP)
		}
	}
	if cfg.WorkerSSHKey != nil && cfg.HostKeys == nil {
		return nil, errors.New("proxmox: HostKeys lookup is required when WorkerSSHKey is set")
	}
	if cfg.VMIDMin == 0 {
		cfg.VMIDMin = defaultVMIDMin
	}
	if cfg.VMIDMin < 100 {
		return nil, fmt.Errorf("proxmox config: VMIDMin %d must be >= 100", cfg.VMIDMin)
	}
	if cfg.VMIDMax == 0 {
		cfg.VMIDMax = defaultVMIDMax
	}
	if cfg.VMIDMax <= cfg.VMIDMin || cfg.VMIDMax > 999999999 {
		return nil, fmt.Errorf("proxmox config: VMIDMax %d must be > VMIDMin (%d) and <= 999999999", cfg.VMIDMax, cfg.VMIDMin)
	}
	if cfg.EnvTag != "" && !reEnvTag.MatchString(cfg.EnvTag) {
		return nil, fmt.Errorf("proxmox config: invalid EnvTag %q", cfg.EnvTag)
	}
	if cfg.SSHPort == 0 {
		cfg.SSHPort = defaultSSHPort
	}
	if cfg.SSHPort < 1 || cfg.SSHPort > 65535 {
		return nil, fmt.Errorf("proxmox config: SSHPort %d out of range 1..65535", cfg.SSHPort)
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.PollInterval < 0 {
		return nil, fmt.Errorf("proxmox config: PollInterval %s must be positive", cfg.PollInterval)
	}

	var rootCAs *x509.CertPool
	if cfg.CACertFile != "" {
		pemBytes, err := os.ReadFile(cfg.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("proxmox config: read CACertFile %q: %w", cfg.CACertFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("proxmox config: CACertFile %q contains no valid PEM certificates", cfg.CACertFile)
		}
		rootCAs = pool
	}

	firewall := true
	if cfg.Firewall != nil {
		firewall = *cfg.Firewall
	}

	templates := maps.Clone(defaultTemplates)
	for k, v := range cfg.Templates {
		if v != "" {
			templates[k] = v
		}
	}
	cfg.Templates = templates

	var httpClient *http.Client
	if cfg.HTTPClient != nil {
		cloned := *cfg.HTTPClient
		cloned.CheckRedirect = refuseRedirect
		httpClient = &cloned
	} else {
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			RootCAs:            rootCAs,
			InsecureSkipVerify: cfg.InsecureSkipVerify,
		}
		transport := &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSClientConfig:       tlsCfg,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   16,
		}
		httpClient = &http.Client{
			Transport:     transport,
			CheckRedirect: refuseRedirect,
		}
	}

	return &Client{
		cfg:      cfg,
		http:     httpClient,
		firewall: firewall,
		tofuKeys: make(map[string][]byte),
	}, nil
}

func refuseRedirect(*http.Request, []*http.Request) error {
	return errors.New("proxmox api: unexpected HTTP redirect refused")
}

// Capabilities reports the Proxmox provider's provisioning behaviors.
func (c *Client) Capabilities() worker.Capabilities {
	return worker.Capabilities{
		Name:                    "proxmox",
		CloudInitUserData:       false,
		ContainerNetworkManaged: true,
	}
}

// apiError represents a non-2xx response from the Proxmox VE API.
type apiError struct {
	StatusCode int
	Status     string
	Method     string
	Path       string
	Message    string
	Errors     map[string]string
}

func (e *apiError) combinedText() string {
	var parts []string
	if e.Status != "" {
		parts = append(parts, e.Status)
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	for _, k := range slices.Sorted(maps.Keys(e.Errors)) {
		parts = append(parts, k+": "+e.Errors[k])
	}
	return strings.Join(parts, "; ")
}

func (e *apiError) isNotFound() bool {
	if e.StatusCode == http.StatusNotFound {
		return true
	}
	if e.StatusCode == http.StatusInternalServerError {
		return rePVENotFound.MatchString(e.combinedText())
	}
	return false
}

func (e *apiError) Error() string {
	detail := e.combinedText()
	if detail == "" {
		detail = fmt.Sprintf("HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("proxmox %s %s: %s", e.Method, e.Path, detail)
}

func (e *apiError) Unwrap() error {
	if e.isNotFound() {
		return worker.ErrNotFound
	}
	return nil
}

// pveEnvelope matches the standard Proxmox REST response wrapper.
type pveEnvelope struct {
	Data    json.RawMessage   `json:"data"`
	Message string            `json:"message"`
	Errors  map[string]string `json:"errors"`
}

func (c *Client) redact(s string) string {
	if c.cfg.TokenSecret == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, c.cfg.TokenSecret, "[REDACTED]")
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	var body io.Reader
	var contentType string
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("proxmox %s %s: marshal body: %w", method, path, err)
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}
	return c.doRequest(ctx, method, path, contentType, body, out)
}

func (c *Client) doForm(ctx context.Context, method, path string, form url.Values, out any) error {
	var body io.Reader
	var contentType string
	if len(form) > 0 {
		body = strings.NewReader(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	}
	return c.doRequest(ctx, method, path, contentType, body, out)
}

func (c *Client) doRequest(ctx context.Context, method, path, contentType string, body io.Reader, out any) error {
	endpoint := c.cfg.APIURL + "/api2/json" + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return fmt.Errorf("proxmox %s %s: build request: %s", method, path, c.redact(err.Error()))
	}
	req.Header.Set("Authorization", "PVEAPIToken="+c.cfg.TokenID+"="+c.cfg.TokenSecret)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if c.cfg.TokenSecret != "" && strings.Contains(err.Error(), c.cfg.TokenSecret) {
			return fmt.Errorf("proxmox %s %s: %s", method, path, c.redact(err.Error()))
		}
		return fmt.Errorf("proxmox %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("proxmox %s %s: read response: %w", method, path, err)
	}

	var env pveEnvelope
	jsonErr := json.Unmarshal(raw, &env)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &apiError{
			StatusCode: resp.StatusCode,
			Status:     c.redact(resp.Status),
			Method:     method,
			Path:       path,
		}
		if jsonErr == nil {
			apiErr.Message = c.redact(strings.TrimSpace(env.Message))
			if len(env.Errors) > 0 {
				apiErr.Errors = make(map[string]string, len(env.Errors))
				for k, v := range env.Errors {
					apiErr.Errors[c.redact(k)] = c.redact(v)
				}
			}
		} else if snippet := strings.TrimSpace(string(raw)); snippet != "" {
			if len(snippet) > 512 {
				snippet = snippet[:512]
			}
			apiErr.Message = c.redact(snippet)
		}
		return apiErr
	}

	if out == nil {
		return nil
	}
	if jsonErr != nil {
		return fmt.Errorf("proxmox %s %s: decode envelope: %w", method, path, jsonErr)
	}
	trimmed := bytes.TrimSpace(env.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(trimmed, out); err != nil {
		return fmt.Errorf("proxmox %s %s: decode data: %w", method, path, err)
	}
	return nil
}

type taskStatus struct {
	Status     string `json:"status"`
	ExitStatus string `json:"exitstatus"`
}

// waitTask polls a Proxmox UPID task until status == "stopped" and verifies
// exitstatus == "OK", bounded by callTimeout and ctx.
func (c *Client) waitTask(ctx context.Context, upid string) error {
	upid = strings.TrimSpace(upid)
	if upid == "" {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	statusPath := fmt.Sprintf("/nodes/%s/tasks/%s/status", url.PathEscape(c.cfg.Node), url.PathEscape(upid))
	for {
		var st taskStatus
		if err := c.doJSON(waitCtx, http.MethodGet, statusPath, nil, &st); err != nil {
			return fmt.Errorf("proxmox task %s: %w", upid, err)
		}
		if st.Status == "stopped" {
			if st.ExitStatus == "OK" {
				return nil
			}
			return fmt.Errorf("proxmox task %s failed: %s", upid, c.redact(st.ExitStatus))
		}
		timer := time.NewTimer(c.cfg.PollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return fmt.Errorf("proxmox task %s: %w", upid, waitCtx.Err())
		case <-timer.C:
		}
	}
}
