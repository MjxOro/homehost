// Package policy is the gateway's in-memory admission, rate-limit and ban
// engine. Every check is O(1) on the connection path; persistence goes
// through BanStore asynchronously.
package policy

import (
	"container/heap"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// Config holds the limits; DefaultConfig documents the defaults.
type Config struct {
	// Window is the sliding window every failure counter uses.
	Window time.Duration
	// AuthFailures per IP prefix within Window bans the prefix (failed
	// credentials against real targets).
	AuthFailures int
	// ScanFailures per IP prefix within Window bans the prefix (handshake
	// failures, unknown targets, connections that never authenticate).
	ScanFailures int
	// BanBase is the first ban's length; each further strike within
	// StrikeMemory multiplies it by 4, capped at BanMax.
	BanBase      time.Duration
	BanMax       time.Duration
	StrikeMemory time.Duration
	// PasswordFailures against one box within Window, from any IPs, locks
	// password sign-in to that box for PasswordLock (keys keep working).
	PasswordFailures int
	PasswordLock     time.Duration
	// Unauthenticated connections in flight, per IP prefix and in total.
	MaxPreAuthPerIP int
	MaxPreAuth      int
	// Authenticated sessions per owner (or static route) and per target.
	MaxSessionsPerOwner  int
	MaxSessionsPerTarget int
	// MaxTracked bounds the number of IP prefixes held in memory.
	MaxTracked int
}

// DefaultConfig: 10 failed sign-ins or 30 scan failures per 10 minutes ban
// for 15m, 1h, 4h, 16h, 64h, then 7d; 30 password failures per box per 10
// minutes lock passwords for 15m; 8/1024 pre-auth connections; 32 sessions
// per owner, 16 per box; 200k tracked prefixes.
func DefaultConfig() Config {
	return Config{
		Window:               10 * time.Minute,
		AuthFailures:         10,
		ScanFailures:         30,
		BanBase:              15 * time.Minute,
		BanMax:               7 * 24 * time.Hour,
		StrikeMemory:         30 * 24 * time.Hour,
		PasswordFailures:     30,
		PasswordLock:         15 * time.Minute,
		MaxPreAuthPerIP:      8,
		MaxPreAuth:           1024,
		MaxSessionsPerOwner:  32,
		MaxSessionsPerTarget: 16,
		MaxTracked:           200000,
	}
}

func (c Config) validate() error {
	for name, d := range map[string]time.Duration{
		"Window": c.Window, "BanBase": c.BanBase, "BanMax": c.BanMax,
		"StrikeMemory": c.StrikeMemory, "PasswordLock": c.PasswordLock,
	} {
		if d <= 0 {
			return fmt.Errorf("policy: %s must be positive", name)
		}
	}
	for name, n := range map[string]int{
		"AuthFailures": c.AuthFailures, "ScanFailures": c.ScanFailures,
		"PasswordFailures": c.PasswordFailures, "MaxPreAuthPerIP": c.MaxPreAuthPerIP,
		"MaxPreAuth": c.MaxPreAuth, "MaxSessionsPerOwner": c.MaxSessionsPerOwner,
		"MaxSessionsPerTarget": c.MaxSessionsPerTarget, "MaxTracked": c.MaxTracked,
	} {
		if n <= 0 {
			return fmt.Errorf("policy: %s must be positive", name)
		}
	}
	if c.BanMax < c.BanBase {
		return errors.New("policy: BanMax must be >= BanBase")
	}
	return nil
}

// Scope values match ssh_gateway_bans.scope.
const (
	ScopeIP       = "ip"
	ScopePassword = "password"
)

// Ban mirrors one ssh_gateway_bans row. ID is 0 until persisted.
type Ban struct {
	ID        int64
	Scope     string
	Prefix    netip.Prefix // ScopeIP
	RequestID string       // ScopePassword
	Reason    string
	Failures  int
	Strike    int
	CreatedBy string // "gateway" or an operator's users.id
	CreatedAt time.Time
	ExpiresAt time.Time
}

// CreatedByGateway is Ban.CreatedBy for bans the limiter creates.
const CreatedByGateway = "gateway"

// BanStore persists bans the limiter creates; must not block.
type BanStore interface {
	PersistBan(b Ban)
}

// Verdict is Admit's answer for a new TCP connection.
type Verdict int

const (
	Admit Verdict = iota
	RejectBanned
	RejectBusy
)

// FailureKind classifies what Fail counts.
type FailureKind int

const (
	// AuthFailure: a rejected credential against a real target.
	AuthFailure FailureKind = iota
	// ScanFailure: handshake failure, unknown target, or no credential.
	ScanFailure
)

// Prefix is the ban unit of an address: IPv4 (and IPv4-mapped IPv6) /32,
// IPv6 /64. The zero Addr maps to the zero Prefix.
func Prefix(ip netip.Addr) netip.Prefix {
	ip = ip.Unmap()
	switch {
	case ip.Is4():
		return netip.PrefixFrom(ip, 32)
	case ip.Is6():
		p, _ := ip.WithZone("").Prefix(64)
		return p
	}
	return netip.Prefix{}
}

// isUnit reports whether p is exactly the ban unit of its address.
func isUnit(p netip.Prefix) bool {
	return p.IsValid() && Prefix(p.Addr()) == p
}

// normalizePrefix maps IPv4-mapped IPv6 CIDRs to IPv4 and masks host bits.
func normalizePrefix(p netip.Prefix) netip.Prefix {
	if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
		p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
	}
	return p.Masked()
}

const (
	// numBuckets fixed time buckets make up one sliding Window.
	numBuckets = 10
	// localBanGrace keeps a ban this limiter created while its row may
	// not be visible to SyncBans yet.
	localBanGrace = 2 * time.Minute
	// maxStrikes bounds a prefix's strike history; escalation saturates
	// long before (strike 6 with the defaults).
	maxStrikes = 16
	maxShards  = 64
)

// window counts events in a ring of numBuckets buckets of
// Window/numBuckets each, ending at epoch last, so the sum covers the last
// Window to within one bucket in constant memory (48 bytes).
type window struct {
	last   int64
	counts [numBuckets]uint32
}

func (w *window) add(epoch int64, n int) {
	if gap := epoch - w.last; gap >= numBuckets {
		clear(w.counts[:])
		w.last = epoch
	} else if gap > 0 {
		for e := w.last + 1; e <= epoch; e++ {
			w.counts[uint64(e)%numBuckets] = 0
		}
		w.last = epoch
	}
	// A clock stepped backwards counts into the newest bucket.
	i := uint64(w.last) % numBuckets
	w.counts[i] = satAdd(w.counts[i], n)
}

func satAdd(c uint32, n int) uint32 {
	if s := uint64(c) + uint64(n); s < 1<<32 {
		return uint32(s)
	}
	return 1<<32 - 1
}

func (w *window) sum(epoch int64) int {
	total := 0
	for e := max(w.last, epoch) - numBuckets + 1; e <= w.last; e++ {
		total += int(w.counts[uint64(e)%numBuckets])
	}
	return total
}

func (w *window) reset() { *w = window{} }

// entry is one tracked IP prefix, linked into its shard's recency list.
type entry struct {
	prefix     netip.Prefix
	auth, scan window
	preAuth    int
	prev, next *entry
}

// banState is an active ban. local marks bans this limiter created that
// SyncBans has not seen in the database yet; persistedGen is the recorder
// flush generation that committed the row (0 while still in flight).
// heapIdx is the position in shard.gwBans, -1 when the ban is not in it.
type banState struct {
	Ban
	local        bool
	persistedGen uint64
	heapIdx      int
}

// banHeap orders gateway-created unit bans by expiry, soonest first, so a
// full shard evicts the ban that would end first. Operator bans are never
// in it.
type banHeap []*banState

func (h banHeap) Len() int           { return len(h) }
func (h banHeap) Less(i, j int) bool { return h[i].ExpiresAt.Before(h[j].ExpiresAt) }
func (h banHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}
func (h *banHeap) Push(x any) {
	b := x.(*banState)
	b.heapIdx = len(*h)
	*h = append(*h, b)
}
func (h *banHeap) Pop() any {
	old := *h
	b := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	b.heapIdx = -1
	return b
}

// strikeRec is one prefix's strike history (ban times, unix nanoseconds,
// ascending), linked into its shard's list by latest strike.
type strikeRec struct {
	prefix     netip.Prefix
	hist       []int64
	prev, next *strikeRec
}

type shard struct {
	mu      sync.Mutex
	entries map[netip.Prefix]*entry
	// head is the most recently touched entry, tail the least.
	head, tail *entry
	bans       map[netip.Prefix]*banState
	gwBans     banHeap
	strikes    map[netip.Prefix]*strikeRec
	// sHead has the latest strike, sTail the oldest last strike.
	sHead, sTail *strikeRec
	_            [64]byte // keep neighbouring shard locks off one cache line
}

// setBan installs b as p's unit ban. Gateway-created bans count against
// limit per shard; past it the soonest-expiring one goes. Caller holds
// s.mu.
func (s *shard) setBan(p netip.Prefix, b *banState, limit int) {
	s.dropBan(p)
	b.heapIdx = -1
	s.bans[p] = b
	if b.CreatedBy != CreatedByGateway {
		return
	}
	heap.Push(&s.gwBans, b)
	if len(s.gwBans) > limit {
		delete(s.bans, heap.Pop(&s.gwBans).(*banState).Prefix)
	}
}

// dropBan removes p's unit ban, if any. Caller holds s.mu.
func (s *shard) dropBan(p netip.Prefix) {
	b, ok := s.bans[p]
	if !ok {
		return
	}
	delete(s.bans, p)
	if b.heapIdx >= 0 {
		heap.Remove(&s.gwBans, b.heapIdx)
	}
}

func (s *shard) unlinkStrike(r *strikeRec) {
	if r.prev != nil {
		r.prev.next = r.next
	} else {
		s.sHead = r.next
	}
	if r.next != nil {
		r.next.prev = r.prev
	} else {
		s.sTail = r.prev
	}
	r.prev, r.next = nil, nil
}

func (s *shard) dropStrikes(r *strikeRec) {
	s.unlinkStrike(r)
	delete(s.strikes, r.prefix)
}

// Limiter is safe for concurrent use.
type Limiter struct {
	cfg      Config
	store    BanStore
	now      func() time.Time
	bucket   time.Duration
	seed     [2]uint64
	shards   []shard
	mask     uint64
	perShard int
	// preAuth is written by every Admit and release; padded so the
	// read-mostly fields around it stay in shared cache lines.
	_       [64]byte
	preAuth atomic.Int64
	_       [56]byte

	// wide holds operator IP bans that are not one ban unit (e.g. a /48 or
	// a /16); checked linearly, copy-on-write.
	wide atomic.Pointer[[]*banState]

	pwMu    sync.Mutex
	pwFails map[string]*window
	pwLocks map[string]*banState

	sessMu   sync.Mutex
	byOwner  map[string]int
	byTarget map[string]int
}

// New builds a limiter; now is the clock (time.Now in production). It
// panics on a non-positive limit.
func New(cfg Config, store BanStore, now func() time.Time) *Limiter {
	if err := cfg.validate(); err != nil {
		panic(err)
	}
	// A power-of-two shard count no larger than MaxTracked, so the
	// per-shard bound keeps the total within MaxTracked.
	n := maxShards
	if cfg.MaxTracked < n {
		n = 1 << (bits.Len(uint(cfg.MaxTracked)) - 1)
	}
	l := &Limiter{
		cfg:      cfg,
		store:    store,
		now:      now,
		bucket:   max(cfg.Window/numBuckets, 1),
		shards:   make([]shard, n),
		mask:     uint64(n - 1),
		perShard: cfg.MaxTracked / n,
		pwFails:  map[string]*window{},
		pwLocks:  map[string]*banState{},
		byOwner:  map[string]int{},
		byTarget: map[string]int{},
	}
	var seed [16]byte
	_, _ = rand.Read(seed[:]) // crypto/rand.Read never fails
	l.seed = [2]uint64{binary.LittleEndian.Uint64(seed[:8]), binary.LittleEndian.Uint64(seed[8:])}
	for i := range l.shards {
		s := &l.shards[i]
		s.entries = map[netip.Prefix]*entry{}
		s.bans = map[netip.Prefix]*banState{}
		s.strikes = map[netip.Prefix]*strikeRec{}
	}
	l.wide.Store(&[]*banState{})
	return l
}

// shardOf picks a shard by a keyed hash so clients cannot aim at one.
func (l *Limiter) shardOf(p netip.Prefix) *shard {
	a := p.Addr().As16()
	h := binary.LittleEndian.Uint64(a[:8]) ^ l.seed[0] ^ bits.RotateLeft64(binary.LittleEndian.Uint64(a[8:])^l.seed[1], 31)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &l.shards[h&l.mask]
}

func (l *Limiter) epoch(t time.Time) int64 { return t.UnixNano() / int64(l.bucket) }

// touch returns p's entry, creating it (and evicting the least recently
// touched idle entry when the shard is full), and marks it most recent.
// Caller holds s.mu.
func (l *Limiter) touch(s *shard, p netip.Prefix) *entry {
	if e, ok := s.entries[p]; ok {
		s.moveFront(e)
		return e
	}
	if len(s.entries) >= l.perShard {
		// Entries with connections in flight hold release closures and are
		// never evicted; at most MaxPreAuth of them exist.
		for e := s.tail; e != nil; e = e.prev {
			if e.preAuth == 0 {
				s.remove(e)
				break
			}
		}
	}
	e := &entry{prefix: p}
	s.entries[p] = e
	s.pushFront(e)
	return e
}

func (s *shard) pushFront(e *entry) {
	e.prev, e.next = nil, s.head
	if s.head != nil {
		s.head.prev = e
	}
	s.head = e
	if s.tail == nil {
		s.tail = e
	}
}

func (s *shard) unlink(e *entry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev, e.next = nil, nil
}

func (s *shard) moveFront(e *entry) {
	if s.head == e {
		return
	}
	s.unlink(e)
	s.pushFront(e)
}

func (s *shard) remove(e *entry) {
	s.unlink(e)
	delete(s.entries, e.prefix)
}

// bannedLocked reports an active unit ban for p, dropping an expired one.
// Caller holds s.mu.
func (s *shard) bannedLocked(p netip.Prefix, now time.Time) bool {
	b, ok := s.bans[p]
	if !ok {
		return false
	}
	if now.Before(b.ExpiresAt) {
		return true
	}
	s.dropBan(p)
	return false
}

func (l *Limiter) wideBanned(ip netip.Addr, now time.Time) bool {
	for _, b := range *l.wide.Load() {
		if b.Prefix.Contains(ip) && now.Before(b.ExpiresAt) {
			return true
		}
	}
	return false
}

// Admit is called on accept, before any SSH bytes. release must be called
// exactly once when the connection authenticates or closes, whichever
// comes first; it is nil unless the verdict is Admit. Extra calls are
// no-ops.
func (l *Limiter) Admit(ip netip.Addr) (release func(), v Verdict) {
	ip = ip.Unmap()
	now := l.now()
	if l.wideBanned(ip, now) {
		return nil, RejectBanned
	}
	p := Prefix(ip)
	s := l.shardOf(p)
	s.mu.Lock()
	if s.bannedLocked(p, now) {
		s.mu.Unlock()
		return nil, RejectBanned
	}
	e := l.touch(s, p)
	if e.preAuth >= l.cfg.MaxPreAuthPerIP {
		s.mu.Unlock()
		return nil, RejectBusy
	}
	if l.preAuth.Add(1) > int64(l.cfg.MaxPreAuth) {
		l.preAuth.Add(-1)
		s.mu.Unlock()
		return nil, RejectBusy
	}
	e.preAuth++
	s.mu.Unlock()
	var done atomic.Bool
	return func() {
		if done.Swap(true) {
			return
		}
		s.mu.Lock()
		e.preAuth--
		s.mu.Unlock()
		l.preAuth.Add(-1)
	}, Admit
}

// Fail adds n failures of kind for ip's prefix and reports whether that
// created a ban. Failures from an already banned prefix are not counted.
func (l *Limiter) Fail(ip netip.Addr, kind FailureKind, n int) (banned bool) {
	if n <= 0 {
		return false
	}
	ip = ip.Unmap()
	now := l.now()
	p := Prefix(ip)
	s := l.shardOf(p)
	s.mu.Lock()
	if s.bannedLocked(p, now) {
		s.mu.Unlock()
		return false
	}
	e := l.touch(s, p)
	ep := l.epoch(now)
	var w *window
	var limit int
	var reason string
	switch kind {
	case AuthFailure:
		w, limit, reason = &e.auth, l.cfg.AuthFailures, "repeated failed sign-ins"
	default:
		w, limit, reason = &e.scan, l.cfg.ScanFailures, "repeated failed or unauthenticated connections"
	}
	w.add(ep, n)
	count := w.sum(ep)
	if count < limit {
		s.mu.Unlock()
		return false
	}
	// Counting restarts after the ban, so a returning client gets the full
	// allowance before its next (longer) ban.
	e.auth.reset()
	e.scan.reset()
	// Ban times are minted at the database's precision so SyncBans
	// recognizes this ban when the database echoes it.
	created := now.Truncate(time.Microsecond)
	strike := l.addStrikes(s, p, created, 1)
	b := Ban{
		Scope:     ScopeIP,
		Prefix:    p,
		Reason:    reason,
		Failures:  count,
		Strike:    strike,
		CreatedBy: CreatedByGateway,
		CreatedAt: created,
		ExpiresAt: created.Add(l.banLength(strike)),
	}
	s.setBan(p, &banState{Ban: b, local: true}, l.perShard)
	s.mu.Unlock()
	if l.store != nil {
		l.store.PersistBan(b)
	}
	return true
}

// addStrikes records n strikes at now for p and returns the number within
// StrikeMemory (1 for a first ban). A shard tracks at most perShard
// prefixes; past that the one with the oldest last strike is forgotten.
// Caller holds s.mu.
func (l *Limiter) addStrikes(s *shard, p netip.Prefix, now time.Time, n int) int {
	r := s.strikes[p]
	if r == nil {
		if len(s.strikes) >= l.perShard && s.sTail != nil {
			s.dropStrikes(s.sTail)
		}
		r = &strikeRec{prefix: p}
		s.strikes[p] = r
	} else {
		s.unlinkStrike(r)
	}
	r.next = s.sHead
	if s.sHead != nil {
		s.sHead.prev = r
	}
	s.sHead = r
	if s.sTail == nil {
		s.sTail = r
	}
	hist := pruneStrikes(r.hist, now.Add(-l.cfg.StrikeMemory).UnixNano())
	for range min(n, maxStrikes) {
		hist = append(hist, now.UnixNano())
	}
	if extra := len(hist) - maxStrikes; extra > 0 {
		hist = hist[:copy(hist, hist[extra:])]
	}
	r.hist = hist
	return len(hist)
}

// pruneStrikes drops strikes at or before cutoff, in place.
func pruneStrikes(hist []int64, cutoff int64) []int64 {
	i := 0
	for i < len(hist) && hist[i] <= cutoff {
		i++
	}
	return hist[:copy(hist, hist[i:])]
}

// banLength is BanBase * 4^(strike-1), capped at BanMax.
func (l *Limiter) banLength(strike int) time.Duration {
	d := l.cfg.BanBase
	for i := 1; i < strike; i++ {
		if d >= l.cfg.BanMax/4 {
			return l.cfg.BanMax
		}
		d *= 4
	}
	return min(d, l.cfg.BanMax)
}

// PasswordFailure counts one wrong password against a box and reports
// whether that locked the box's password sign-in.
func (l *Limiter) PasswordFailure(requestID string) (locked bool) {
	now := l.now()
	ep := l.epoch(now)
	l.pwMu.Lock()
	if l.pwLockedLocked(requestID, now) {
		l.pwMu.Unlock()
		return false
	}
	w := l.pwFails[requestID]
	if w == nil {
		w = &window{}
		l.pwFails[requestID] = w
	}
	w.add(ep, 1)
	count := w.sum(ep)
	if count < l.cfg.PasswordFailures {
		l.pwMu.Unlock()
		return false
	}
	delete(l.pwFails, requestID)
	created := now.Truncate(time.Microsecond) // see Fail
	b := Ban{
		Scope:     ScopePassword,
		RequestID: requestID,
		Reason:    "repeated wrong passwords",
		Failures:  count,
		Strike:    1,
		CreatedBy: CreatedByGateway,
		CreatedAt: created,
		ExpiresAt: created.Add(l.cfg.PasswordLock),
	}
	l.pwLocks[requestID] = &banState{Ban: b, local: true}
	l.pwMu.Unlock()
	if l.store != nil {
		l.store.PersistBan(b)
	}
	return true
}

// pwLockedLocked reports an active lock, dropping an expired one. Caller
// holds l.pwMu.
func (l *Limiter) pwLockedLocked(requestID string, now time.Time) bool {
	b, ok := l.pwLocks[requestID]
	if !ok {
		return false
	}
	if now.Before(b.ExpiresAt) {
		return true
	}
	delete(l.pwLocks, requestID)
	return false
}

// PasswordLocked reports whether password sign-in to the box is locked.
func (l *Limiter) PasswordLocked(requestID string) bool {
	now := l.now()
	l.pwMu.Lock()
	defer l.pwMu.Unlock()
	return l.pwLockedLocked(requestID, now)
}

// Banned reports whether ip's prefix is banned now.
func (l *Limiter) Banned(ip netip.Addr) bool {
	ip = ip.Unmap()
	now := l.now()
	if l.wideBanned(ip, now) {
		return true
	}
	p := Prefix(ip)
	s := l.shardOf(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bannedLocked(p, now)
}

// AcquireSession reserves one authenticated session for owner (the box
// owner's users.id, or the static route name) on target. release must be
// called exactly once; extra calls are no-ops.
func (l *Limiter) AcquireSession(owner, target string) (release func(), ok bool) {
	l.sessMu.Lock()
	if l.byOwner[owner] >= l.cfg.MaxSessionsPerOwner || l.byTarget[target] >= l.cfg.MaxSessionsPerTarget {
		l.sessMu.Unlock()
		return nil, false
	}
	l.byOwner[owner]++
	l.byTarget[target]++
	l.sessMu.Unlock()
	var done atomic.Bool
	return func() {
		if done.Swap(true) {
			return
		}
		l.sessMu.Lock()
		decr(l.byOwner, owner)
		decr(l.byTarget, target)
		l.sessMu.Unlock()
	}, true
}

func decr(m map[string]int, k string) {
	if m[k] <= 1 {
		delete(m, k)
	} else {
		m[k]--
	}
}

// banKey identifies a ban's subject for SyncBans: scope plus prefix or
// request id.
type banKey struct {
	scope     string
	prefix    netip.Prefix
	requestID string
}

// MarkPersisted records that bans were committed to the database in flush
// generation gen. Once SyncBans runs with a database view taken at or after
// gen, a local ban missing from that view was lifted (or expired) and is
// dropped at once instead of waiting out localBanGrace.
func (l *Limiter) MarkPersisted(bans []Ban, gen uint64) {
	if gen == 0 {
		return
	}
	for _, b := range bans {
		switch b.Scope {
		case ScopeIP:
			p := normalizePrefix(b.Prefix)
			if !isUnit(p) {
				continue
			}
			s := l.shardOf(p)
			s.mu.Lock()
			if cur := s.bans[p]; cur != nil && cur.local &&
				cur.CreatedAt.Equal(b.CreatedAt) && cur.ExpiresAt.Equal(b.ExpiresAt) {
				cur.persistedGen = gen
			}
			s.mu.Unlock()
		case ScopePassword:
			if b.RequestID == "" {
				continue
			}
			l.pwMu.Lock()
			if cur := l.pwLocks[b.RequestID]; cur != nil && cur.local &&
				cur.CreatedAt.Equal(b.CreatedAt) && cur.ExpiresAt.Equal(b.ExpiresAt) {
				cur.persistedGen = gen
			}
			l.pwMu.Unlock()
		}
	}
}

// SyncBans replaces the active bans with the database's view (operator bans
// added, lifted bans removed). persistedGen is the latest ban-flush generation
// committed before the database query started (0 if unknown): local bans not
// yet committed at persistedGen are kept for up to localBanGrace so an
// in-flight insert is never erased by a stale snapshot, while local bans
// committed at or before persistedGen that are missing from active were lifted
// and vanish immediately. Per subject the latest expiry wins.
func (l *Limiter) SyncBans(active []Ban, persistedGen uint64) {
	now := l.now()
	db := make(map[banKey]*banState, len(active))
	for _, b := range active {
		k := banKey{scope: b.Scope}
		switch b.Scope {
		case ScopeIP:
			if !b.Prefix.IsValid() {
				continue
			}
			b.Prefix = normalizePrefix(b.Prefix)
			k.prefix = b.Prefix
		case ScopePassword:
			if b.RequestID == "" {
				continue
			}
			k.requestID = b.RequestID
		default:
			continue
		}
		if !now.Before(b.ExpiresAt) {
			continue
		}
		if cur, ok := db[k]; !ok || b.ExpiresAt.After(cur.ExpiresAt) {
			db[k] = &banState{Ban: b}
		}
	}
	// keep resolves one subject: the database's ban, or a young local ban
	// that had not been committed when this database snapshot began.
	keep := func(cur *banState, k banKey) *banState {
		d := db[k]
		delete(db, k)
		inFlight := cur != nil && cur.local &&
			(cur.persistedGen == 0 || cur.persistedGen > persistedGen) &&
			now.Sub(cur.CreatedAt) < localBanGrace && now.Before(cur.ExpiresAt)
		// Compared at the database's precision: the echo of a ban this
		// limiter minted is the same ban.
		if inFlight && (d == nil || cur.ExpiresAt.Truncate(time.Microsecond).After(d.ExpiresAt)) {
			return cur
		}
		return d
	}

	var held []netip.Prefix
	for i := range l.shards {
		s := &l.shards[i]
		s.mu.Lock()
		held = held[:0]
		for p := range s.bans {
			held = append(held, p)
		}
		for _, p := range held {
			cur := s.bans[p]
			switch b := keep(cur, banKey{scope: ScopeIP, prefix: p}); {
			case b == nil:
				s.dropBan(p)
			case b != cur:
				s.setBan(p, b, l.perShard)
			}
		}
		s.mu.Unlock()
	}
	l.pwMu.Lock()
	for id, cur := range l.pwLocks {
		if b := keep(cur, banKey{scope: ScopePassword, requestID: id}); b != nil {
			l.pwLocks[id] = b
		} else {
			delete(l.pwLocks, id)
		}
	}
	var wide []*banState
	for k, b := range db {
		switch {
		case k.scope == ScopePassword:
			l.pwLocks[k.requestID] = b
		case isUnit(k.prefix):
			// A Fail may have banned the prefix since the loop above.
			s := l.shardOf(k.prefix)
			s.mu.Lock()
			if cur, ok := s.bans[k.prefix]; !ok || b.ExpiresAt.After(cur.ExpiresAt) {
				s.setBan(k.prefix, b, l.perShard)
			}
			s.mu.Unlock()
		default:
			wide = append(wide, b)
		}
	}
	// Every store to wide happens under pwMu, so Sweep cannot put back a
	// list this sync replaced.
	l.wide.Store(&wide)
	l.pwMu.Unlock()
}

// LoadStrikes seeds strike history (ban count per prefix within
// StrikeMemory) at startup so escalation survives restarts. Seeded strikes
// age out StrikeMemory after the call.
func (l *Limiter) LoadStrikes(counts map[netip.Prefix]int) {
	now := l.now()
	for p, n := range counts {
		p = normalizePrefix(p)
		if !isUnit(p) || n <= 0 {
			continue
		}
		s := l.shardOf(p)
		s.mu.Lock()
		l.addStrikes(s, p, now, n)
		s.mu.Unlock()
	}
}

// Sweep drops expired windows, bans and locks; call it periodically.
func (l *Limiter) Sweep() {
	now := l.now()
	ep := l.epoch(now)
	strikeCutoff := now.Add(-l.cfg.StrikeMemory).UnixNano()
	for i := range l.shards {
		s := &l.shards[i]
		s.mu.Lock()
		for e := s.tail; e != nil; {
			prev := e.prev
			if e.preAuth == 0 && e.auth.sum(ep) == 0 && e.scan.sum(ep) == 0 {
				s.remove(e)
			}
			e = prev
		}
		for p, b := range s.bans {
			if !now.Before(b.ExpiresAt) {
				s.dropBan(p)
			}
		}
		for _, r := range s.strikes {
			if r.hist = pruneStrikes(r.hist, strikeCutoff); len(r.hist) == 0 {
				s.dropStrikes(r)
			}
		}
		s.mu.Unlock()
	}
	l.pwMu.Lock()
	for id, w := range l.pwFails {
		if w.sum(ep) == 0 {
			delete(l.pwFails, id)
		}
	}
	for id, b := range l.pwLocks {
		if !now.Before(b.ExpiresAt) {
			delete(l.pwLocks, id)
		}
	}
	l.pruneWide(l.wide.Load(), now)
	l.pwMu.Unlock()
}

// pruneWide drops expired bans from old, the list read earlier. It swaps
// only if old is still current, so it can never revert a newer SyncBans.
// Caller holds pwMu, like every other writer of wide.
func (l *Limiter) pruneWide(old *[]*banState, now time.Time) {
	live := make([]*banState, 0, len(*old))
	for _, b := range *old {
		if now.Before(b.ExpiresAt) {
			live = append(live, b)
		}
	}
	if len(live) != len(*old) {
		l.wide.CompareAndSwap(old, &live)
	}
}
