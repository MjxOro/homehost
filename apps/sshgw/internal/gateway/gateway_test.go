package gateway

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/MjxOro/homehost/apps/sshgw/internal/audit"
	"github.com/MjxOro/homehost/apps/sshgw/internal/policy"
	"github.com/MjxOro/homehost/apps/sshgw/internal/routes"
)

func exitStatus(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *ssh.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("want exit status, got %v", err)
	}
	return ee.ExitStatus()
}

func TestKeyAuthExecRelaysStdoutStderrAndExitStatus(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dialKey()

	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	sess.Stdout, sess.Stderr = &stdout, &stderr
	if got := exitStatus(t, sess.Run("stderr")); got != 3 {
		t.Fatalf("exit status %d, want 3", got)
	}
	if stdout.String() != "out\n" || stderr.String() != "err\n" {
		t.Fatalf("stdout %q stderr %q", stdout.String(), stderr.String())
	}

	sess, err = c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Setenv("LANG", "C.UTF-8"); err != nil {
		t.Fatalf("env request not relayed: %v", err)
	}
	out, err := sess.Output("env")
	if err != nil || string(out) != "[LANG=C.UTF-8]" {
		t.Fatalf("env: %q %v", out, err)
	}

	o := h.rec.lastOpened()
	if o.method != "publickey" || o.fingerprint != ssh.FingerprintSHA256(h.userKey.PublicKey()) {
		t.Fatalf("opened method %q fp %q", o.method, o.fingerprint)
	}
	if o.s.Target != h.route.Name || o.s.RequestID != h.route.RequestID || o.s.UserID != h.route.OwnerID ||
		!o.s.ClientIP.IsLoopback() || o.s.ClientPort == 0 || !strings.HasPrefix(o.s.ClientVersion, "SSH-2.0-") {
		t.Fatalf("opened session %+v", o.s)
	}
	c.Close()
	waitFor(t, "Closed", func() bool { return h.rec.nClosed() == 1 })
	if cl := h.rec.lastClosed(); cl.id != o.s.ID || cl.bytesOut != int64(len("out\nerr\n[LANG=C.UTF-8]")) {
		t.Fatalf("closed %+v", cl)
	}
	if h.rec.count(audit.SessionsOpened) != 1 || h.rec.count(audit.Connections) != 1 {
		t.Fatal("stats not counted")
	}
	waitFor(t, "releases", func() bool {
		h.lim.mu.Lock()
		defer h.lim.mu.Unlock()
		return h.lim.admitRelease == 1 && h.lim.sessRelease == 1
	})
	if len(h.lim.snapshotFails()) != 0 {
		t.Fatal("successful sign-in counted as failure")
	}
}

// A command that exits at once makes the box send the exec reply, exit
// status and close back to back; the client must still see all three.
func TestFastExitKeepsReplyBeforeClose(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dialKey()
	defer c.Close()
	for range 100 {
		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		if got := exitStatus(t, sess.Run("stderr")); got != 3 {
			t.Fatalf("exit status %d", got)
		}
	}
}

func TestPasswordAuth(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c, err := h.dial(h.route.Name, ssh.Password(h.password))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	sess.Stdin = strings.NewReader("via password")
	out, err := sess.Output("cat")
	if err != nil || string(out) != "via password" {
		t.Fatalf("cat: %q %v", out, err)
	}
	if o := h.rec.lastOpened(); o.method != "password" || o.fingerprint != "" {
		t.Fatalf("opened %+v", o)
	}
}

func TestWrongPasswordCountedAndIndistinguishableFromUnknownTarget(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	wrong := ssh.RetryableAuthMethod(ssh.PasswordCallback(func() (string, error) { return newPassword(t), nil }), 2)
	_, errWrong := h.dial(h.route.Name, wrong)
	if errWrong == nil {
		t.Fatal("wrong password accepted")
	}
	_, errUnknown := h.dial("no-such-box", ssh.RetryableAuthMethod(ssh.PasswordCallback(func() (string, error) { return newPassword(t), nil }), 2))
	if errUnknown == nil || errUnknown.Error() != errWrong.Error() {
		t.Fatalf("errors differ: %v vs %v", errWrong, errUnknown)
	}
	waitFor(t, "both handled", func() bool { return h.rec.count(audit.UnknownTarget) == 1 && h.rec.nFailed() == 1 })

	fails := h.lim.snapshotFails()
	want := []failCall{{policy.AuthFailure, 1}, {policy.AuthFailure, 1}, {policy.ScanFailure, 1}}
	if !slices.Equal(fails, want) {
		t.Fatalf("fails %v, want %v", fails, want)
	}
	h.lim.mu.Lock()
	pw := h.lim.pwFailures[h.route.RequestID]
	h.lim.mu.Unlock()
	if pw != 2 {
		t.Fatalf("password failures %d, want 2", pw)
	}
	f := h.rec.lastFailed()
	if f.outcome != audit.OutcomeAuthFailed || f.failures != 2 || f.method != "password" || f.s.Target != h.route.Name {
		t.Fatalf("failed %+v", f)
	}
	if h.rec.count(audit.AuthFailed) != 1 {
		t.Fatal("auth_failed not counted")
	}
}

func TestRejectedPublicKeysCountOncePerConnection(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	_, err := h.dial(h.route.Name, ssh.PublicKeys(newSigner(t), newSigner(t), newSigner(t)))
	if err == nil {
		t.Fatal("unknown keys accepted")
	}
	waitFor(t, "Failed", func() bool { return h.rec.nFailed() == 1 })
	if fails := h.lim.snapshotFails(); !slices.Equal(fails, []failCall{{policy.AuthFailure, 1}}) {
		t.Fatalf("fails %v", fails)
	}
	if f := h.rec.lastFailed(); f.outcome != audit.OutcomeAuthFailed || f.failures != 1 || f.method != "publickey" {
		t.Fatalf("failed %+v", f)
	}
}

func TestRejectedKeyThenPasswordSucceeds(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c, err := h.dial(h.route.Name, ssh.PublicKeys(newSigner(t)), ssh.Password(h.password))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	waitFor(t, "Closed", func() bool { return h.rec.nClosed() == 1 })
	if fails := h.lim.snapshotFails(); len(fails) != 0 {
		t.Fatalf("fails %v", fails)
	}
}

func TestScanFailures(t *testing.T) {
	t.Parallel()
	t.Run("unknown target", func(t *testing.T) {
		h := newHarness(t, nil)
		if _, err := h.dial("nope", ssh.PublicKeys(h.userKey)); err == nil {
			t.Fatal("unknown target accepted")
		}
		waitFor(t, "UnknownTarget", func() bool { return h.rec.count(audit.UnknownTarget) == 1 })
		if fails := h.lim.snapshotFails(); !slices.Equal(fails, []failCall{{policy.ScanFailure, 1}}) {
			t.Fatalf("fails %v", fails)
		}
		if h.rec.nFailed() != 0 {
			t.Fatal("unknown target got a session row")
		}
	})
	t.Run("no credential", func(t *testing.T) {
		h := newHarness(t, nil)
		if _, err := h.dial(h.route.Name); err == nil {
			t.Fatal("none auth accepted")
		}
		waitFor(t, "Failed", func() bool { return h.rec.nFailed() == 1 })
		if fails := h.lim.snapshotFails(); !slices.Equal(fails, []failCall{{policy.ScanFailure, 1}}) {
			t.Fatalf("fails %v", fails)
		}
		if f := h.rec.lastFailed(); f.method != "" || f.outcome != audit.OutcomeAuthFailed || f.failures != 0 {
			t.Fatalf("failed %+v", f)
		}
	})
	t.Run("handshake garbage", func(t *testing.T) {
		h := newHarness(t, nil)
		c, err := net.Dial("tcp", h.addr)
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte("GET / HTTP/1.1\r\n\r\n"))
		c.(*net.TCPConn).CloseWrite()
		io.Copy(io.Discard, c)
		c.Close()
		waitFor(t, "HandshakeFailed", func() bool { return h.rec.count(audit.HandshakeFailed) == 1 })
		if fails := h.lim.snapshotFails(); !slices.Equal(fails, []failCall{{policy.ScanFailure, 1}}) {
			t.Fatalf("fails %v", fails)
		}
	})
}

func TestPasswordLockedRejectsWithoutCountingIP(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.lim.with(func(l *fakeLimiter) { l.locked[h.route.RequestID] = true })
	if _, err := h.dial(h.route.Name, ssh.Password(h.password)); err == nil {
		t.Fatal("locked password accepted")
	}
	waitFor(t, "Failed", func() bool { return h.rec.nFailed() == 1 })
	if fails := h.lim.snapshotFails(); len(fails) != 0 {
		t.Fatalf("locked attempt counted against the IP: %v", fails)
	}
	if f := h.rec.lastFailed(); f.outcome != audit.OutcomeRateLimited || f.method != "password" {
		t.Fatalf("failed %+v", f)
	}
	if h.rec.count(audit.RateLimited) != 1 {
		t.Fatal("rate_limited not counted")
	}
	// Keys keep working while passwords are locked.
	h.dialKey().Close()
}

func TestRejectedBeforeHandshake(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		verdict policy.Verdict
		counter audit.Counter
	}{{policy.RejectBanned, audit.RejectedBanned}, {policy.RejectBusy, audit.RejectedBusy}} {
		h := newHarness(t, nil)
		h.lim.with(func(l *fakeLimiter) { l.verdict = tc.verdict })
		c, err := net.Dial("tcp", h.addr)
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := c.Read(make([]byte, 64))
		c.Close()
		if n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("verdict %d: read %d bytes, %v; want immediate close", tc.verdict, n, err)
		}
		if h.rec.count(tc.counter) != 1 || h.rec.count(audit.Connections) != 1 {
			t.Fatalf("verdict %d not counted", tc.verdict)
		}
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		setup   func(h *harness)
		outcome string
		counter audit.Counter
		message string
	}{
		{"host key mismatch", func(h *harness) {
			r := *h.route
			r.HostKeys = []ssh.PublicKey{newSigner(t).PublicKey()}
			h.table.set(&r)
		}, audit.OutcomeUpstreamFailed, audit.UpstreamFailed, "homehost: the box is not reachable right now\r\n"},
		{"session limit", func(h *harness) { h.lim.with(func(l *fakeLimiter) { l.denySessions = true }) },
			audit.OutcomePolicyDenied, audit.PolicyDenied, "homehost: too many open sessions for this box or account\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			tc.setup(h)
			c := h.dialKey()
			defer c.Close()
			if _, err := c.Dial("tcp", "127.0.0.1:1"); err == nil {
				t.Fatal("forward allowed on a refused connection")
			}
			sess, err := c.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			sess.Stdout, sess.Stderr = &stdout, &stderr
			if got := exitStatus(t, sess.Run("cat")); got != 1 {
				t.Fatalf("exit %d", got)
			}
			if stderr.String() != tc.message || stdout.Len() != 0 {
				t.Fatalf("stderr %q stdout %q", stderr.String(), stdout.String())
			}
			f := h.rec.lastFailed()
			if f.outcome != tc.outcome || f.method != "publickey" {
				t.Fatalf("failed %+v", f)
			}
			if h.rec.count(tc.counter) != 1 || h.box.logins() != 0 {
				t.Fatal("refusal not counted or box reached")
			}
		})
	}
}

func TestPinnedRSAHostKeyRestrictsAlgorithms(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaSigner, err := ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	// The box also has an ed25519 key, which clients prefer by default;
	// only its RSA key is pinned, so the gateway must ask for RSA.
	box := newTestBox(t, h.clientKey.PublicKey(), rsaSigner)
	r := *h.route
	r.Addr = box.addr()
	r.HostKeys = []ssh.PublicKey{rsaSigner.PublicKey()}
	h.table.set(&r)
	c := h.dialKey()
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := sess.Output("stderr"); string(out) != "out\n" || exitStatus(t, err) != 3 {
		t.Fatalf("output %q %v", out, err)
	}
	if got := hostKeyAlgorithms(r.HostKeys); !slices.Equal(got, []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}) {
		t.Fatalf("algorithms %v", got)
	}
}

func TestBoxHostKeyAnnouncementNotRelayed(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	nc, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	conn, chans, reqs, err := ssh.NewClientConn(nc, h.addr, h.clientConfig(h.route.Name, ssh.PublicKeys(h.userKey)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() {
		for nc := range chans {
			nc.Reject(ssh.Prohibited, "")
		}
	}()
	for r := range reqs {
		if r.WantReply {
			r.Reply(false, nil)
		}
		switch r.Type {
		case keepaliveRequest:
			continue
		case "box-hello@test":
			return
		default:
			t.Fatalf("relayed global request %q", r.Type)
		}
	}
	t.Fatal("connection closed before the box's requests arrived")
}

func TestPtyShellWindowChange(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dialKey()
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdin, _ := sess.StdinPipe()
	stdoutPipe, _ := sess.StdoutPipe()
	stdout := bufio.NewReader(stdoutPipe)
	if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{ssh.ECHO: 0}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	expectLine := func(want string) {
		t.Helper()
		line, err := stdout.ReadString('\n')
		if err != nil || line != want {
			t.Fatalf("got %q %v, want %q", line, err, want)
		}
	}
	expectLine("pty xterm-256color 80x24\n")
	if err := sess.WindowChange(40, 100); err != nil {
		t.Fatal(err)
	}
	expectLine("win 100x40\n")
	io.WriteString(stdin, "typed\n")
	expectLine("typed\n")
	stdin.Close()
	if err := sess.Wait(); err != nil {
		t.Fatal(err)
	}
}

func echoServer(t *testing.T) net.Listener {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				io.Copy(c, c)
				c.Close()
			}()
		}
	}()
	return ln
}

func roundTrip(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil || string(got) != msg {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestLocalForward(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	echo := echoServer(t)
	c := h.dialKey()
	defer c.Close()
	conn, err := c.Dial("tcp", echo.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, "through -L")
	conn.Close()
	if _, err := c.Dial("tcp", "127.0.0.1:1"); err == nil {
		t.Fatal("dial to a closed port succeeded")
	}
}

func TestRemoteForward(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dialKey()
	defer c.Close()
	ln, err := c.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		io.Copy(conn, conn)
		conn.Close()
	}()
	// ln.Addr carries the port the box allocated: the reply payload made it
	// back through the gateway.
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, "through -R")
	conn.Close()
	if err := ln.Close(); err != nil {
		t.Fatalf("cancel-tcpip-forward: %v", err)
	}
}

func TestAgentForwarding(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		t.Fatal(err)
	}
	pub, _ := ssh.NewPublicKey(priv.Public())
	c := h.dialKey()
	defer c.Close()
	if err := agent.ForwardToAgent(c, keyring); err != nil {
		t.Fatal(err)
	}
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.RequestAgentForwarding(sess); err != nil {
		t.Fatal(err)
	}
	out, err := sess.Output("agent")
	if err != nil || string(out) != ssh.FingerprintSHA256(pub)+"\n" {
		t.Fatalf("agent: %q %v", out, err)
	}
}

func TestByteCounters(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	payload := make([]byte, 3<<20+17)
	rand.Read(payload)
	c := h.dialKey()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	sess.Stdin = bytes.NewReader(payload)
	out, err := sess.Output("cat")
	if err != nil || !bytes.Equal(out, payload) {
		t.Fatalf("cat: %d bytes, %v", len(out), err)
	}
	c.Close()
	waitFor(t, "Closed", func() bool { return h.rec.nClosed() == 1 })
	if cl := h.rec.lastClosed(); cl.bytesIn != int64(len(payload)) || cl.bytesOut != int64(len(payload)) {
		t.Fatalf("bytes in %d out %d, want %d", cl.bytesIn, cl.bytesOut, len(payload))
	}
}

// startWaiting opens a session whose box command runs until stdin closes.
func startWaiting(t *testing.T, c *ssh.Client) *ssh.Session {
	t.Helper()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sess.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("wait"); err != nil {
		t.Fatal(err)
	}
	return sess
}

func waitEnds(t *testing.T, sess *ssh.Session, within time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { sess.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(within):
		t.Fatalf("session still open after %v", within)
	}
}

func TestRevocation(t *testing.T) {
	t.Parallel()
	const tick = 100 * time.Millisecond
	for _, tc := range []struct {
		name   string
		revoke func(h *harness)
	}{
		{"route removed", func(h *harness) { h.table.remove(h.route.Name) }},
		{"box rebuilt", func(h *harness) {
			r := *h.route
			r.RequestID = "22222222-2222-4222-8222-222222222222"
			h.table.set(&r)
		}},
		{"ip banned", func(h *harness) {
			h.lim.with(func(l *fakeLimiter) { l.banned = true })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(c *Config) { c.RevokeInterval = tick })
			c := h.dialKey()
			defer c.Close()
			sess := startWaiting(t, c)
			time.Sleep(2 * tick)
			if h.rec.nClosed() != 0 {
				t.Fatal("closed before revocation")
			}
			tc.revoke(h)
			// One tick plus scheduling slack.
			waitEnds(t, sess, tick+time.Second)
			waitFor(t, "Closed", func() bool { return h.rec.nClosed() == 1 })
		})
	}
}

func TestShutdownRecordsClosed(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dialKey()
	defer c.Close()
	sess := startWaiting(t, c)
	h.gw.Shutdown()
	if h.rec.nClosed() != 1 {
		t.Fatal("Shutdown returned before the live session recorded Closed")
	}
	waitEnds(t, sess, 5*time.Second)
	if _, err := h.dial(h.route.Name, ssh.PublicKeys(h.userKey)); err == nil {
		t.Fatal("accepting after Shutdown")
	}
}

// freezeProxy forwards TCP until frozen, then stops delivering bytes in the
// frozen direction, like a peer that vanished without a FIN (frozen) or stopped
// sending protocol replies (freezeUp).
type freezeProxy struct {
	ln       net.Listener
	frozen   atomic.Bool
	freezeUp atomic.Bool
	mu       sync.Mutex
	conns    []net.Conn
}

func newFreezeProxy(t *testing.T, target string) *freezeProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &freezeProxy{ln: ln}
	t.Cleanup(func() {
		ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			c.Close()
		}
		p.mu.Unlock()
	})
	go func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				down.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, down, up)
			p.mu.Unlock()
			go func() {
				defer up.Close()
				defer down.Close()
				buf := make([]byte, 32<<10)
				for {
					n, err := down.Read(buf)
					if err != nil {
						return
					}
					if p.freezeUp.Load() {
						continue
					}
					if _, err := up.Write(buf[:n]); err != nil {
						return
					}
				}
			}()
			go func() {
				defer down.Close()
				defer up.Close()
				buf := make([]byte, 32<<10)
				for {
					n, err := up.Read(buf)
					if err != nil {
						return
					}
					if p.frozen.Load() {
						continue
					}
					if _, err := down.Write(buf[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return p
}

func TestKeepaliveClosesUnresponsiveClient(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *Config) { c.KeepaliveInterval = 250 * time.Millisecond })
	p := newFreezeProxy(t, h.addr)
	c, err := ssh.Dial("tcp", p.ln.Addr().String(), h.clientConfig(h.route.Name, ssh.PublicKeys(h.userKey)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	startWaiting(t, c)
	time.Sleep(4 * h.gw.cfg.KeepaliveInterval)
	if h.rec.nClosed() != 0 {
		t.Fatal("responsive client closed by keepalive")
	}
	p.frozen.Store(true)
	waitFor(t, "keepalive close", func() bool { return h.rec.nClosed() == 1 })
}

func TestMaxChannelsPerSessionCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *Config) { c.MaxChannelsPerSession = 2 })
	c := h.dialKey()
	defer c.Close()

	s1 := startWaiting(t, c)
	s2 := startWaiting(t, c)
	_, err := c.NewSession()
	var oe *ssh.OpenChannelError
	if !errors.As(err, &oe) || oe.Reason != ssh.ResourceShortage {
		t.Fatalf("3rd channel err = %v, want ResourceShortage", err)
	}
	s1.Close()
	s2.Close()
	waitFor(t, "channel slot freed", func() bool {
		s3, err := c.NewSession()
		if err != nil {
			return false
		}
		s3.Close()
		return true
	})
}

func TestHalfClosedChannelTearsDownStalledSession(t *testing.T) {
	t.Parallel()
	// KeepaliveInterval is far longer than ChannelCloseTimeout so the test
	// proves the half-close grace timer closed the session, not keepalive.
	h := newHarness(t, func(c *Config) {
		c.KeepaliveInterval = 30 * time.Second
		c.ChannelCloseTimeout = 100 * time.Millisecond
	})
	p := newFreezeProxy(t, h.addr)
	c, err := ssh.Dial("tcp", p.ln.Addr().String(), h.clientConfig(h.route.Name, ssh.PublicKeys(h.userKey)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("wait-signal"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdoutPipe).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("ready line: %q %v", line, err)
	}
	// Drop client->gateway packets so the client's SSH_MSG_CHANNEL_CLOSE reply
	// never reaches the gateway when the box closes its end.
	p.freezeUp.Store(true)
	close(h.box.unblock)

	waitFor(t, "half-closed session torn down", func() bool { return h.rec.nClosed() == 1 })
}

type badSigSigner struct {
	pub ssh.PublicKey
}

func (s badSigSigner) PublicKey() ssh.PublicKey { return s.pub }
func (s badSigSigner) Sign(_ io.Reader, _ []byte) (*ssh.Signature, error) {
	return &ssh.Signature{Format: s.pub.Type(), Blob: make([]byte, ed25519.SignatureSize)}, nil
}

func TestUnsignedPubkeyQueryCountsAuthFailure(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	_, err := h.dial(h.route.Name, ssh.PublicKeys(badSigSigner{h.userKey.PublicKey()}))
	if err == nil {
		t.Fatal("forged signature accepted")
	}
	waitFor(t, "Failed", func() bool { return h.rec.nFailed() == 1 })
	if fails := h.lim.snapshotFails(); !slices.Equal(fails, []failCall{{policy.AuthFailure, 1}}) {
		t.Fatalf("fails %v, want 1 AuthFailure", fails)
	}
	if f := h.rec.lastFailed(); f.outcome != audit.OutcomeAuthFailed || f.failures != 1 || f.method != "publickey" {
		t.Fatalf("failed %+v", f)
	}
}

func TestRejectedKeyThenLockedPasswordStillCountsIP(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.lim.with(func(l *fakeLimiter) { l.locked[h.route.RequestID] = true })
	if _, err := h.dial(h.route.Name, ssh.PublicKeys(newSigner(t)), ssh.Password(h.password)); err == nil {
		t.Fatal("locked password accepted")
	}
	waitFor(t, "Failed", func() bool { return h.rec.nFailed() == 1 })
	if fails := h.lim.snapshotFails(); !slices.Equal(fails, []failCall{{policy.AuthFailure, 1}}) {
		t.Fatalf("fails %v, want 1 AuthFailure", fails)
	}
}

func TestPolicyDeniedHoldsPreAuthSlotDuringRefusal(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *Config) { c.RefusalTimeout = 5 * time.Second })
	h.lim.with(func(l *fakeLimiter) { l.denySessions = true })
	c := h.dialKey()
	waitFor(t, "policy_denied recorded", func() bool { return h.rec.count(audit.PolicyDenied) == 1 })
	h.lim.mu.Lock()
	releasedDuringRefusal := h.lim.admitRelease
	h.lim.mu.Unlock()
	if releasedDuringRefusal != 0 {
		t.Fatalf("admitRelease = %d while refusal still open, want 0", releasedDuringRefusal)
	}
	c.Close()
	waitFor(t, "pre-auth released on close", func() bool {
		h.lim.mu.Lock()
		defer h.lim.mu.Unlock()
		return h.lim.admitRelease == 1
	})
}

func TestBannedIPStoppedMidHandshake(t *testing.T) {
	t.Parallel()
	gwClient, gwHost, userKey := newSigner(t), newSigner(t), newSigner(t)
	box := newTestBox(t, gwClient.PublicKey())
	pw := newPassword(t)
	route := &routes.Route{
		Name:           "web-ban-01234567",
		RequestID:      "33333333-3333-4333-8333-333333333333",
		OwnerID:        "user-ban",
		Addr:           box.addr(),
		UpstreamUser:   "root",
		AuthorizedKeys: map[string]struct{}{string(userKey.PublicKey().Marshal()): {}},
		PasswordHash:   sha256.Sum256([]byte(pw)),
		HasPassword:    true,
		HostKeys:       []ssh.PublicKey{box.hostKey.PublicKey()},
	}
	table := routes.NewTable()
	table.Set([]*routes.Route{route})

	cfg := policy.DefaultConfig()
	cfg.AuthFailures = 2
	cfg.PasswordFailures = 3
	rec := &fakeRecorder{}
	lim := policy.New(cfg, nil, time.Now)

	gw, err := New(Config{
		HostKeys:  []ssh.Signer{gwHost},
		ClientKey: gwClient,
		NewID:     testID,
	}, table, lim, rec)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- gw.Serve(ln) }()
	t.Cleanup(func() {
		gw.Shutdown()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})

	// Launch two concurrent connections that both pass Admit() and reach auth
	// before any ban exists.
	inAuth := make(chan struct{}, 2)
	proceed := make(chan struct{})
	dialPaused := func(password string) chan error {
		done := make(chan error, 1)
		go func() {
			c, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
				User: route.Name,
				Auth: []ssh.AuthMethod{ssh.PasswordCallback(func() (string, error) {
					inAuth <- struct{}{}
					<-proceed
					return password, nil
				})},
				HostKeyCallback: ssh.FixedHostKey(gwHost.PublicKey()),
				Timeout:         5 * time.Second,
			})
			if c != nil {
				c.Close()
			}
			done <- err
		}()
		return done
	}
	siblingValid := dialPaused(pw)
	siblingWrong := dialPaused(newPassword(t))
	<-inAuth
	<-inAuth

	// Trigger the IP ban via a third connection (2 wrong passwords).
	_, _ = ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
		User: route.Name,
		Auth: []ssh.AuthMethod{ssh.RetryableAuthMethod(ssh.PasswordCallback(func() (string, error) {
			return newPassword(t), nil
		}), 2)},
		HostKeyCallback: ssh.FixedHostKey(gwHost.PublicKey()),
		Timeout:         5 * time.Second,
	})
	close(proceed)

	if err := <-siblingValid; err == nil {
		t.Fatal("already-admitted sibling opened a session after IP was banned")
	}
	if err := <-siblingWrong; err == nil {
		t.Fatal("already-admitted sibling accepted wrong password")
	}
	if box.logins() != 0 {
		t.Fatalf("box logins = %d, want 0", box.logins())
	}
	// The 3rd wrong password from the banned sibling must NOT trigger PasswordLock.
	if lim.PasswordLocked(route.RequestID) {
		t.Fatal("post-ban sibling drove PasswordLock")
	}
}

// TestNoGoroutineLeaks is deliberately not parallel: parallel tests are
// paused while it runs, so the goroutine count is its own.
func TestNoGoroutineLeaks(t *testing.T) {
	before := runtime.NumGoroutine()
	t.Run("work", func(t *testing.T) {
		h := newHarness(t, func(c *Config) { c.RevokeInterval = 50 * time.Millisecond })
		echo := echoServer(t)
		c := h.dialKey()
		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		sess.Stdin = strings.NewReader("x")
		if out, err := sess.Output("cat"); err != nil || string(out) != "x" {
			t.Fatalf("cat %q %v", out, err)
		}
		conn, err := c.Dial("tcp", echo.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		roundTrip(t, conn, "leak?")
		ln, err := c.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		startWaiting(t, c)
		// A failed sign-in, a refused session and a revoked one on top.
		h.dial(h.route.Name, ssh.Password(newPassword(t)))
		r := *h.route
		r.HostKeys = []ssh.PublicKey{newSigner(t).PublicKey()}
		h.table.set(&r)
		c2 := h.dialKey()
		s2, _ := c2.NewSession()
		s2.Run("cat")
		c2.Close()
		h.table.remove(r.Name)
		waitFor(t, "revocation", func() bool { return h.rec.nClosed() == 1 })
		ln.Close()
		conn.Close()
		c.Close()
		// Cleanup shuts the gateway and the box down.
	})
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("goroutines: %d before, %d after\n%s", before, runtime.NumGoroutine(), buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func BenchmarkThroughput(b *testing.B) {
	const total = 64 << 20
	h := newHarness(b, nil)
	c := h.dialKey()
	defer c.Close()
	chunk := make([]byte, 1<<20)
	rand.Read(chunk)
	b.SetBytes(total)
	b.ReportAllocs()
	for b.Loop() {
		sess, err := c.NewSession()
		if err != nil {
			b.Fatal(err)
		}
		stdin, _ := sess.StdinPipe()
		stdout, _ := sess.StdoutPipe()
		if err := sess.Start("cat"); err != nil {
			b.Fatal(err)
		}
		go func() {
			for range total / len(chunk) {
				if _, err := stdin.Write(chunk); err != nil {
					return
				}
			}
			stdin.Close()
		}()
		n, err := io.Copy(io.Discard, stdout)
		if err != nil || n != total {
			b.Fatalf("copied %d: %v", n, err)
		}
		if err := sess.Wait(); err != nil {
			b.Fatal(err)
		}
	}
}
