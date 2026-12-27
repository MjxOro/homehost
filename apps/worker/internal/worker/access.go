package worker

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/crypto/ssh"
)

var ipv6DNS = []string{"2606:4700:4700::1111", "2001:4860:4860::8888"}

// newPassword is 18 random bytes as base64url: shell- and YAML-safe.
func newPassword() string {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// passwordHash is the ssh_password_hash the gateway compares against: the
// password is high-entropy, so a fast hash is enough.
func passwordHash(password string) string {
	sum := sha256.Sum256([]byte(password))
	return hex.EncodeToString(sum[:])
}

// gatewayOf is the routed prefix's ::ffff, mirrored by infra/host/homehost-brnet.sh.
func gatewayOf(prefix string) string {
	return strings.TrimRight(prefix, ":") + "::ffff"
}

func buildNetConfig(ipv6, gateway string) string {
	return `version: 2
ethernets:
  lan:
    match:
      name: "e*"
    dhcp4: true
    dhcp6: false
    addresses: [` + ipv6 + `/64]
    routes:
      - to: "::/0"
        via: ` + gateway + `
    nameservers:
      addresses: [` + strings.Join(ipv6DNS, ", ") + `]
`
}

func yamlSingle(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// GatewayKey is the SSH gateway's client key as installed on every box.
// The zero value means no gateway is configured: boxes still get the
// keys-only sshd baseline, with an empty root.keys.
type GatewayKey struct {
	// Line is the /etc/ssh/homehost/root.keys entry, newline-terminated.
	Line string
	// Fingerprint is ssh.FingerprintSHA256 of the key, stored as
	// server_requests.ssh_gateway_key once installed.
	Fingerprint string
}

// PinPublicKey formats key as a /etc/ssh/homehost/root.keys line restricted
// with from="..." to sourceIP. sourceIP must be valid, unmapped, and zone-free,
// and comment must be a non-empty single word without whitespace or quotes.
func PinPublicKey(key ssh.PublicKey, sourceIP netip.Addr, comment string) (GatewayKey, error) {
	if key == nil {
		return GatewayKey{}, errors.New("pinned key needs a public key")
	}
	sourceIP = sourceIP.Unmap()
	if !sourceIP.IsValid() || sourceIP.Zone() != "" {
		return GatewayKey{}, errors.New("pinned key needs a valid source IP")
	}
	if comment == "" {
		return GatewayKey{}, errors.New("pinned key needs a comment")
	}
	for _, r := range comment {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f || r == '"' || r == '\'' {
			return GatewayKey{}, errors.New("pinned key comment must be a single unquoted word")
		}
	}
	line := fmt.Sprintf("from=%q %s %s\n", sourceIP.String(), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), comment)
	return GatewayKey{Line: line, Fingerprint: ssh.FingerprintSHA256(key)}, nil
}

// ParseGatewayKey turns the gateway's OpenSSH public key file into its
// root.keys line, restricted with from="..." to sourceIP (the gateway's
// upstream source): an unrestricted gateway key is never installed.
func ParseGatewayKey(pub []byte, sourceIP netip.Addr) (GatewayKey, error) {
	key, _, options, rest, err := ssh.ParseAuthorizedKey(pub)
	if err != nil {
		return GatewayKey{}, fmt.Errorf("not an OpenSSH public key: %w", err)
	}
	if len(options) > 0 {
		return GatewayKey{}, errors.New("public key file must not carry authorized_keys options")
	}
	if len(strings.TrimSpace(string(rest))) > 0 {
		return GatewayKey{}, errors.New("public key file must hold exactly one key")
	}
	return PinPublicKey(key, sourceIP, "homehost-gateway")
}

// sshdBaselineConf is /etc/ssh/sshd_config.d/01-homehost.conf. sshd keeps
// the first value it reads, so 01- beats cloud-init's 50-cloud-init.conf.
const sshdBaselineConf = `# homehost: keys only. The SSH password is checked by the homehost gateway.
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin prohibit-password
AuthorizedKeysFile .ssh/authorized_keys /etc/ssh/homehost/%u.keys
`

const (
	sshdBaselinePath = "/etc/ssh/sshd_config.d/01-homehost.conf"
	gatewayKeysPath  = "/etc/ssh/homehost/root.keys"
	// hostKeysMarker precedes the host key lines in the baseline's output,
	// so anything sshd or systemctl printed earlier is never parsed.
	hostKeysMarker = "HOMEHOST_SSH_HOST_KEYS"
	// verifyAddrDefault stands in for the gateway's address in the sshd -T
	// check when no SSH_GATEWAY_SOURCE_IP is configured.
	verifyAddrDefault = "10.0.0.1"
)

// sshBaselineScript is the idempotent box SSH baseline (VMs and containers),
// run with `sh -euc`: keys-only sshd, the gateway's (and any extraKeys')
// root.keys entries (empty without any keys), the legacy password drop-in
// removed, sshd checked and reloaded, then the host keys printed after
// hostKeysMarker. The key lines travel base64-encoded so their content can
// never break quoting.
func sshBaselineScript(gateway GatewayKey, sourceIP netip.Addr, extraKeys ...GatewayKey) string {
	verifyAddr := verifyAddrDefault
	if src := sourceIP.Unmap(); src.IsValid() && src.Zone() == "" {
		verifyAddr = src.String()
	}
	var keys strings.Builder
	if gateway.Line != "" {
		keys.WriteString(gateway.Line)
	}
	for _, k := range extraKeys {
		if k.Line == "" {
			continue
		}
		if keys.Len() > 0 && !strings.HasSuffix(keys.String(), "\n") {
			keys.WriteByte('\n')
		}
		keys.WriteString(k.Line)
	}
	writeKeys := ": > " + gatewayKeysPath + ".tmp\n"
	if keys.Len() > 0 {
		writeKeys = "echo '" + base64.StdEncoding.EncodeToString([]byte(keys.String())) + "' | base64 -d > " + gatewayKeysPath + ".tmp\n"
	}
	return "umask 022\n" +
		"mkdir -p /etc/ssh/sshd_config.d /etc/ssh/homehost /run/sshd\n" +
		"cat > " + sshdBaselinePath + ".tmp <<'HOMEHOST_EOF'\n" + sshdBaselineConf + "HOMEHOST_EOF\n" +
		"chmod 0644 " + sshdBaselinePath + ".tmp\n" +
		"mv -f " + sshdBaselinePath + ".tmp " + sshdBaselinePath + "\n" +
		"rm -f /etc/ssh/sshd_config.d/60-homehost.conf\n" +
		writeKeys +
		"chmod 0644 " + gatewayKeysPath + ".tmp\n" +
		"mv -f " + gatewayKeysPath + ".tmp " + gatewayKeysPath + "\n" +
		"sshd -t\n" +
		"sshd -T -C 'user=root,host=gw,addr=" + verifyAddr + "' | grep -qx 'passwordauthentication no'\n" +
		"if systemctl cat ssh.service >/dev/null 2>&1; then unit=ssh; else unit=sshd; fi\n" +
		"systemctl reload-or-restart \"$unit\"\n" +
		"echo " + hostKeysMarker + "\n" +
		"cat /etc/ssh/ssh_host_*_key.pub\n"
}

// parseHostKeys reads the host key lines after the baseline's marker and
// returns them as ssh_host_keys: "type base64" (comments dropped), sorted,
// deduplicated, newline-joined. Any line that is not a plain public key
// fails, as does output without at least one key.
func parseHostKeys(output string) (string, error) {
	i := strings.LastIndex(output, hostKeysMarker+"\n")
	if i < 0 {
		return "", errors.New("host key marker missing from baseline output")
	}
	var keys []string
	for line := range strings.Lines(output[i+len(hostKeysMarker)+1:]) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, _, options, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil || len(options) > 0 {
			return "", errors.New("invalid host key line in baseline output")
		}
		keys = append(keys, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))))
	}
	if len(keys) == 0 {
		return "", errors.New("no host keys in baseline output")
	}
	slices.Sort(keys)
	return strings.Join(slices.Compact(keys), "\n"), nil
}

// buildUserData is the VM cloud-config: the owner's key when provided and
// the keys-only sshd baseline files (the SSH password lives only at the
// gateway). openssh-server is baked into the image, so first boot runs no
// apt; the apt conf only serves later recipe installs. The provision path
// re-runs the full baseline once the box is reachable.
func buildUserData(sshPubkey string, gateway GatewayKey) string {
	keys := ""
	if sshPubkey != "" {
		keys = "users:\n  - name: root\n    ssh_authorized_keys:\n      - " + yamlSingle(sshPubkey) + "\n"
	}
	return `#cloud-config
manage_etc_hosts: true
apt:
  conf: |
    Acquire::ForceIPv4 "true";
` + keys + `ssh_pwauth: false
write_files:
  - path: ` + sshdBaselinePath + `
    permissions: '0644'
    content: |
` + indentBlock(sshdBaselineConf, 6) + `
  - path: ` + gatewayKeysPath + `
    permissions: '0644'
    encoding: b64
    content: ` + yamlSingle(base64.StdEncoding.EncodeToString([]byte(gateway.Line))) + `
runcmd:
  - systemctl restart ssh
`
}

// containerSSHScript configures the baked sshd in a running container
// (containers ignore cloud-init), run fail-fast with `sh -euc`. The image
// ships without host keys, so each box generates its own here. The pubkey
// travels base64-encoded so key comments can never break quoting. With
// containerIPv6 set, the static v6 is configured in-guest: incusbr0 rejects
// a live NIC override. The SSH baseline (keys-only sshd) runs last.
func containerSSHScript(sshPubkey, containerIPv6, prefix, baseline string) string {
	keySetup := ""
	if sshPubkey != "" {
		encoded := base64.StdEncoding.EncodeToString([]byte(sshPubkey))
		keySetup = "mkdir -p /root/.ssh\nchmod 700 /root/.ssh\necho '" + encoded + "' | base64 -d > /root/.ssh/authorized_keys\nchmod 600 /root/.ssh/authorized_keys\n"
	}
	v6Setup := ""
	if containerIPv6 != "" {
		gateway := gatewayOf(prefix)
		netplan := "network:\n  version: 2\n  ethernets:\n    eth0:\n      dhcp4: true\n      dhcp6: false\n      addresses: [" + containerIPv6 + "/64]\n      routes:\n        - to: \"::/0\"\n          via: \"" + gateway + "\"\n      nameservers:\n        addresses: [" + strings.Join(ipv6DNS, ", ") + "]\n"
		v6Setup = "mkdir -p /etc/netplan\ncat > /etc/netplan/60-homehost-v6.yaml <<'HOMEHOST_EOF'\n" + netplan + "HOMEHOST_EOF\nif command -v netplan >/dev/null 2>&1; then netplan apply; else # No netplan: live-only addresses, lost on reboot.\nip -6 addr add " + containerIPv6 + "/64 dev eth0 2>/dev/null || true\nip -6 route add default via " + gateway + " dev eth0 2>/dev/null || true\nfi\n"
	}
	return "ssh-keygen -A\n" + keySetup + v6Setup + "systemctl enable ssh\n" + baseline
}
