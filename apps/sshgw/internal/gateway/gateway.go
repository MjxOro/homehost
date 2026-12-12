// Package gateway is the SSH front door: it terminates the client's SSH,
// authenticates the client against the route table, logs in to the box with
// the gateway's own key and relays every channel and request between the two
// connections. Policy (admission, failures, bans, session caps) and tracking
// are delegated to small interfaces so this package owns only the protocol.
package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/sshgw/internal/audit"
	"github.com/MjxOro/homehost/apps/sshgw/internal/policy"
	"github.com/MjxOro/homehost/apps/sshgw/internal/routes"
)

// RouteTable resolves gateway usernames; *routes.Table implements it.
type RouteTable interface {
	Lookup(user string) (*routes.Route, bool)
}

// Limiter is the admission and rate-limit engine; *policy.Limiter
// implements it.
type Limiter interface {
	Admit(ip netip.Addr) (release func(), v policy.Verdict)
	Fail(ip netip.Addr, kind policy.FailureKind, n int) (banned bool)
	PasswordFailure(requestID string) (locked bool)
	PasswordLocked(requestID string) bool
	Banned(ip netip.Addr) bool
	AcquireSession(owner, target string) (release func(), ok bool)
}

// Recorder is the metadata store; *audit.Recorder implements it.
type Recorder interface {
	Opened(s audit.Session, authedAt time.Time, method, fingerprint string)
	Closed(id string, endedAt time.Time, bytesIn, bytesOut int64)
	Failed(s audit.Session, endedAt time.Time, outcome string, authFailures int, method string)
	Count(c audit.Counter, n int)
}

const (
	// Version is announced to clients and to boxes.
	Version = "SSH-2.0-homehost-gateway"
	// Banner is shown before authentication.
	Banner = "homehost SSH gateway: sign-ins are logged (time, IP, box, method) to stop abuse. Session contents are never recorded.\n"

	methodPublicKey = "publickey"
	methodPassword  = "password"

	// Permissions.Extensions keys carrying the successful credential.
	extMethod      = "homehost-method"
	extFingerprint = "homehost-fingerprint"

	keepaliveRequest = "keepalive@openssh.com"
)

// Config tunes the gateway. Zero durations take the spec defaults.
type Config struct {
	// HostKeys are the gateway's own host keys (shared by every connection).
	HostKeys []ssh.Signer
	// ClientKey is the key the gateway logs in to boxes with.
	ClientKey ssh.Signer
	// SourceIP, when valid, is the local address upstream dials bind to.
	SourceIP netip.Addr

	HandshakeTimeout      time.Duration // client and upstream handshakes; 20s
	DialTimeout           time.Duration // upstream TCP connect; 10s
	KeepaliveInterval     time.Duration // both directions; 30s
	KeepaliveMax          int           // consecutive missed replies before closing; 3
	RevokeInterval        time.Duration // route/ban re-check of live sessions; 5s
	RefusalTimeout        time.Duration // how long a refused client may linger; 10s
	MaxChannelsPerSession int           // concurrent channels per session; 64
	ChannelCloseTimeout   time.Duration // grace period for peer's SSH_MSG_CHANNEL_CLOSE; 10s

	// NewID mints session row ids (audit.NewID in production).
	NewID func() string
	// Now is the clock (time.Now in production).
	Now    func() time.Time
	Logger *log.Logger
}

func (c *Config) setDefaults() {
	if c.HandshakeTimeout == 0 {
		c.HandshakeTimeout = 20 * time.Second
	}
	if c.DialTimeout == 0 {
		c.DialTimeout = 10 * time.Second
	}
	if c.KeepaliveInterval == 0 {
		c.KeepaliveInterval = 30 * time.Second
	}
	if c.KeepaliveMax == 0 {
		c.KeepaliveMax = 3
	}
	if c.RevokeInterval == 0 {
		c.RevokeInterval = 5 * time.Second
	}
	if c.RefusalTimeout == 0 {
		c.RefusalTimeout = 10 * time.Second
	}
	if c.MaxChannelsPerSession == 0 {
		c.MaxChannelsPerSession = 64
	}
	if c.ChannelCloseTimeout == 0 {
		c.ChannelCloseTimeout = 10 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logger == nil {
		c.Logger = log.Default()
	}
}

// Gateway serves SSH on any number of listeners.
type Gateway struct {
	cfg        Config
	table      RouteTable
	limiter    Limiter
	rec        Recorder
	base       ssh.ServerConfig
	clientAuth []ssh.AuthMethod

	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	closing   bool
	listeners map[net.Listener]struct{}
	conns     map[net.Conn]struct{}
	sessions  map[*session]struct{}

	handlers sync.WaitGroup // one per accepted connection
	loops    sync.WaitGroup // revocation loop
}

// New validates cfg and starts the revocation loop; call Shutdown to stop.
func New(cfg Config, table RouteTable, limiter Limiter, rec Recorder) (*Gateway, error) {
	if len(cfg.HostKeys) == 0 {
		return nil, errors.New("gateway: no host keys")
	}
	if cfg.ClientKey == nil {
		return nil, errors.New("gateway: no client key")
	}
	if cfg.NewID == nil {
		return nil, errors.New("gateway: no session id source")
	}
	cfg.setDefaults()
	g := &Gateway{
		cfg:        cfg,
		table:      table,
		limiter:    limiter,
		rec:        rec,
		clientAuth: []ssh.AuthMethod{ssh.PublicKeys(cfg.ClientKey)},
		listeners:  map[net.Listener]struct{}{},
		conns:      map[net.Conn]struct{}{},
		sessions:   map[*session]struct{}{},
	}
	g.base = ssh.ServerConfig{
		MaxAuthTries:   6,
		ServerVersion:  Version,
		BannerCallback: func(ssh.ConnMetadata) string { return Banner },
	}
	for _, k := range cfg.HostKeys {
		g.base.AddHostKey(k)
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	g.loops.Add(1)
	go g.revokeLoop()
	return g, nil
}

// Serve accepts connections on ln until Shutdown (returns nil) or a fatal
// accept error.
func (g *Gateway) Serve(ln net.Listener) error {
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		ln.Close()
		return nil
	}
	g.listeners[ln] = struct{}{}
	g.mu.Unlock()

	var backoff time.Duration
	for {
		c, err := ln.Accept()
		if err != nil {
			if g.ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			// Transient (EMFILE, ECONNABORTED): back off instead of spinning.
			backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
			g.cfg.Logger.Printf("sshgw: accept: %v", err)
			select {
			case <-time.After(backoff):
			case <-g.ctx.Done():
				return nil
			}
			continue
		}
		backoff = 0
		g.accept(c)
	}
}

// accept runs admission inline so a flood of banned or excess connections
// never costs a goroutine or a single SSH byte.
func (g *Gateway) accept(c net.Conn) {
	started := g.cfg.Now()
	ap := remoteAddrPort(c)
	ip := ap.Addr().Unmap()
	g.rec.Count(audit.Connections, 1)
	release, v := g.limiter.Admit(ip)
	switch v {
	case policy.Admit:
	case policy.RejectBanned:
		g.rec.Count(audit.RejectedBanned, 1)
		c.Close()
		return
	default:
		g.rec.Count(audit.RejectedBusy, 1)
		c.Close()
		return
	}
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		release()
		c.Close()
		return
	}
	g.conns[c] = struct{}{}
	g.handlers.Add(1)
	g.mu.Unlock()
	go g.handle(c, ip, int(ap.Port()), release, started)
}

func remoteAddrPort(c net.Conn) netip.AddrPort {
	if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return a.AddrPort()
	}
	ap, _ := netip.ParseAddrPort(c.RemoteAddr().String())
	return ap
}

// Shutdown stops accepting, closes every connection (live sessions record
// Closed on their way out) and waits for all handlers and loops to finish.
func (g *Gateway) Shutdown() {
	g.mu.Lock()
	g.closing = true
	g.cancel()
	for ln := range g.listeners {
		ln.Close()
	}
	for c := range g.conns {
		c.Close()
	}
	g.mu.Unlock()
	g.handlers.Wait()
	g.loops.Wait()
}

func (g *Gateway) untrack(c net.Conn) {
	g.mu.Lock()
	delete(g.conns, c)
	g.mu.Unlock()
}

// authState is one connection's view of its authentication attempts. The
// ssh package calls every callback from the connection's handshake
// goroutine, so it needs no locking.
type authState struct {
	g    *Gateway
	conn net.Conn
	ip   netip.Addr

	// target is the first real route the client named; failed connections
	// are recorded against it.
	target        *routes.Route
	userSeen      bool
	user          string
	clientVersion string
	// method is the last credential type tried against a real target.
	method       string
	keyAttempted bool
	keyRejected  bool
	pwFailures   int
	locked       bool
	banned       bool
	// authed is the route the successful credential was checked against.
	authed *routes.Route
}

// errDenied is the only failure the client ever sees: unknown targets and
// wrong credentials are indistinguishable.
var errDenied = errors.New("permission denied")

// checkBanned closes a pre-auth connection immediately if its IP became banned
// (via a sibling connection or operator ban) after Admit.
func (st *authState) checkBanned() bool {
	if !st.g.limiter.Banned(st.ip) {
		return false
	}
	st.banned = true
	st.conn.Close()
	return true
}

func (st *authState) lookup(c ssh.ConnMetadata) (*routes.Route, bool) {
	if !st.userSeen {
		st.userSeen = true
		st.user = c.User()
		st.clientVersion = string(c.ClientVersion())
	} else if c.User() != st.user {
		// Clients never switch usernames mid-handshake; closing prevents
		// probing multiple targets on one connection.
		st.conn.Close()
		return nil, false
	}
	r, ok := st.g.table.Lookup(c.User())
	if ok && st.target == nil {
		st.target = r
	}
	return r, ok
}

func (st *authState) publicKey(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	if st.checkBanned() {
		return nil, errDenied
	}
	// Called once per distinct (user, key), for unsigned queries too: an
	// approval here is not yet proof of possession (see verifiedKey).
	r, ok := st.lookup(c)
	if !ok {
		return nil, errDenied
	}
	st.method = methodPublicKey
	st.keyAttempted = true
	if _, ok := r.AuthorizedKeys[string(key.Marshal())]; !ok {
		st.keyRejected = true
		return nil, errDenied
	}
	return &ssh.Permissions{Extensions: map[string]string{
		extMethod:      methodPublicKey,
		extFingerprint: ssh.FingerprintSHA256(key),
	}}, nil
}

// verifiedKey runs once the client proved possession of a key publicKey
// approved; the route is re-read so a refresh in between is honoured.
func (st *authState) verifiedKey(c ssh.ConnMetadata, key ssh.PublicKey, perms *ssh.Permissions, _ string) (*ssh.Permissions, error) {
	if st.checkBanned() {
		return nil, errDenied
	}
	if !st.userSeen || c.User() != st.user {
		st.conn.Close()
		return nil, errDenied
	}
	r, ok := st.g.table.Lookup(c.User())
	if !ok {
		return nil, errDenied
	}
	if _, ok := r.AuthorizedKeys[string(key.Marshal())]; !ok {
		st.keyRejected = true
		return nil, errDenied
	}
	st.authed = r
	return perms, nil
}

func (st *authState) password(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
	if st.checkBanned() {
		return nil, errDenied
	}
	sum := sha256.Sum256(pw)
	r, ok := st.lookup(c)
	if !ok {
		return nil, errDenied
	}
	st.method = methodPassword
	if r.HasPassword && st.g.limiter.PasswordLocked(r.RequestID) {
		st.locked = true
		return nil, errDenied
	}
	if r.HasPassword && subtle.ConstantTimeCompare(sum[:], r.PasswordHash[:]) == 1 {
		st.authed = r
		return &ssh.Permissions{Extensions: map[string]string{extMethod: methodPassword}}, nil
	}
	st.pwFailures++
	banned := st.g.limiter.Fail(st.ip, policy.AuthFailure, 1)
	if banned || st.g.limiter.Banned(st.ip) {
		// The ban is live (either minted here or by a concurrent sibling):
		// stop serving this connection at once and do not let post-ban
		// siblings drive the box's password lock.
		if banned && r.HasPassword {
			st.g.limiter.PasswordFailure(r.RequestID)
		}
		st.conn.Close()
		return nil, errDenied
	}
	if r.HasPassword {
		st.g.limiter.PasswordFailure(r.RequestID)
	}
	return nil, errDenied
}

// authLog sees every attempt, including "none" and unsupported methods, so a
// client that only names a user still resolves and pins its target.
func (st *authState) authLog(c ssh.ConnMetadata, method string, _ error) {
	if method == "none" || !st.userSeen || c.User() != st.user {
		st.lookup(c)
	}
}

func (g *Gateway) serverConfig(st *authState) *ssh.ServerConfig {
	cfg := g.base
	cfg.PublicKeyCallback = st.publicKey
	cfg.VerifiedPublicKeyCallback = st.verifiedKey
	cfg.PasswordCallback = st.password
	cfg.AuthLogCallback = st.authLog
	return &cfg
}

func (g *Gateway) handle(c net.Conn, ip netip.Addr, port int, release func(), started time.Time) {
	defer g.handlers.Done()
	defer g.untrack(c)
	defer c.Close()

	released := false
	freePreAuth := func() {
		if !released {
			released = true
			release()
		}
	}
	defer freePreAuth()

	st := &authState{g: g, conn: c, ip: ip}
	sconn, chans, reqs, err := g.handshake(c, st)
	if err != nil {
		freePreAuth()
		g.authFailed(st, port, started)
		return
	}
	defer sconn.Close()
	if g.limiter.Banned(ip) {
		freePreAuth()
		g.rec.Count(audit.RejectedBanned, 1)
		return
	}
	authedAt := g.cfg.Now()
	r := st.authed
	method := sconn.Permissions.Extensions[extMethod]
	sess := audit.Session{
		ID:            g.cfg.NewID(),
		StartedAt:     started,
		ClientIP:      ip,
		ClientPort:    port,
		Target:        r.Name,
		RequestID:     r.RequestID,
		UserID:        r.OwnerID,
		ClientVersion: string(sconn.ClientVersion()),
	}

	owner := r.OwnerID
	if owner == "" {
		owner = r.Name
	}
	releaseSession, ok := g.limiter.AcquireSession(owner, r.Name)
	if !ok {
		// Keep the pre-auth slot until refuse finishes so a capped client
		// cannot pile up unbounded lingering refused connections.
		g.rec.Failed(sess, g.cfg.Now(), audit.OutcomePolicyDenied, 0, method)
		g.rec.Count(audit.PolicyDenied, 1)
		g.refuse(sconn, chans, reqs, "too many open sessions for this box or account")
		return
	}
	freePreAuth()
	defer releaseSession()

	up, upChans, upReqs, err := g.dial(r)
	if err != nil {
		g.cfg.Logger.Printf("sshgw: upstream %s: %v", r.Name, err)
		g.rec.Failed(sess, g.cfg.Now(), audit.OutcomeUpstreamFailed, 0, method)
		g.rec.Count(audit.UpstreamFailed, 1)
		g.refuse(sconn, chans, reqs, "the box is not reachable right now")
		return
	}
	if g.limiter.Banned(ip) {
		up.Close()
		drain(upChans, upReqs)
		g.rec.Count(audit.RejectedBanned, 1)
		return
	}
	g.rec.Opened(sess, authedAt, method, sconn.Permissions.Extensions[extFingerprint])
	g.rec.Count(audit.SessionsOpened, 1)

	s := newSession(g, r, ip, sconn, chans, reqs, up, upChans, upReqs)
	registered := g.register(s)
	if !registered {
		// Shutdown began while dialing: end the session as soon as it starts.
		s.close()
	}
	s.run()
	if registered {
		g.unregister(s)
	}
	g.rec.Closed(sess.ID, g.cfg.Now(), s.bytesIn.Load(), s.bytesOut.Load())
}

func (g *Gateway) handshake(c net.Conn, st *authState) (*ssh.ServerConn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
	if err := c.SetDeadline(time.Now().Add(g.cfg.HandshakeTimeout)); err != nil {
		return nil, nil, nil, err
	}
	sconn, chans, reqs, err := ssh.NewServerConn(c, g.serverConfig(st))
	if err != nil {
		return nil, nil, nil, err
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		sconn.Close()
		drain(chans, reqs)
		return nil, nil, nil, err
	}
	return sconn, chans, reqs, nil
}

// drain empties a closed connection's queues: its read loop blocks on a
// full queue and would otherwise never exit.
func drain(chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request) {
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		nc.Reject(ssh.ConnectionFailed, "")
	}
}

// authFailed does the per-connection failure accounting of a handshake that
// did not end in an authenticated connection.
func (g *Gateway) authFailed(st *authState, port int, started time.Time) {
	t := st.target
	session := func() audit.Session {
		return audit.Session{
			ID:            g.cfg.NewID(),
			StartedAt:     started,
			ClientIP:      st.ip,
			ClientPort:    port,
			Target:        t.Name,
			RequestID:     t.RequestID,
			UserID:        t.OwnerID,
			ClientVersion: st.clientVersion,
		}
	}
	keyFailed := st.keyRejected || (st.keyAttempted && st.authed == nil)
	failures := st.pwFailures
	if keyFailed {
		failures++
	}
	if st.authed != nil {
		// The credential was accepted but the connection died before the
		// session started: a transport failure, not a guess.
		t = st.authed
		g.rec.Failed(session(), g.cfg.Now(), audit.OutcomeAuthFailed, failures, st.method)
		g.rec.Count(audit.HandshakeFailed, 1)
		return
	}
	if st.banned && failures == 0 {
		// Cut off mid-handshake by a ban that landed after Admit.
		g.rec.Count(audit.RejectedBanned, 1)
		return
	}
	if t == nil {
		g.limiter.Fail(st.ip, policy.ScanFailure, 1)
		if st.userSeen {
			g.rec.Count(audit.UnknownTarget, 1)
		} else {
			g.rec.Count(audit.HandshakeFailed, 1)
		}
		return
	}
	switch {
	case st.method == "":
		g.limiter.Fail(st.ip, policy.ScanFailure, 1)
	case keyFailed && st.pwFailures == 0:
		// Agents offer every key they hold: a key-only failure (including
		// a pubkey query whose signature never verified) counts once.
		g.limiter.Fail(st.ip, policy.AuthFailure, 1)
	}
	outcome, counter := audit.OutcomeAuthFailed, audit.AuthFailed
	if st.locked {
		outcome, counter = audit.OutcomeRateLimited, audit.RateLimited
	}
	g.rec.Failed(session(), g.cfg.Now(), outcome, failures, st.method)
	g.rec.Count(counter, 1)
}

func (g *Gateway) register(s *session) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closing {
		return false
	}
	g.sessions[s] = struct{}{}
	return true
}

func (g *Gateway) unregister(s *session) {
	g.mu.Lock()
	delete(g.sessions, s)
	g.mu.Unlock()
}

// revokeLoop closes live sessions whose route went away or changed (box
// stopped, owner suspended, rebuilt) or whose client IP got banned.
func (g *Gateway) revokeLoop() {
	defer g.loops.Done()
	t := time.NewTicker(g.cfg.RevokeInterval)
	defer t.Stop()
	var live []*session
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-t.C:
		}
		g.mu.Lock()
		live = live[:0]
		for s := range g.sessions {
			live = append(live, s)
		}
		g.mu.Unlock()
		for _, s := range live {
			if g.revoked(s) {
				s.close()
			}
		}
		clear(live)
	}
}

func (g *Gateway) revoked(s *session) bool {
	r, ok := g.table.Lookup(s.route.Name)
	if !ok || r.RequestID != s.route.RequestID || r.Addr != s.route.Addr || r.OwnerID != s.route.OwnerID {
		return true
	}
	return g.limiter.Banned(s.ip)
}
