package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log"
	"maps"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/worker/internal/proxmox"
	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

type stubRuntime struct {
	worker.Runtime
	name string
}

func (s *stubRuntime) Capabilities() worker.Capabilities {
	return worker.Capabilities{Name: s.name}
}

func stubHostKeys(_ context.Context, _, _ string) (string, error) {
	return "", nil
}

func randomToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func writeSecretFile(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeEd25519KeyFile(t *testing.T, dir, name string, mode os.FileMode) (string, ssh.PublicKey, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(block)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path, sshPub, pemBytes
}

func writeTestCACert(t *testing.T, dir string) string {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "homehost-test-pve-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pve-ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func mapGetenv(env map[string]string) func(string) string {
	return func(k string) string {
		return env[k]
	}
}

func baseProxmoxEnv(t *testing.T, dir string) (map[string]string, string) {
	t.Helper()
	secret := randomToken(t)
	secretPath := writeSecretFile(t, dir, "token.secret", secret+"\r\n", 0o600)
	env := map[string]string{
		"WORKER_PROVIDER":           "proxmox",
		"PROXMOX_API_URL":           "https://pve.example.internal:8006",
		"PROXMOX_NODE":              "pve1",
		"PROXMOX_TOKEN_ID":          "homehost@pve!worker",
		"PROXMOX_TOKEN_SECRET_FILE": secretPath,
		"PROXMOX_STORAGE":           "local-zfs",
	}
	return env, secret
}

func TestResolveProviderAndOpenRuntimeIncus(t *testing.T) {
	for _, raw := range []string{"", "   ", "incus", "INCUS", " Incus "} {
		t.Run(fmt.Sprintf("incus_%q", raw), func(t *testing.T) {
			called := false
			rt, workerKey, err := openRuntime(
				mapGetenv(map[string]string{"WORKER_PROVIDER": raw}),
				"prod",
				netip.Addr{},
				nil,
				log.New(&bytes.Buffer{}, "", 0),
				func() (worker.Runtime, error) {
					called = true
					return &stubRuntime{name: "incus"}, nil
				},
			)
			if err != nil {
				t.Fatalf("openRuntime(%q) error: %v", raw, err)
			}
			if !called {
				t.Fatalf("openRuntime(%q) did not call connectIncus", raw)
			}
			if got := rt.Capabilities().Name; got != "incus" {
				t.Fatalf("Capabilities().Name = %q, want %q", got, "incus")
			}
			if workerKey != (worker.GatewayKey{}) {
				t.Fatalf("workerKey = %+v, want zero", workerKey)
			}
		})
	}

	for _, bad := range []string{"kvm", "docker", "pve"} {
		t.Run("unsupported_"+bad, func(t *testing.T) {
			called := false
			_, _, err := openRuntime(
				mapGetenv(map[string]string{"WORKER_PROVIDER": bad}),
				"prod",
				netip.Addr{},
				nil,
				log.New(&bytes.Buffer{}, "", 0),
				func() (worker.Runtime, error) {
					called = true
					return &stubRuntime{name: "incus"}, nil
				},
			)
			if err == nil {
				t.Fatalf("openRuntime(%q) succeeded, want error", bad)
			}
			if called {
				t.Fatalf("openRuntime(%q) called connectIncus on invalid provider", bad)
			}
			want := fmt.Sprintf("WORKER_PROVIDER: unsupported provider %q (want incus or proxmox)", bad)
			if err.Error() != want {
				t.Fatalf("error = %q, want %q", err.Error(), want)
			}
		})
	}
}

func TestProxmoxFullValidEnv(t *testing.T) {
	dir := t.TempDir()
	env, secret := baseProxmoxEnv(t, dir)
	keyPath, wantPub, _ := writeEd25519KeyFile(t, dir, "worker_ed25519", 0o600)
	caPath := writeTestCACert(t, dir)

	env["WORKER_PROVIDER"] = " PROXMOX "
	env["WORKER_TENANT_CIDR"] = "10.10.0.0/24"
	env["PROXMOX_BRIDGE"] = "vmbr2"
	env["PROXMOX_VLAN_TAG"] = "42"
	env["PROXMOX_VMID_MIN"] = "20000"
	env["PROXMOX_VMID_MAX"] = "29999"
	env["PROXMOX_CA_CERT_FILE"] = caPath
	env["PROXMOX_TLS_INSECURE"] = "false"
	env["PROXMOX_FULL_CLONE"] = "true"
	env["PROXMOX_FIREWALL"] = "false"
	env["PROXMOX_TEMPLATE_CONTAINER"] = "tpl-ct"
	env["PROXMOX_TEMPLATE_CONTAINER_GPU"] = "tpl-gpu"
	env["PROXMOX_TEMPLATE_VM"] = "tpl-vm"
	env["PROXMOX_TEMPLATE_DESKTOP_XFCE"] = "tpl-xfce"
	env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
	env["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"

	gatewayIP := netip.MustParseAddr("10.10.0.2")

	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)

	pveCfg, workerKey, err := proxmoxConfigFromEnv(mapGetenv(env), "dev", gatewayIP, stubHostKeys, logger)
	if err != nil {
		t.Fatalf("proxmoxConfigFromEnv: %v", err)
	}
	if pveCfg.APIURL != "https://pve.example.internal:8006" {
		t.Fatalf("APIURL = %q", pveCfg.APIURL)
	}
	if pveCfg.Node != "pve1" {
		t.Fatalf("Node = %q", pveCfg.Node)
	}
	if pveCfg.TokenID != "homehost@pve!worker" {
		t.Fatalf("TokenID = %q", pveCfg.TokenID)
	}
	if pveCfg.TokenSecret != secret {
		t.Fatalf("TokenSecret mismatch (trailing CRLF should be trimmed)")
	}
	if pveCfg.Storage != "local-zfs" || pveCfg.Bridge != "vmbr2" {
		t.Fatalf("Storage=%q Bridge=%q", pveCfg.Storage, pveCfg.Bridge)
	}
	if pveCfg.VLANTag != 42 {
		t.Fatalf("VLANTag = %d, want 42", pveCfg.VLANTag)
	}
	if pveCfg.VMIDMin != 20000 || pveCfg.VMIDMax != 29999 {
		t.Fatalf("VMID range = %d..%d, want 20000..29999", pveCfg.VMIDMin, pveCfg.VMIDMax)
	}
	if pveCfg.CACertFile != caPath {
		t.Fatalf("CACertFile = %q, want %q", pveCfg.CACertFile, caPath)
	}
	if pveCfg.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify = true, want false")
	}
	if !pveCfg.FullClone {
		t.Fatal("FullClone = false, want true")
	}
	if pveCfg.Firewall == nil || *pveCfg.Firewall {
		t.Fatalf("Firewall = %v, want *false", pveCfg.Firewall)
	}
	if pveCfg.EnvTag != "dev" {
		t.Fatalf("EnvTag = %q, want %q", pveCfg.EnvTag, "dev")
	}
	if pveCfg.HostKeys == nil {
		t.Fatal("HostKeys is nil, want lookup func")
	}
	if wantCIDR := netip.MustParsePrefix("10.10.0.0/24"); pveCfg.TenantCIDR != wantCIDR {
		t.Fatalf("TenantCIDR = %v, want %v", pveCfg.TenantCIDR, wantCIDR)
	}
	if wantExclude := netip.MustParseAddr("10.10.0.1"); pveCfg.ExcludeIP != wantExclude {
		t.Fatalf("ExcludeIP = %v, want %v (PROXMOX_WORKER_SSH_SOURCE_IP should win)", pveCfg.ExcludeIP, wantExclude)
	}
	wantTemplates := map[string]string{
		"homehost/ubuntu-24.04/container":     "tpl-ct",
		"homehost/ubuntu-24.04/container-gpu": "tpl-gpu",
		"homehost/ubuntu-24.04/vm":            "tpl-vm",
		"homehost/ubuntu-24.04/desktop-xfce":  "tpl-xfce",
	}
	if !maps.Equal(pveCfg.Templates, wantTemplates) {
		t.Fatalf("Templates = %v, want %v", pveCfg.Templates, wantTemplates)
	}
	if pveCfg.WorkerSSHKey == nil {
		t.Fatal("WorkerSSHKey is nil")
	}
	if !bytes.Equal(pveCfg.WorkerSSHKey.PublicKey().Marshal(), wantPub.Marshal()) {
		t.Fatal("WorkerSSHKey public key does not match generated ed25519 key")
	}
	wantLine := fmt.Sprintf("from=%q %s homehost-worker\n", "10.10.0.1", strings.TrimSpace(string(ssh.MarshalAuthorizedKey(wantPub))))
	if workerKey.Line != wantLine {
		t.Fatalf("workerKey.Line = %q, want %q", workerKey.Line, wantLine)
	}
	if wantFP := ssh.FingerprintSHA256(wantPub); workerKey.Fingerprint != wantFP {
		t.Fatalf("workerKey.Fingerprint = %q, want %q", workerKey.Fingerprint, wantFP)
	}

	incusCalled := false
	rt, rtWorkerKey, err := openRuntime(
		mapGetenv(env),
		"dev",
		gatewayIP,
		stubHostKeys,
		logger,
		func() (worker.Runtime, error) {
			incusCalled = true
			return &stubRuntime{name: "incus"}, nil
		},
	)
	if err != nil {
		t.Fatalf("openRuntime(proxmox): %v", err)
	}
	if incusCalled {
		t.Fatal("openRuntime(proxmox) unexpectedly called connectIncus")
	}
	if got := rt.Capabilities().Name; got != "proxmox" {
		t.Fatalf("Capabilities().Name = %q, want %q", got, "proxmox")
	}
	if rtWorkerKey != workerKey {
		t.Fatalf("openRuntime workerKey = %+v, want %+v", rtWorkerKey, workerKey)
	}
	if logs.Len() != 0 {
		t.Fatalf("unexpected logs for secure config: %q", logs.String())
	}
}

func TestProxmoxDefaultsAndReadOnlySecretFiles(t *testing.T) {
	t.Run("defaults with inline token secret", func(t *testing.T) {
		secret := randomToken(t)
		env := map[string]string{
			"WORKER_PROVIDER":      "proxmox",
			"PROXMOX_API_URL":      "https://pve.example.internal:8006",
			"PROXMOX_NODE":         "pve1",
			"PROXMOX_TOKEN_ID":     "homehost@pve!worker",
			"PROXMOX_TOKEN_SECRET": secret,
			"PROXMOX_STORAGE":      "local-zfs",
		}
		pveCfg, workerKey, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if pveCfg.Bridge != "" {
			t.Fatalf("Bridge = %q, want empty (defaulted in proxmox.New)", pveCfg.Bridge)
		}
		if pveCfg.VLANTag != 0 {
			t.Fatalf("VLANTag = %d, want 0", pveCfg.VLANTag)
		}
		if pveCfg.VMIDMin != 10000 || pveCfg.VMIDMax != 19999 {
			t.Fatalf("VMID range = %d..%d, want 10000..19999", pveCfg.VMIDMin, pveCfg.VMIDMax)
		}
		if pveCfg.InsecureSkipVerify || pveCfg.FullClone {
			t.Fatalf("InsecureSkipVerify=%v FullClone=%v, want false/false", pveCfg.InsecureSkipVerify, pveCfg.FullClone)
		}
		if pveCfg.Firewall == nil || !*pveCfg.Firewall {
			t.Fatalf("Firewall = %v, want *true", pveCfg.Firewall)
		}
		if pveCfg.Templates != nil {
			t.Fatalf("Templates = %v, want nil", pveCfg.Templates)
		}
		if pveCfg.TenantCIDR.IsValid() {
			t.Fatalf("TenantCIDR = %v, want zero", pveCfg.TenantCIDR)
		}
		if pveCfg.ExcludeIP.IsValid() {
			t.Fatalf("ExcludeIP = %v, want zero", pveCfg.ExcludeIP)
		}
		if pveCfg.WorkerSSHKey != nil || workerKey != (worker.GatewayKey{}) {
			t.Fatalf("WorkerSSHKey=%v workerKey=%+v, want nil/zero", pveCfg.WorkerSSHKey, workerKey)
		}

		rt, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil)
		if err != nil {
			t.Fatalf("openRuntime: %v", err)
		}
		if got := rt.Capabilities().Name; got != "proxmox" {
			t.Fatalf("Capabilities().Name = %q, want %q", got, "proxmox")
		}
	})

	t.Run("mode 0400 secret and key files accepted", func(t *testing.T) {
		dir := t.TempDir()
		secret := randomToken(t)
		secretPath := writeSecretFile(t, dir, "token-ro.secret", secret+"\n", 0o400)
		keyPath, _, _ := writeEd25519KeyFile(t, dir, "worker-ro_ed25519", 0o400)
		env := map[string]string{
			"WORKER_PROVIDER":              "proxmox",
			"PROXMOX_API_URL":              "https://pve.example.internal:8006",
			"PROXMOX_NODE":                 "pve1",
			"PROXMOX_TOKEN_ID":             "homehost@pve!worker",
			"PROXMOX_TOKEN_SECRET_FILE":    secretPath,
			"PROXMOX_STORAGE":              "local-zfs",
			"PROXMOX_WORKER_SSH_KEY_FILE":  keyPath,
			"PROXMOX_WORKER_SSH_SOURCE_IP": "10.10.0.1",
		}
		if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil); err != nil {
			t.Fatalf("openRuntime with 0400 files failed: %v", err)
		}
	})
}

func TestTenantCIDRAndExcludeIP(t *testing.T) {
	dir := t.TempDir()
	baseEnv, _ := baseProxmoxEnv(t, dir)
	keyPath, _, _ := writeEd25519KeyFile(t, dir, "worker_ed25519", 0o600)

	t.Run("WORKER_TENANT_CIDR valid IPv4 on incus and proxmox", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["WORKER_TENANT_CIDR"] = "10.10.0.0/24"
		want := netip.MustParsePrefix("10.10.0.0/24")

		gotIncus, err := tenantCIDRFromEnv(mapGetenv(env), providerIncus)
		if err != nil {
			t.Fatalf("tenantCIDRFromEnv(incus): %v", err)
		}
		if gotIncus != want {
			t.Fatalf("incus TenantCIDR = %v, want %v", gotIncus, want)
		}

		pveCfg, _, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if pveCfg.TenantCIDR != want {
			t.Fatalf("proxmox TenantCIDR = %v, want %v", pveCfg.TenantCIDR, want)
		}
		if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil); err != nil {
			t.Fatalf("openRuntime: %v", err)
		}
	})

	t.Run("WORKER_TENANT_CIDR host bits normalized via Masked", func(t *testing.T) {
		got, err := tenantCIDRFromEnv(mapGetenv(map[string]string{"WORKER_TENANT_CIDR": "10.10.0.1/24"}), providerIncus)
		if err != nil {
			t.Fatalf("tenantCIDRFromEnv: %v", err)
		}
		if want := netip.MustParsePrefix("10.10.0.0/24"); got != want {
			t.Fatalf("TenantCIDR = %v, want %v", got, want)
		}
	})

	t.Run("PROXMOX_TENANT_CIDR fallback on proxmox only", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_TENANT_CIDR"] = "10.10.0.0/24"
		want := netip.MustParsePrefix("10.10.0.0/24")

		gotIncus, err := tenantCIDRFromEnv(mapGetenv(env), providerIncus)
		if err != nil {
			t.Fatalf("tenantCIDRFromEnv(incus): %v", err)
		}
		if gotIncus.IsValid() {
			t.Fatalf("incus TenantCIDR = %v, want zero when only PROXMOX_TENANT_CIDR is set", gotIncus)
		}

		pveCfg, _, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if pveCfg.TenantCIDR != want {
			t.Fatalf("proxmox TenantCIDR = %v, want %v", pveCfg.TenantCIDR, want)
		}
		if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil); err != nil {
			t.Fatalf("openRuntime: %v", err)
		}
	})

	t.Run("WORKER_TENANT_CIDR takes precedence over PROXMOX_TENANT_CIDR", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["WORKER_TENANT_CIDR"] = "10.20.0.0/24"
		env["PROXMOX_TENANT_CIDR"] = "10.10.0.0/24"
		pveCfg, _, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if want := netip.MustParsePrefix("10.20.0.0/24"); pveCfg.TenantCIDR != want {
			t.Fatalf("TenantCIDR = %v, want %v", pveCfg.TenantCIDR, want)
		}
	})

	for _, tc := range []struct {
		name      string
		envKey    string
		value     string
		wantInErr string
	}{
		{name: "ipv6 WORKER_TENANT_CIDR ula", envKey: "WORKER_TENANT_CIDR", value: "fd00::/64", wantInErr: "IPv4 CIDR"},
		{name: "ipv6 WORKER_TENANT_CIDR global", envKey: "WORKER_TENANT_CIDR", value: "2001:db8:abcd:1::/64", wantInErr: "IPv4 CIDR"},
		{name: "ipv4-mapped ipv6 WORKER_TENANT_CIDR", envKey: "WORKER_TENANT_CIDR", value: "::ffff:10.10.0.0/120", wantInErr: "IPv4 CIDR"},
		{name: "ipv6 PROXMOX_TENANT_CIDR", envKey: "PROXMOX_TENANT_CIDR", value: "fd00::/64", wantInErr: "IPv4 CIDR"},
		{name: "malformed WORKER_TENANT_CIDR bare ip", envKey: "WORKER_TENANT_CIDR", value: "10.10.0.1", wantInErr: "not a CIDR prefix"},
		{name: "malformed WORKER_TENANT_CIDR garbage", envKey: "WORKER_TENANT_CIDR", value: "not-a-cidr", wantInErr: "not a CIDR prefix"},
		{name: "malformed WORKER_TENANT_CIDR bad mask", envKey: "WORKER_TENANT_CIDR", value: "10.10.0.0/33", wantInErr: "not a CIDR prefix"},
		{name: "malformed PROXMOX_TENANT_CIDR", envKey: "PROXMOX_TENANT_CIDR", value: "bad/cidr", wantInErr: "not a CIDR prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := maps.Clone(baseEnv)
			env[tc.envKey] = tc.value
			_, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil)
			if err == nil {
				t.Fatalf("%s=%q: expected error, got nil", tc.envKey, tc.value)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantInErr)
			}
			if tc.envKey == "WORKER_TENANT_CIDR" {
				if _, err := tenantCIDRFromEnv(mapGetenv(env), providerIncus); err == nil {
					t.Fatalf("tenantCIDRFromEnv(incus) accepted %q", tc.value)
				}
			}
		})
	}

	t.Run("ExcludeIP populated from PROXMOX_WORKER_SSH_SOURCE_IP", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
		env["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"
		pveCfg, _, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if want := netip.MustParseAddr("10.10.0.1"); pveCfg.ExcludeIP != want {
			t.Fatalf("ExcludeIP = %v, want %v", pveCfg.ExcludeIP, want)
		}
	})

	t.Run("ExcludeIP populated from IPv4-mapped PROXMOX_WORKER_SSH_SOURCE_IP", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
		env["PROXMOX_WORKER_SSH_SOURCE_IP"] = "::ffff:10.10.0.1"
		pveCfg, _, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if want := netip.MustParseAddr("10.10.0.1"); pveCfg.ExcludeIP != want {
			t.Fatalf("ExcludeIP = %v, want %v", pveCfg.ExcludeIP, want)
		}
	})

	t.Run("ExcludeIP falls back to IPv4 gatewaySourceIP when worker SSH source IP unset", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		gwIP := netip.MustParseAddr("10.10.0.1")
		pveCfg, _, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", gwIP, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if pveCfg.ExcludeIP != gwIP {
			t.Fatalf("ExcludeIP = %v, want %v", pveCfg.ExcludeIP, gwIP)
		}
	})

	t.Run("ExcludeIP ignores IPv6 gatewaySourceIP when worker SSH source IP unset", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		gwIPv6 := netip.MustParseAddr("2001:db8::1")
		pveCfg, _, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", gwIPv6, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if pveCfg.ExcludeIP.IsValid() {
			t.Fatalf("ExcludeIP = %v, want zero for IPv6 gatewaySourceIP", pveCfg.ExcludeIP)
		}
	})

	t.Run("ExcludeIP falls back to IPv4 gatewaySourceIP when worker SSH source IP is IPv6", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
		env["PROXMOX_WORKER_SSH_SOURCE_IP"] = "2001:db8::1"
		gwIP := netip.MustParseAddr("10.10.0.1")
		pveCfg, _, err := proxmoxConfigFromEnv(mapGetenv(env), "prod", gwIP, stubHostKeys, log.New(&bytes.Buffer{}, "", 0))
		if err != nil {
			t.Fatalf("proxmoxConfigFromEnv: %v", err)
		}
		if pveCfg.ExcludeIP != gwIP {
			t.Fatalf("ExcludeIP = %v, want %v", pveCfg.ExcludeIP, gwIP)
		}
	})

	t.Run("openRuntime fails closed when WorkerSSHKey is set without HostKeys", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
		env["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"
		if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, nil, log.New(&bytes.Buffer{}, "", 0), nil); err == nil {
			t.Fatal("expected error when PROXMOX_WORKER_SSH_KEY_FILE is set with nil HostKeys")
		}
	})
}

func TestProxmoxPrivateFilePermissionsAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	baseEnv, secret := baseProxmoxEnv(t, dir)
	validKeyPath, _, rawKeyPEM := writeEd25519KeyFile(t, dir, "valid_ed25519", 0o600)
	keyBodySnippet := strings.Split(strings.TrimSpace(string(rawKeyPEM)), "\n")[1]

	token0644 := writeSecretFile(t, dir, "token-0644.secret", secret+"\n", 0o644)
	token0640 := writeSecretFile(t, dir, "token-0640.secret", secret+"\n", 0o640)
	token0604 := writeSecretFile(t, dir, "token-0604.secret", secret+"\n", 0o604)
	tokenEmpty := writeSecretFile(t, dir, "token-empty.secret", "  \r\n", 0o600)
	tokenSymlink := filepath.Join(dir, "token-link.secret")
	if err := os.Symlink(baseEnv["PROXMOX_TOKEN_SECRET_FILE"], tokenSymlink); err != nil {
		t.Fatal(err)
	}
	tokenDir := filepath.Join(dir, "token-dir")
	if err := os.Mkdir(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}

	key0644, _, _ := writeEd25519KeyFile(t, dir, "key-0644_ed25519", 0o644)
	key0640, _, _ := writeEd25519KeyFile(t, dir, "key-0640_ed25519", 0o640)
	badKeyPayload := randomToken(t)
	keyBadPEM := writeSecretFile(t, dir, "key-bad_ed25519", badKeyPayload+"\n", 0o600)
	keySymlink := filepath.Join(dir, "key-link_ed25519")
	if err := os.Symlink(validKeyPath, keySymlink); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		mutate    func(map[string]string)
		wantInErr string
	}{
		{
			name: "token file 0644",
			mutate: func(e map[string]string) {
				e["PROXMOX_TOKEN_SECRET_FILE"] = token0644
			},
			wantInErr: "insecure permissions",
		},
		{
			name: "token file 0640",
			mutate: func(e map[string]string) {
				e["PROXMOX_TOKEN_SECRET_FILE"] = token0640
			},
			wantInErr: "insecure permissions",
		},
		{
			name: "token file 0604",
			mutate: func(e map[string]string) {
				e["PROXMOX_TOKEN_SECRET_FILE"] = token0604
			},
			wantInErr: "insecure permissions",
		},
		{
			name: "token file symlink",
			mutate: func(e map[string]string) {
				e["PROXMOX_TOKEN_SECRET_FILE"] = tokenSymlink
			},
			wantInErr: "not a symlink",
		},
		{
			name: "token file directory",
			mutate: func(e map[string]string) {
				e["PROXMOX_TOKEN_SECRET_FILE"] = tokenDir
			},
			wantInErr: "regular file",
		},
		{
			name: "token file empty",
			mutate: func(e map[string]string) {
				e["PROXMOX_TOKEN_SECRET_FILE"] = tokenEmpty
			},
			wantInErr: "is empty",
		},
		{
			name: "worker ssh key file 0644",
			mutate: func(e map[string]string) {
				e["PROXMOX_WORKER_SSH_KEY_FILE"] = key0644
				e["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"
			},
			wantInErr: "insecure permissions",
		},
		{
			name: "worker ssh key file 0640",
			mutate: func(e map[string]string) {
				e["PROXMOX_WORKER_SSH_KEY_FILE"] = key0640
				e["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"
			},
			wantInErr: "insecure permissions",
		},
		{
			name: "worker ssh key file symlink",
			mutate: func(e map[string]string) {
				e["PROXMOX_WORKER_SSH_KEY_FILE"] = keySymlink
				e["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"
			},
			wantInErr: "not a symlink",
		},
		{
			name: "worker ssh key file invalid PEM",
			mutate: func(e map[string]string) {
				e["PROXMOX_WORKER_SSH_KEY_FILE"] = keyBadPEM
				e["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"
			},
			wantInErr: "PROXMOX_WORKER_SSH_KEY_FILE",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := maps.Clone(baseEnv)
			tc.mutate(env)
			_, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantInErr)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatal("error leaked token secret")
			}
			if strings.Contains(err.Error(), keyBodySnippet) || strings.Contains(err.Error(), badKeyPayload) {
				t.Fatal("error leaked private key material")
			}
		})
	}
}

func TestProxmoxTokenSecretConflictAndRequiredFields(t *testing.T) {
	dir := t.TempDir()
	baseEnv, secret := baseProxmoxEnv(t, dir)

	t.Run("both token secret and secret file set", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		inlineSecret := randomToken(t)
		env["PROXMOX_TOKEN_SECRET"] = inlineSecret
		_, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil)
		if err == nil {
			t.Fatal("expected error when both PROXMOX_TOKEN_SECRET and PROXMOX_TOKEN_SECRET_FILE are set")
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), inlineSecret) {
			t.Fatal("error leaked token secret")
		}
	})

	t.Run("neither token secret nor secret file set", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		delete(env, "PROXMOX_TOKEN_SECRET_FILE")
		if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil); err == nil {
			t.Fatal("expected error when token secret is missing")
		}
	})

	t.Run("inline token secret whitespace only", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		delete(env, "PROXMOX_TOKEN_SECRET_FILE")
		env["PROXMOX_TOKEN_SECRET"] = "   "
		if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil); err == nil {
			t.Fatal("expected error when inline token secret is whitespace")
		}
	})

	for _, reqKey := range []string{"PROXMOX_API_URL", "PROXMOX_NODE", "PROXMOX_TOKEN_ID", "PROXMOX_STORAGE"} {
		t.Run("missing_"+reqKey, func(t *testing.T) {
			env := maps.Clone(baseEnv)
			delete(env, reqKey)
			_, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil)
			if err == nil {
				t.Fatalf("expected error when %s is missing", reqKey)
			}
			if !strings.Contains(err.Error(), reqKey) {
				t.Fatalf("error = %q, want %q", err.Error(), reqKey)
			}
		})
	}
}

func TestProxmoxWorkerSSHKeyPairing(t *testing.T) {
	dir := t.TempDir()
	baseEnv, _ := baseProxmoxEnv(t, dir)
	keyPath, wantPub, _ := writeEd25519KeyFile(t, dir, "worker_ed25519", 0o600)

	t.Run("key file without source IP", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
		if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil); err == nil {
			t.Fatal("expected error when PROXMOX_WORKER_SSH_KEY_FILE is set without PROXMOX_WORKER_SSH_SOURCE_IP")
		}
	})

	t.Run("source IP without key file", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"
		if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil); err == nil {
			t.Fatal("expected error when PROXMOX_WORKER_SSH_SOURCE_IP is set without PROXMOX_WORKER_SSH_KEY_FILE")
		}
	})

	for _, badIP := range []string{"not-an-ip", "fe80::1%eth0"} {
		t.Run("invalid_source_ip_"+badIP, func(t *testing.T) {
			env := maps.Clone(baseEnv)
			env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
			env["PROXMOX_WORKER_SSH_SOURCE_IP"] = badIP
			if _, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil); err == nil {
				t.Fatalf("expected error for invalid PROXMOX_WORKER_SSH_SOURCE_IP=%q", badIP)
			}
		})
	}

	t.Run("ipv4 mapped ipv6 source IP is unmapped", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
		env["PROXMOX_WORKER_SSH_SOURCE_IP"] = "::ffff:10.10.0.1"
		_, workerKey, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil)
		if err != nil {
			t.Fatalf("openRuntime: %v", err)
		}
		wantLine := fmt.Sprintf("from=%q %s homehost-worker\n", "10.10.0.1", strings.TrimSpace(string(ssh.MarshalAuthorizedKey(wantPub))))
		if workerKey.Line != wantLine {
			t.Fatalf("workerKey.Line = %q, want %q", workerKey.Line, wantLine)
		}
	})
}

func TestProxmoxRejectsUnsafeAndMalformedEnv(t *testing.T) {
	dir := t.TempDir()
	baseEnv, secret := baseProxmoxEnv(t, dir)
	newlineSecret := randomToken(t) + "\n" + randomToken(t)

	cases := []struct {
		name   string
		mutate func(map[string]string)
	}{
		{
			name: "root@pam token rejected",
			mutate: func(e map[string]string) {
				e["PROXMOX_TOKEN_ID"] = "root@pam!worker"
			},
		},
		{
			name: "ROOT@PAM token rejected case-insensitively",
			mutate: func(e map[string]string) {
				e["PROXMOX_TOKEN_ID"] = "ROOT@PAM!worker"
			},
		},
		{
			name: "http URL rejected",
			mutate: func(e map[string]string) {
				e["PROXMOX_API_URL"] = "http://pve.example.internal:8006"
			},
		},
		{
			name: "malformed PROXMOX_TLS_INSECURE",
			mutate: func(e map[string]string) {
				e["PROXMOX_TLS_INSECURE"] = "yes"
			},
		},
		{
			name: "malformed PROXMOX_FULL_CLONE",
			mutate: func(e map[string]string) {
				e["PROXMOX_FULL_CLONE"] = "nope"
			},
		},
		{
			name: "malformed PROXMOX_FIREWALL",
			mutate: func(e map[string]string) {
				e["PROXMOX_FIREWALL"] = "maybe"
			},
		},
		{
			name: "malformed PROXMOX_VLAN_TAG",
			mutate: func(e map[string]string) {
				e["PROXMOX_VLAN_TAG"] = "abc"
			},
		},
		{
			name: "out-of-range PROXMOX_VLAN_TAG high",
			mutate: func(e map[string]string) {
				e["PROXMOX_VLAN_TAG"] = "4095"
			},
		},
		{
			name: "out-of-range PROXMOX_VLAN_TAG negative",
			mutate: func(e map[string]string) {
				e["PROXMOX_VLAN_TAG"] = "-1"
			},
		},
		{
			name: "malformed PROXMOX_VMID_MIN",
			mutate: func(e map[string]string) {
				e["PROXMOX_VMID_MIN"] = "abc"
			},
		},
		{
			name: "zero PROXMOX_VMID_MIN",
			mutate: func(e map[string]string) {
				e["PROXMOX_VMID_MIN"] = "0"
			},
		},
		{
			name: "too-low PROXMOX_VMID_MIN",
			mutate: func(e map[string]string) {
				e["PROXMOX_VMID_MIN"] = "50"
			},
		},
		{
			name: "malformed PROXMOX_VMID_MAX",
			mutate: func(e map[string]string) {
				e["PROXMOX_VMID_MAX"] = "xyz"
			},
		},
		{
			name: "inverted PROXMOX_VMID_MAX",
			mutate: func(e map[string]string) {
				e["PROXMOX_VMID_MIN"] = "15000"
				e["PROXMOX_VMID_MAX"] = "15000"
			},
		},
		{
			name: "zero PROXMOX_VMID_MAX",
			mutate: func(e map[string]string) {
				e["PROXMOX_VMID_MAX"] = "0"
			},
		},
		{
			name: "inline token with embedded newline rejected without leak",
			mutate: func(e map[string]string) {
				delete(e, "PROXMOX_TOKEN_SECRET_FILE")
				e["PROXMOX_TOKEN_SECRET"] = newlineSecret
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := maps.Clone(baseEnv)
			tc.mutate(env)
			var logs bytes.Buffer
			_, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&logs, "", 0), nil)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			for _, sensitive := range []string{secret, newlineSecret} {
				if strings.Contains(err.Error(), sensitive) {
					t.Fatalf("%s: error leaked token secret", tc.name)
				}
				if strings.Contains(logs.String(), sensitive) {
					t.Fatalf("%s: logs leaked token secret", tc.name)
				}
			}
		})
	}
}

func TestProxmoxTLSInsecureWarningAndNoSecretLeak(t *testing.T) {
	dir := t.TempDir()
	env, secret := baseProxmoxEnv(t, dir)
	keyPath, _, rawKeyPEM := writeEd25519KeyFile(t, dir, "worker_ed25519", 0o600)
	keyBodySnippet := strings.Split(strings.TrimSpace(string(rawKeyPEM)), "\n")[1]

	env["PROXMOX_TLS_INSECURE"] = "true"
	env["PROXMOX_WORKER_SSH_KEY_FILE"] = keyPath
	env["PROXMOX_WORKER_SSH_SOURCE_IP"] = "10.10.0.1"

	var logs bytes.Buffer
	rt, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&logs, "", 0), nil)
	if err != nil {
		t.Fatalf("openRuntime: %v", err)
	}
	if rt == nil {
		t.Fatal("expected non-nil runtime")
	}

	const wantWarning = "WARNING: PROXMOX_TLS_INSECURE=true disables TLS certificate verification; never use in production"
	logText := logs.String()
	if !strings.Contains(logText, wantWarning) {
		t.Fatalf("logs = %q, want warning %q", logText, wantWarning)
	}
	if strings.Contains(logText, secret) {
		t.Fatal("logs leaked token secret")
	}
	if strings.Contains(logText, keyBodySnippet) {
		t.Fatal("logs leaked private key material")
	}

	failEnv := maps.Clone(env)
	failEnv["PROXMOX_TOKEN_ID"] = "root@pam!worker"
	var failLogs bytes.Buffer
	_, _, failErr := openRuntime(mapGetenv(failEnv), "prod", netip.Addr{}, stubHostKeys, log.New(&failLogs, "", 0), nil)
	if failErr == nil {
		t.Fatal("expected error for root@pam token")
	}
	for _, out := range []string{failErr.Error(), failLogs.String()} {
		if strings.Contains(out, secret) {
			t.Fatal("failure output leaked token secret")
		}
		if strings.Contains(out, keyBodySnippet) {
			t.Fatal("failure output leaked private key material")
		}
	}
}

func writeExtraNodesFile(t *testing.T, dir, content string, mode os.FileMode) string {
	t.Helper()
	f, err := os.CreateTemp(dir, "extra-nodes-*.json")
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProxmoxExtraNodesFileValid(t *testing.T) {
	dir := t.TempDir()
	baseEnv, primarySecret := baseProxmoxEnv(t, dir)
	extraSecret := randomToken(t)
	extraSecretPath := writeSecretFile(t, dir, "gaming-token.secret", extraSecret+"\n", 0o600)
	extraNodesJSON := fmt.Sprintf(`[
		{
			"apiUrl": "https://gaming.example.internal:8006",
			"node": "gaming-pve",
			"tokenSecretFile": %q,
			"storage": "local-lvm",
			"gpu": true,
			"maxMemoryMb": 12288,
			"weight": 2,
			"templates": {"homehost/ubuntu-24.04/container": "gaming-ct"}
		}
	]`, extraSecretPath)
	extraFile := writeExtraNodesFile(t, dir, extraNodesJSON, 0o600)

	env := maps.Clone(baseEnv)
	env["PROXMOX_EXTRA_NODES_FILE"] = extraFile
	env["PROXMOX_GPU"] = "true"
	env["PROXMOX_MAX_MEMORY_MB"] = "16384"
	env["PROXMOX_WEIGHT"] = "2"

	var logs bytes.Buffer
	rt, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&logs, "", 0), nil)
	if err != nil {
		t.Fatalf("openRuntime with extra nodes: %v", err)
	}
	if _, ok := rt.(*proxmox.Pool); !ok {
		t.Fatalf("runtime type = %T, want *proxmox.Pool", rt)
	}
	if rt.Capabilities().Name != "proxmox" {
		t.Fatalf("Capabilities().Name = %q, want proxmox", rt.Capabilities().Name)
	}
	logText := logs.String()
	for _, want := range []string{
		"proxmox pool node: name=pve1 gpu=true maxMemoryMb=16384 weight=2",
		"proxmox pool node: name=gaming-pve gpu=true maxMemoryMb=12288 weight=2",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("logs = %q, want %q", logText, want)
		}
	}
	for _, sensitive := range []string{primarySecret, extraSecret} {
		if strings.Contains(logText, sensitive) {
			t.Fatal("logs leaked a token secret")
		}
	}

	t.Run("single node stays a plain client when file unset", func(t *testing.T) {
		env := maps.Clone(baseEnv)
		env["PROXMOX_GPU"] = "not-a-bool" // ignored in single-node mode
		rt, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&bytes.Buffer{}, "", 0), nil)
		if err != nil {
			t.Fatalf("openRuntime single-node: %v", err)
		}
		if _, ok := rt.(*proxmox.Client); !ok {
			t.Fatalf("single-node runtime type = %T, want *proxmox.Client", rt)
		}
	})
}

func TestProxmoxExtraNodesFileRejected(t *testing.T) {
	dir := t.TempDir()
	baseEnv, primarySecret := baseProxmoxEnv(t, dir)
	extraSecret := randomToken(t)
	validExtraSecret := writeSecretFile(t, dir, "gaming-valid.secret", extraSecret+"\n", 0o600)
	extra0644 := writeSecretFile(t, dir, "gaming-0644.secret", extraSecret+"\n", 0o644)
	extraEmpty := writeSecretFile(t, dir, "gaming-empty.secret", " \n", 0o600)

	validNodeJSON := func(overrides string) string {
		body := fmt.Sprintf(`"apiUrl":"https://gaming.example.internal:8006","node":"gaming-pve","tokenSecretFile":%q,"storage":"local-lvm"`, validExtraSecret)
		if overrides != "" {
			body += "," + overrides
		}
		return "[{" + body + "}]"
	}

	validFile := writeExtraNodesFile(t, dir, validNodeJSON(""), 0o600)
	symlinkFile := filepath.Join(dir, "extra-nodes-link.json")
	if err := os.Symlink(validFile, symlinkFile); err != nil {
		t.Fatal(err)
	}
	file0644 := writeSecretFile(t, dir, "extra-0644.json", validNodeJSON(""), 0o644)
	invalidJSON := writeSecretFile(t, dir, "extra-bad.json", "{not json", 0o600)
	emptyArray := writeSecretFile(t, dir, "extra-empty-array.json", "[]", 0o600)

	// A second extra file for cases where the extra node spec itself is valid
	// but its token secret file is unsafe.
	badSecretFile := writeExtraNodesFile(t, dir, fmt.Sprintf(
		`[{"apiUrl":"https://gaming.example.internal:8006","node":"gaming-pve","tokenSecretFile":%q,"storage":"local-lvm"}]`,
		extra0644,
	), 0o600)
	emptySecretFile := writeExtraNodesFile(t, dir, fmt.Sprintf(
		`[{"apiUrl":"https://gaming.example.internal:8006","node":"gaming-pve","tokenSecretFile":%q,"storage":"local-lvm"}]`,
		extraEmpty,
	), 0o600)
	dupNodeFile := writeExtraNodesFile(t, dir, fmt.Sprintf(
		`[{"apiUrl":"https://gaming.example.internal:8006","node":"pve1","tokenSecretFile":%q,"storage":"local-lvm"}]`,
		validExtraSecret,
	), 0o600)
	dupExtraFile := writeExtraNodesFile(t, dir, fmt.Sprintf(
		`[
			{"apiUrl":"https://a.example.internal:8006","node":"gaming-pve","tokenSecretFile":%q,"storage":"local-lvm"},
			{"apiUrl":"https://b.example.internal:8006","node":"gaming-pve","tokenSecretFile":%q,"storage":"local-lvm"}
		]`, validExtraSecret, validExtraSecret,
	), 0o600)
	rootTokenFile := writeExtraNodesFile(t, dir, validNodeJSON(`"tokenId":"root@pam!worker"`), 0o600)
	missingAPIURLFile := writeExtraNodesFile(t, dir, fmt.Sprintf(
		`[{"node":"gaming-pve","tokenSecretFile":%q,"storage":"local-lvm"}]`, validExtraSecret,
	), 0o600)
	missingStorageFile := writeExtraNodesFile(t, dir, fmt.Sprintf(
		`[{"apiUrl":"https://gaming.example.internal:8006","node":"gaming-pve","tokenSecretFile":%q}]`, validExtraSecret,
	), 0o600)
	missingTokenFile := writeExtraNodesFile(t, dir,
		`[{"apiUrl":"https://gaming.example.internal:8006","node":"gaming-pve","storage":"local-lvm"}]`, 0o600)
	bothTokenFormsFile := writeExtraNodesFile(t, dir, fmt.Sprintf(
		`[{"apiUrl":"https://gaming.example.internal:8006","node":"gaming-pve","tokenSecretFile":%q,"tokenSecret":%q,"storage":"local-lvm"}]`,
		validExtraSecret, extraSecret,
	), 0o600)

	cases := []struct {
		name      string
		extraFile string
		env       map[string]string
		wantInErr string
	}{
		{name: "insecure file permissions 0644", extraFile: file0644, wantInErr: "insecure permissions"},
		{name: "extra nodes file symlink", extraFile: symlinkFile, wantInErr: "not a symlink"},
		{name: "invalid JSON", extraFile: invalidJSON, wantInErr: "PROXMOX_EXTRA_NODES_FILE"},
		{name: "empty array", extraFile: emptyArray, wantInErr: "contains no nodes"},
		{name: "duplicate primary node name", extraFile: dupNodeFile, wantInErr: "duplicate node name"},
		{name: "duplicate extra node names", extraFile: dupExtraFile, wantInErr: "duplicate node name"},
		{name: "root@pam token rejected", extraFile: rootTokenFile, wantInErr: "root@pam"},
		{name: "missing apiUrl", extraFile: missingAPIURLFile, wantInErr: "apiUrl"},
		{name: "missing storage", extraFile: missingStorageFile, wantInErr: "storage"},
		{name: "missing token", extraFile: missingTokenFile, wantInErr: "tokenSecretFile or tokenSecret"},
		{name: "both token forms", extraFile: bothTokenFormsFile, wantInErr: "cannot both be set"},
		{name: "extra token file 0644", extraFile: badSecretFile, wantInErr: "insecure permissions"},
		{name: "extra token file empty", extraFile: emptySecretFile, wantInErr: "is empty"},
		{name: "malformed PROXMOX_GPU", extraFile: validFile, env: map[string]string{"PROXMOX_GPU": "maybe"}, wantInErr: "PROXMOX_GPU"},
		{name: "malformed PROXMOX_MAX_MEMORY_MB", extraFile: validFile, env: map[string]string{"PROXMOX_MAX_MEMORY_MB": "lots"}, wantInErr: "PROXMOX_MAX_MEMORY_MB"},
		{name: "negative PROXMOX_MAX_MEMORY_MB", extraFile: validFile, env: map[string]string{"PROXMOX_MAX_MEMORY_MB": "-1"}, wantInErr: "must be >= 0"},
		{name: "malformed PROXMOX_WEIGHT", extraFile: validFile, env: map[string]string{"PROXMOX_WEIGHT": "heavy"}, wantInErr: "PROXMOX_WEIGHT"},
		{name: "negative PROXMOX_WEIGHT", extraFile: validFile, env: map[string]string{"PROXMOX_WEIGHT": "-2"}, wantInErr: "must be >= 0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := maps.Clone(baseEnv)
			env["PROXMOX_EXTRA_NODES_FILE"] = tc.extraFile
			for k, v := range tc.env {
				env[k] = v
			}
			var logs bytes.Buffer
			_, _, err := openRuntime(mapGetenv(env), "prod", netip.Addr{}, stubHostKeys, log.New(&logs, "", 0), nil)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantInErr)
			}
			for _, sensitive := range []string{primarySecret, extraSecret} {
				if strings.Contains(err.Error(), sensitive) {
					t.Fatalf("%s: error leaked token secret", tc.name)
				}
				if strings.Contains(logs.String(), sensitive) {
					t.Fatalf("%s: logs leaked token secret", tc.name)
				}
			}
		})
	}
}
