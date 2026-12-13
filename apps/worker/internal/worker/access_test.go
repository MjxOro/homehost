package worker

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/worker/internal/contract"
)

// specBaselineConf is the 01-homehost.conf text from the SSH gateway spec,
// spelled out so a drift in sshdBaselineConf fails here.
const specBaselineConf = `# homehost: keys only. The SSH password is checked by the homehost gateway.
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin prohibit-password
AuthorizedKeysFile .ssh/authorized_keys /etc/ssh/homehost/%u.keys
`

func ed25519Key(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func ecdsaKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// keyLine is key as "type base64", the stored ssh_host_keys line shape.
func keyLine(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func testGatewayKey(t *testing.T) (GatewayKey, ssh.PublicKey) {
	t.Helper()
	key := ed25519Key(t)
	gw, err := ParseGatewayKey([]byte(keyLine(key)+" ops@kitchen\n"), netip.MustParseAddr("10.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	return gw, key
}

// shellSyntaxOK parses script with sh -n: a quoting slip fails here, not
// in a guest.
func shellSyntaxOK(t *testing.T, script string) {
	t.Helper()
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
}

func TestParseGatewayKey(t *testing.T) {
	key := ed25519Key(t)
	pub := []byte(keyLine(key) + " ops@kitchen\n")

	got, err := ParseGatewayKey(pub, netip.MustParseAddr("10.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `from="10.0.0.1" ` + keyLine(key) + " homehost-gateway\n"; got.Line != want {
		t.Fatalf("line = %q, want %q", got.Line, want)
	}
	if want := ssh.FingerprintSHA256(key); got.Fingerprint != want || !strings.HasPrefix(want, "SHA256:") {
		t.Fatalf("fingerprint = %q, want %q", got.Fingerprint, want)
	}

	if unpinned, err := ParseGatewayKey(pub, netip.Addr{}); err == nil {
		t.Fatalf("accepted without a source IP: %q", unpinned.Line)
	}

	for name, bad := range map[string]string{
		"empty":     "",
		"garbage":   "not a key\n",
		"options":   `from="1.2.3.4" ` + keyLine(key) + "\n",
		"two keys":  keyLine(key) + "\n" + keyLine(ed25519Key(t)) + "\n",
		"truncated": keyLine(key)[:40] + "\n",
	} {
		if _, err := ParseGatewayKey([]byte(bad), netip.MustParseAddr("10.0.0.1")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPinPublicKey(t *testing.T) {
	key := ed25519Key(t)

	for _, tc := range []struct {
		name     string
		addr     netip.Addr
		comment  string
		wantFrom string
	}{
		{name: "ipv4", addr: netip.MustParseAddr("10.0.0.2"), comment: "homehost-worker", wantFrom: "10.0.0.2"},
		{name: "mapped ipv4", addr: netip.MustParseAddr("::ffff:10.0.0.2"), comment: "homehost-worker", wantFrom: "10.0.0.2"},
		{name: "ipv6", addr: netip.MustParseAddr("2001:db8::2"), comment: "homehost-worker", wantFrom: "2001:db8::2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PinPublicKey(key, tc.addr, tc.comment)
			if err != nil {
				t.Fatal(err)
			}
			wantLine := `from="` + tc.wantFrom + `" ` + keyLine(key) + " " + tc.comment + "\n"
			if got.Line != wantLine {
				t.Fatalf("line = %q, want %q", got.Line, wantLine)
			}
			if got.Fingerprint != ssh.FingerprintSHA256(key) {
				t.Fatalf("fingerprint = %q, want %q", got.Fingerprint, ssh.FingerprintSHA256(key))
			}
		})
	}

	if _, err := PinPublicKey(nil, netip.MustParseAddr("10.0.0.2"), "homehost-worker"); err == nil {
		t.Error("nil key accepted")
	}
	for name, addr := range map[string]netip.Addr{
		"zero addr": {},
		"zoned v6":  netip.MustParseAddr("fe80::1%eth0"),
	} {
		if _, err := PinPublicKey(key, addr, "homehost-worker"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, comment := range map[string]string{
		"empty":        "",
		"space":        "two words",
		"tab":          "tab\tword",
		"newline":      "line\nbreak",
		"double quote": `bad"comment`,
		"single quote": "bad'comment",
	} {
		if _, err := PinPublicKey(key, netip.MustParseAddr("10.0.0.2"), comment); err == nil {
			t.Errorf("comment %s: accepted", name)
		}
	}
}

func TestSSHBaselineScript(t *testing.T) {
	const keysEcho = "' | base64 -d > /etc/ssh/homehost/root.keys.tmp\n"
	t.Run("gateway", func(t *testing.T) {
		// Quotes and $ in the line must survive: it travels base64-encoded.
		gw := GatewayKey{Line: `from="10.0.0.9" ssh-ed25519 AAAA it's $(odd) homehost-gateway` + "\n"}
		script := sshBaselineScript(gw, netip.MustParseAddr("10.0.0.9"))
		shellSyntaxOK(t, script)
		if strings.Contains(script, "it's") {
			t.Fatal("gateway line reached the script unencoded")
		}
		start := strings.Index(script, "echo '")
		end := strings.Index(script, keysEcho)
		if start < 0 || end < start {
			t.Fatalf("root.keys write missing:\n%s", script)
		}
		decoded, err := base64.StdEncoding.DecodeString(script[start+len("echo '") : end])
		if err != nil || string(decoded) != gw.Line {
			t.Fatalf("root.keys = %q (%v), want %q", decoded, err, gw.Line)
		}
		if !strings.Contains(script, "sshd -T -C 'user=root,host=gw,addr=10.0.0.9' | grep -qx 'passwordauthentication no'\n") {
			t.Fatalf("effective-config check missing for the source IP:\n%s", script)
		}
	})
	t.Run("no gateway", func(t *testing.T) {
		script := sshBaselineScript(GatewayKey{}, netip.Addr{})
		shellSyntaxOK(t, script)
		if strings.Contains(script, "base64 -d") || !strings.Contains(script, ": > /etc/ssh/homehost/root.keys.tmp\n") {
			t.Fatalf("root.keys must be written empty without a gateway:\n%s", script)
		}
		if !strings.Contains(script, "sshd -T -C 'user=root,host=gw,addr=10.0.0.1' ") {
			t.Fatalf("effective-config check lost its default address:\n%s", script)
		}
	})
	t.Run("zoned ipv6 falls back and mapped ipv4 unmaps", func(t *testing.T) {
		zoned := sshBaselineScript(GatewayKey{}, netip.MustParseAddr("fe80::1%eth0;id"))
		shellSyntaxOK(t, zoned)
		if strings.Contains(zoned, "eth0") || strings.Contains(zoned, ";id") {
			t.Fatalf("zoned IPv6 leaked into baseline script:\n%s", zoned)
		}
		if !strings.Contains(zoned, "sshd -T -C 'user=root,host=gw,addr=10.0.0.1' ") {
			t.Fatalf("zoned IPv6 did not fall back to default address:\n%s", zoned)
		}
		mapped := sshBaselineScript(GatewayKey{}, netip.MustParseAddr("::ffff:10.0.0.9"))
		shellSyntaxOK(t, mapped)
		if !strings.Contains(mapped, "sshd -T -C 'user=root,host=gw,addr=10.0.0.9' ") {
			t.Fatalf("mapped IPv4 did not unmap:\n%s", mapped)
		}
	})
	t.Run("gateway and extra worker key", func(t *testing.T) {
		gw, _ := testGatewayKey(t)
		wk, err := PinPublicKey(ed25519Key(t), netip.MustParseAddr("10.0.0.2"), "homehost-worker")
		if err != nil {
			t.Fatal(err)
		}
		script := sshBaselineScript(gw, netip.MustParseAddr("10.0.0.1"), wk)
		shellSyntaxOK(t, script)
		start := strings.Index(script, "echo '")
		end := strings.Index(script, keysEcho)
		if start < 0 || end < start {
			t.Fatalf("root.keys write missing:\n%s", script)
		}
		decoded, err := base64.StdEncoding.DecodeString(script[start+len("echo '") : end])
		if err != nil || string(decoded) != gw.Line+wk.Line {
			t.Fatalf("root.keys = %q (%v), want %q", decoded, err, gw.Line+wk.Line)
		}
	})
	t.Run("extra worker key without gateway", func(t *testing.T) {
		wk, err := PinPublicKey(ed25519Key(t), netip.MustParseAddr("10.0.0.2"), "homehost-worker")
		if err != nil {
			t.Fatal(err)
		}
		script := sshBaselineScript(GatewayKey{}, netip.Addr{}, wk)
		shellSyntaxOK(t, script)
		start := strings.Index(script, "echo '")
		end := strings.Index(script, keysEcho)
		if start < 0 || end < start {
			t.Fatalf("root.keys write missing:\n%s", script)
		}
		decoded, err := base64.StdEncoding.DecodeString(script[start+len("echo '") : end])
		if err != nil || string(decoded) != wk.Line {
			t.Fatalf("root.keys = %q (%v), want %q", decoded, err, wk.Line)
		}
	})
	t.Run("zero extra key is identical to omitted", func(t *testing.T) {
		gw, _ := testGatewayKey(t)
		src := netip.MustParseAddr("10.0.0.1")
		if sshBaselineScript(gw, src, GatewayKey{}) != sshBaselineScript(gw, src) {
			t.Fatal("zero extra key altered baseline script")
		}
		if sshBaselineScript(GatewayKey{}, netip.Addr{}, GatewayKey{}) != sshBaselineScript(GatewayKey{}, netip.Addr{}) {
			t.Fatal("zero extra key altered no-gateway baseline script")
		}
	})

	script := sshBaselineScript(GatewayKey{}, netip.Addr{})
	for _, want := range []string{
		"cat > /etc/ssh/sshd_config.d/01-homehost.conf.tmp <<'HOMEHOST_EOF'\n" + specBaselineConf + "HOMEHOST_EOF\n",
		"mv -f /etc/ssh/sshd_config.d/01-homehost.conf.tmp /etc/ssh/sshd_config.d/01-homehost.conf\n",
		"rm -f /etc/ssh/sshd_config.d/60-homehost.conf\n",
		"chmod 0644 /etc/ssh/homehost/root.keys.tmp\n",
		"mv -f /etc/ssh/homehost/root.keys.tmp /etc/ssh/homehost/root.keys\n",
		"sshd -t\n",
		"then unit=ssh; else unit=sshd; fi\n",
		"systemctl reload-or-restart \"$unit\"\n",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("baseline lacks %q", want)
		}
	}
	// The host keys are the last thing printed, after the marker.
	if !strings.HasSuffix(script, "echo "+hostKeysMarker+"\ncat /etc/ssh/ssh_host_*_key.pub\n") {
		t.Fatalf("baseline must end with the marker and the host keys:\n%s", script)
	}
	if strings.Index(script, "sshd -t") > strings.Index(script, "systemctl reload-or-restart") {
		t.Fatal("sshd must be checked before it is reloaded")
	}
}

func TestParseHostKeys(t *testing.T) {
	ed, ec := ed25519Key(t), ecdsaKey(t)
	stray := ed25519Key(t)
	want := []string{keyLine(ec), keyLine(ed)}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	output := keyLine(stray) + " printed before the marker\nReloading sshd\n" + hostKeysMarker + "\n" +
		keyLine(ed) + " root@box\n\n" + keyLine(ec) + " root@box\r\n" + keyLine(ed) + " root@other\n"
	got, err := parseHostKeys(output)
	if err != nil {
		t.Fatal(err)
	}
	if got != strings.Join(want, "\n") {
		t.Fatalf("host keys = %q, want %q", got, strings.Join(want, "\n"))
	}

	for name, bad := range map[string]string{
		"no marker":    keyLine(ed) + "\n",
		"no keys":      "x\n" + hostKeysMarker + "\n\n",
		"invalid line": hostKeysMarker + "\n" + keyLine(ed) + "\ncat: /etc/ssh/ssh_host_*_key.pub: No such file\n",
		"options":      hostKeysMarker + "\n" + `from="10.0.0.1" ` + keyLine(ed) + "\n",
	} {
		if _, err := parseHostKeys(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// writeFile is one cloud-config write_files entry.
type writeFile struct {
	permissions, encoding, content string
}

// writeFiles reads the write_files entries of user-data built by
// buildUserData (+ appendDesktopToUserData), keyed by path: literal block
// scalars indented 6 spaces and single-quoted scalars.
func writeFiles(t *testing.T, userData string) map[string]writeFile {
	t.Helper()
	_, section, ok := strings.Cut(userData, "\nwrite_files:\n")
	if !ok {
		t.Fatalf("no write_files:\n%s", userData)
	}
	files := map[string]writeFile{}
	var path string
	var f writeFile
	inBlock := false
	flush := func() {
		if path != "" {
			files[path] = f
		}
	}
	for line := range strings.Lines(section) {
		line = strings.TrimSuffix(line, "\n")
		switch {
		case inBlock && strings.HasPrefix(line, "      "):
			f.content += line[6:] + "\n"
			continue
		case !strings.HasPrefix(line, " "):
			flush()
			return files
		}
		inBlock = false
		switch key, value, _ := strings.Cut(strings.TrimSpace(line), ": "); key {
		case "- path":
			flush()
			path, f = value, writeFile{}
		case "permissions":
			f.permissions = value
		case "encoding":
			f.encoding = value
		case "content":
			if value == "|" {
				inBlock = true
			} else {
				f.content = strings.ReplaceAll(strings.Trim(value, "'"), "''", "'")
			}
		case "content:":
			t.Fatalf("empty content scalar in %s", path)
		default:
			t.Fatalf("unexpected write_files line %q", line)
		}
	}
	t.Fatal("write_files runs to the end of user-data")
	return nil
}

func TestBuildUserData(t *testing.T) {
	gw, _ := testGatewayKey(t)
	owner := keyLine(ed25519Key(t)) + " o'brien@laptop"
	desktop := contract.PlanByID("desktop-ubuntu")
	if desktop == nil || desktop.Desktop == nil {
		t.Fatal("desktop-ubuntu plan missing")
	}
	for _, tc := range []struct {
		name    string
		pubkey  string
		gateway GatewayKey
		desktop bool
	}{
		{name: "owner key and gateway", pubkey: owner, gateway: gw},
		{name: "bare"},
		{name: "desktop", pubkey: owner, gateway: gw, desktop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userData := buildUserData(tc.pubkey, tc.gateway)
			if tc.desktop {
				var err error
				if userData, err = appendDesktopToUserData(userData, *desktop.Desktop, desktop.Desktop.User, newPassword()); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.HasPrefix(userData, "#cloud-config\n") || !strings.Contains(userData, "\nssh_pwauth: false\n") {
				t.Fatalf("user-data must disable password SSH:\n%s", userData)
			}
			for _, banned := range []string{"chpasswd", "root:", "ssh_pwauth: true", "60-homehost", "PasswordAuthentication yes"} {
				if strings.Contains(userData, banned) {
					t.Fatalf("user-data contains %q:\n%s", banned, userData)
				}
			}
			if hasKeys := strings.Contains(userData, "\nusers:\n  - name: root\n    ssh_authorized_keys:\n      - 'ssh-ed25519 "); hasKeys != (tc.pubkey != "") {
				t.Fatalf("owner key present = %v, want %v", hasKeys, tc.pubkey != "")
			}
			files := writeFiles(t, userData)
			conf := files["/etc/ssh/sshd_config.d/01-homehost.conf"]
			if conf.content != specBaselineConf || conf.permissions != "'0644'" || conf.encoding != "" {
				t.Fatalf("01-homehost.conf = %+v", conf)
			}
			keys := files["/etc/ssh/homehost/root.keys"]
			decoded, err := base64.StdEncoding.DecodeString(keys.content)
			if keys.encoding != "b64" || keys.permissions != "'0644'" || err != nil || string(decoded) != tc.gateway.Line {
				t.Fatalf("root.keys = %+v decoding to %q (%v), want %q", keys, decoded, err, tc.gateway.Line)
			}
			if tc.desktop {
				if _, ok := files["/etc/systemd/system/"+desktopService]; !ok {
					t.Fatalf("desktop unit missing from write_files: %v", files)
				}
			}
			if !strings.Contains(userData, "\nruncmd:\n  - systemctl restart ssh\n") {
				t.Fatalf("runcmd must restart ssh:\n%s", userData)
			}
		})
	}
}

func TestContainerSSHScript(t *testing.T) {
	gw, _ := testGatewayKey(t)
	baseline := sshBaselineScript(gw, netip.MustParseAddr("10.0.0.1"))
	owner := keyLine(ed25519Key(t)) + " o'brien@laptop"
	script := containerSSHScript(owner, "2001:db8:1::5", "2001:db8:1::", baseline)
	shellSyntaxOK(t, script)
	if strings.Contains(script, "chpasswd") || strings.Contains(script, "60-homehost.conf >") {
		t.Fatalf("container script still sets a password:\n%s", script)
	}
	if !strings.HasPrefix(script, "ssh-keygen -A\n") {
		t.Fatal("container script must generate host keys first")
	}
	if !strings.HasSuffix(script, "systemctl enable ssh\n"+baseline) {
		t.Fatalf("container script must enable ssh and end with the baseline:\n%s", script)
	}
	if !strings.Contains(script, "echo '"+base64.StdEncoding.EncodeToString([]byte(owner))+"' | base64 -d > /root/.ssh/authorized_keys\n") {
		t.Fatal("owner key setup missing")
	}
	if !strings.Contains(script, "addresses: [2001:db8:1::5/64]") {
		t.Fatal("in-guest IPv6 setup missing")
	}
}

func TestDesktopBootstrapScript(t *testing.T) {
	plan := contract.PlanByID("desktop-ubuntu")
	if plan == nil || plan.Desktop == nil {
		t.Fatal("desktop-ubuntu plan missing")
	}
	desktop := *plan.Desktop
	u := desktop.User

	script, err := desktopBootstrapScript(desktop, u, desktopPasswordFile)
	if err != nil {
		t.Fatal(err)
	}
	shellSyntaxOK(t, script)
	for _, want := range []string{
		"pwfile='" + desktopPasswordFile + "'\n",
		"trap 'rm -f -- \"$pwfile\"' EXIT\n",
		`Acquire::ForceIPv4 "true";`,
		"/etc/apt/apt.conf.d/99-homehost-force-ipv4",
		"chmod 0755 /home/" + u + "/.vnc/xstartup\n",
		"chmod 0644 /etc/systemd/system/" + desktopService + "\n",
		`[ -f "$pwfile" ] && cat -- "$pwfile" | sudo -u ` + u + " -H kasmvncpasswd -u " + u + " -w /home/" + u + "/.kasmpasswd && rm -f -- \"$pwfile\"",
		"systemctl daemon-reload && systemctl enable --now " + desktopService + "\n",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("desktop bootstrap missing %q", want)
		}
	}

	extractB64 := func(suffix string) string {
		t.Helper()
		const prefix = "printf '%s' '"
		end := strings.Index(script, suffix)
		if end < 0 {
			t.Fatalf("missing %q in script:\n%s", suffix, script)
		}
		start := strings.LastIndex(script[:end], prefix)
		if start < 0 {
			t.Fatalf("missing %q before %q", prefix, suffix)
		}
		decoded, err := base64.StdEncoding.DecodeString(script[start+len(prefix) : end])
		if err != nil {
			t.Fatalf("decode %q: %v", suffix, err)
		}
		return string(decoded)
	}

	if got := extractB64("' | base64 -d > /home/" + u + "/.vnc/xstartup\n"); got != desktopXstartup() {
		t.Fatalf("xstartup = %q, want %q", got, desktopXstartup())
	}
	if got := extractB64("' | base64 -d > /etc/systemd/system/" + desktopService + "\n"); got != desktopSystemdUnit(desktop) {
		t.Fatalf("systemd unit = %q, want %q", got, desktopSystemdUnit(desktop))
	}

	userIdx := strings.Index(script, "useradd -m -s /bin/bash "+u)
	vncIdx := strings.Index(script, "mkdir -p /home/"+u+"/.vnc\n")
	xstartupIdx := strings.Index(script, "> /home/"+u+"/.vnc/xstartup\n")
	if userIdx < 0 || vncIdx < userIdx || xstartupIdx < vncIdx {
		t.Fatalf("expected user creation -> .vnc dir -> xstartup write order (%d, %d, %d)", userIdx, vncIdx, xstartupIdx)
	}

	for _, badUser := range []string{"", "root;id", "../bad", "UPPER", "1start", "a b"} {
		if _, err := desktopBootstrapScript(desktop, badUser, desktopPasswordFile); err == nil {
			t.Errorf("desktopBootstrapScript accepted invalid username %q", badUser)
		}
		if _, err := appendDesktopToUserData(buildUserData("", GatewayKey{}), desktop, badUser, newPassword()); err == nil {
			t.Errorf("appendDesktopToUserData accepted invalid username %q", badUser)
		}
	}
	for _, badPath := range []string{"", "relative.pw", "/run/bad'pw", "/run/bad\npw"} {
		if _, err := desktopBootstrapScript(desktop, u, badPath); err == nil {
			t.Errorf("desktopBootstrapScript accepted invalid password file path %q", badPath)
		}
	}
}

func TestValidTenantIPv4AndDesktopRouteValidation(t *testing.T) {
	cidr := netip.MustParsePrefix("10.10.0.0/24")
	for _, tc := range []struct {
		cidr netip.Prefix
		ip   string
		ok   bool
	}{
		{netip.Prefix{}, "10.0.0.9", true},
		{netip.Prefix{}, "127.0.0.1", false},
		{netip.Prefix{}, "169.254.169.254", false},
		{netip.Prefix{}, "0.0.0.0", false},
		{netip.Prefix{}, "::1", false},
		{netip.Prefix{}, "2001:db8::1", false},
		{netip.Prefix{}, "::ffff:10.0.0.9", false},
		{netip.Prefix{}, "not-an-ip", false},
		{cidr, "10.10.0.5", true},
		{cidr, "10.10.1.5", false},
		{cidr, "10.0.0.9", false},
	} {
		if _, ok := validTenantIPv4(tc.cidr, tc.ip); ok != tc.ok {
			t.Errorf("validTenantIPv4(%v, %q) = %v, want %v", tc.cidr, tc.ip, ok, tc.ok)
		}
	}

	dir := t.TempDir()
	w := New(Config{
		RoutesDir:       dir,
		TenantCIDR:      cidr,
		GatewaySourceIP: netip.MustParseAddr("10.10.0.1"),
	}, nil, nil, nil, log.New(io.Discard, "", 0))

	if _, ok := w.checkTenantIPv4("10.10.0.1"); ok {
		t.Fatal("checkTenantIPv4 accepted GatewaySourceIP")
	}
	for name, bad := range map[string]desktopRoute{
		"gateway ip":       {instanceName: "req-1", desktopHostname: "box-vnc.lab.example.test", backendHost: "10.10.0.1", kasmPort: 6090},
		"out of cidr":      {instanceName: "req-1", desktopHostname: "box-vnc.lab.example.test", backendHost: "10.20.0.5", kasmPort: 6090},
		"loopback":         {instanceName: "req-1", desktopHostname: "box-vnc.lab.example.test", backendHost: "127.0.0.1", kasmPort: 6090},
		"invalid hostname": {instanceName: "req-1", desktopHostname: "bad host!", backendHost: "10.10.0.5", kasmPort: 6090},
		"port zero":        {instanceName: "req-1", desktopHostname: "box-vnc.lab.example.test", backendHost: "10.10.0.5", kasmPort: 0},
		"port too high":    {instanceName: "req-1", desktopHostname: "box-vnc.lab.example.test", backendHost: "10.10.0.5", kasmPort: 70000},
	} {
		if err := w.writeDesktopRoute(bad); err == nil {
			t.Errorf("%s: writeDesktopRoute accepted invalid spec %+v", name, bad)
		}
	}

	good := desktopRoute{instanceName: "req-ok", desktopHostname: "box-vnc.lab.example.test", backendHost: "10.10.0.5", kasmPort: 6090}
	if err := w.writeDesktopRoute(good); err != nil {
		t.Fatalf("valid desktop route rejected: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, desktopRouteFileName(good.instanceName)))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("routes dir entries = %d (%v), want 1 (atomic rename left temp files?)", len(entries), err)
	}
}
