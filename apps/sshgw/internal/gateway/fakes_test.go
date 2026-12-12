package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/sshgw/internal/audit"
	"github.com/MjxOro/homehost/apps/sshgw/internal/policy"
	"github.com/MjxOro/homehost/apps/sshgw/internal/routes"
)

func newSigner(t testing.TB) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newPassword(t testing.TB) string {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type fakeTable struct {
	mu     sync.Mutex
	routes map[string]*routes.Route
}

func (f *fakeTable) Lookup(user string) (*routes.Route, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.routes[user]
	return r, ok
}

func (f *fakeTable) set(r *routes.Route) {
	f.mu.Lock()
	f.routes[r.Name] = r
	f.mu.Unlock()
}

func (f *fakeTable) remove(name string) {
	f.mu.Lock()
	delete(f.routes, name)
	f.mu.Unlock()
}

type failCall struct {
	kind policy.FailureKind
	n    int
}

type fakeLimiter struct {
	mu           sync.Mutex
	verdict      policy.Verdict
	banned       bool
	locked       map[string]bool
	denySessions bool
	fails        []failCall
	pwFailures   map[string]int
	admits       int
	admitRelease int
	sessions     int
	sessRelease  int
}

func newFakeLimiter() *fakeLimiter {
	return &fakeLimiter{locked: map[string]bool{}, pwFailures: map[string]int{}}
}

func (l *fakeLimiter) Admit(netip.Addr) (func(), policy.Verdict) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.verdict != policy.Admit {
		return nil, l.verdict
	}
	l.admits++
	return func() {
		l.mu.Lock()
		l.admitRelease++
		l.mu.Unlock()
	}, policy.Admit
}

func (l *fakeLimiter) Fail(_ netip.Addr, kind policy.FailureKind, n int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails = append(l.fails, failCall{kind, n})
	return false
}

func (l *fakeLimiter) PasswordFailure(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pwFailures[id]++
	return false
}

func (l *fakeLimiter) PasswordLocked(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.locked[id]
}

func (l *fakeLimiter) Banned(netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.banned
}

func (l *fakeLimiter) AcquireSession(_, _ string) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.denySessions {
		return nil, false
	}
	l.sessions++
	return func() {
		l.mu.Lock()
		l.sessRelease++
		l.mu.Unlock()
	}, true
}

func (l *fakeLimiter) with(f func(*fakeLimiter)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f(l)
}

func (l *fakeLimiter) snapshotFails() []failCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]failCall(nil), l.fails...)
}

type openedEvent struct {
	s                   audit.Session
	method, fingerprint string
}

type closedEvent struct {
	id                string
	bytesIn, bytesOut int64
}

type failedEvent struct {
	s        audit.Session
	outcome  string
	failures int
	method   string
}

type fakeRecorder struct {
	mu     sync.Mutex
	opened []openedEvent
	closed []closedEvent
	failed []failedEvent
	counts [16]atomic.Int64
}

func (r *fakeRecorder) Opened(s audit.Session, _ time.Time, method, fp string) {
	r.mu.Lock()
	r.opened = append(r.opened, openedEvent{s, method, fp})
	r.mu.Unlock()
}

func (r *fakeRecorder) Closed(id string, _ time.Time, in, out int64) {
	r.mu.Lock()
	r.closed = append(r.closed, closedEvent{id, in, out})
	r.mu.Unlock()
}

func (r *fakeRecorder) Failed(s audit.Session, _ time.Time, outcome string, failures int, method string) {
	r.mu.Lock()
	r.failed = append(r.failed, failedEvent{s, outcome, failures, method})
	r.mu.Unlock()
}

func (r *fakeRecorder) Count(c audit.Counter, n int) { r.counts[c].Add(int64(n)) }

func (r *fakeRecorder) count(c audit.Counter) int64 { return r.counts[c].Load() }

func (r *fakeRecorder) nClosed() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.closed)
}

func (r *fakeRecorder) nFailed() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.failed)
}

func (r *fakeRecorder) lastFailed() failedEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed[len(r.failed)-1]
}

func (r *fakeRecorder) lastOpened() openedEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opened[len(r.opened)-1]
}

func (r *fakeRecorder) lastClosed() closedEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed[len(r.closed)-1]
}

// harness is a gateway on loopback in front of one test box.
type harness struct {
	t         testing.TB
	gw        *Gateway
	clientKey ssh.Signer
	addr      string
	hostKey   ssh.PublicKey
	table     *fakeTable
	lim       *fakeLimiter
	rec       *fakeRecorder
	box       *testBox
	route     *routes.Route
	userKey   ssh.Signer
	password  string
}

var idSeq atomic.Int64

func testID() string {
	return fmt.Sprintf("00000000-0000-7000-8000-%012d", idSeq.Add(1))
}

func newHarness(t testing.TB, tune func(*Config)) *harness {
	t.Helper()
	gwClient := newSigner(t)
	gwHost := newSigner(t)
	h := &harness{
		t:         t,
		clientKey: gwClient,
		hostKey:   gwHost.PublicKey(),
		table:     &fakeTable{routes: map[string]*routes.Route{}},
		lim:       newFakeLimiter(),
		rec:       &fakeRecorder{},
		box:       newTestBox(t, gwClient.PublicKey()),
		userKey:   newSigner(t),
		password:  newPassword(t),
	}
	h.route = &routes.Route{
		Name:           "web-test-01234567",
		RequestID:      "11111111-1111-4111-8111-111111111111",
		OwnerID:        "user-1",
		Addr:           h.box.addr(),
		UpstreamUser:   "root",
		AuthorizedKeys: map[string]struct{}{string(h.userKey.PublicKey().Marshal()): {}},
		PasswordHash:   sha256.Sum256([]byte(h.password)),
		HasPassword:    true,
		HostKeys:       []ssh.PublicKey{h.box.hostKey.PublicKey()},
	}
	h.table.set(h.route)
	cfg := Config{
		HostKeys:  []ssh.Signer{gwHost},
		ClientKey: gwClient,
		// Long enough that a loaded -race run never misses three in a row.
		KeepaliveInterval: time.Second,
		RefusalTimeout:    5 * time.Second,
		NewID:             testID,
	}
	if tune != nil {
		tune(&cfg)
	}
	gw, err := New(cfg, h.table, h.lim, h.rec)
	if err != nil {
		t.Fatal(err)
	}
	h.gw = gw
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = ln.Addr().String()
	served := make(chan error, 1)
	go func() { served <- gw.Serve(ln) }()
	t.Cleanup(func() {
		gw.Shutdown()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return h
}

func (h *harness) clientConfig(user string, auth ...ssh.AuthMethod) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: ssh.FixedHostKey(h.hostKey),
		Timeout:         5 * time.Second,
	}
}

func (h *harness) dial(user string, auth ...ssh.AuthMethod) (*ssh.Client, error) {
	return ssh.Dial("tcp", h.addr, h.clientConfig(user, auth...))
}

func (h *harness) dialKey() *ssh.Client {
	h.t.Helper()
	c, err := h.dial(h.route.Name, ssh.PublicKeys(h.userKey))
	if err != nil {
		h.t.Fatalf("dial: %v", err)
	}
	return c
}
