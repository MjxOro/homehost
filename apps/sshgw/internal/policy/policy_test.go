package policy

import (
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type store struct {
	mu   sync.Mutex
	bans []Ban
}

func (s *store) PersistBan(b Ban) {
	s.mu.Lock()
	s.bans = append(s.bans, b)
	s.mu.Unlock()
}

func (s *store) all() []Ban {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Ban(nil), s.bans...)
}

func setup(t testing.TB, mut func(*Config)) (*Limiter, *clock, *store) {
	t.Helper()
	cfg := DefaultConfig()
	if mut != nil {
		mut(&cfg)
	}
	c, s := newClock(), &store{}
	return New(cfg, s, c.now), c, s
}

var (
	ip1   = netip.MustParseAddr("203.0.113.7")
	ip2   = netip.MustParseAddr("203.0.113.8")
	v6a   = netip.MustParseAddr("2001:db8:1:2::1")
	v6b   = netip.MustParseAddr("2001:db8:1:2:ffff::9")
	v6far = netip.MustParseAddr("2001:db8:1:3::1")
)

func fail(l *Limiter, ip netip.Addr, kind FailureKind, n int) (banned bool) {
	for range n {
		if l.Fail(ip, kind, 1) {
			banned = true
		}
	}
	return banned
}

func TestPrefix(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"203.0.113.7":             "203.0.113.7/32",
		"::ffff:203.0.113.7":      "203.0.113.7/32",
		"2001:db8:1:2:3:4:5:6":    "2001:db8:1:2::/64",
		"fe80::1:2%eth0":          "fe80::/64",
		"2001:db8:1:2:ffff::9":    "2001:db8:1:2::/64",
		"2001:db8:ffff:ffff::abc": "2001:db8:ffff:ffff::/64",
	} {
		if got := Prefix(netip.MustParseAddr(in)); got.String() != want {
			t.Errorf("Prefix(%s) = %s, want %s", in, got, want)
		}
	}
	if Prefix(netip.Addr{}).IsValid() {
		t.Error("zero addr must give the zero prefix")
	}
}

func TestAuthAndScanThresholds(t *testing.T) {
	t.Parallel()
	l, c, s := setup(t, nil)
	if fail(l, ip1, AuthFailure, 9) || l.Banned(ip1) {
		t.Fatal("banned before 10 auth failures")
	}
	if !l.Fail(ip1, AuthFailure, 1) || !l.Banned(ip1) {
		t.Fatal("10th auth failure did not ban")
	}
	if rel, v := l.Admit(ip1); v != RejectBanned || rel != nil {
		t.Fatalf("Admit of banned ip = %v", v)
	}
	if l.Fail(ip1, AuthFailure, 5) {
		t.Error("failures of a banned prefix created another ban")
	}
	if l.Banned(ip2) {
		t.Error("neighbouring IPv4 /32 banned")
	}
	bans := s.all()
	if len(bans) != 1 {
		t.Fatalf("persisted %d bans", len(bans))
	}
	b := bans[0]
	if b.Scope != ScopeIP || b.Prefix.String() != "203.0.113.7/32" || b.Strike != 1 || b.Failures != 10 ||
		b.CreatedBy != CreatedByGateway || b.Reason == "" || b.ExpiresAt.Sub(b.CreatedAt) != 15*time.Minute {
		t.Errorf("ban = %+v", b)
	}
	c.advance(15 * time.Minute)
	if l.Banned(ip1) {
		t.Error("ban outlived its expiry")
	}
	if _, v := l.Admit(ip1); v != Admit {
		t.Error("expired ban still rejects")
	}
	// Counting restarted with the ban.
	if fail(l, ip1, AuthFailure, 9) {
		t.Error("counter not reset by the ban")
	}

	// Scan failures: 30, counted separately from auth failures.
	if fail(l, ip2, ScanFailure, 29) || fail(l, ip2, AuthFailure, 9) {
		t.Fatal("banned early")
	}
	if !l.Fail(ip2, ScanFailure, 1) {
		t.Fatal("30th scan failure did not ban")
	}
	// Fail(n) counts n at once.
	l2, _, _ := setup(t, nil)
	if l2.Fail(ip1, AuthFailure, 0) || l2.Fail(ip1, AuthFailure, -3) || !l2.Fail(ip1, AuthFailure, 10) {
		t.Error("Fail(n) miscounted")
	}
}

func TestWindowSlides(t *testing.T) {
	t.Parallel()
	l, c, _ := setup(t, nil)
	fail(l, ip1, AuthFailure, 9)
	c.advance(10*time.Minute + time.Minute)
	if l.Fail(ip1, AuthFailure, 1) {
		t.Fatal("failures older than the window still counted")
	}
	// 5 + 5 within the window ban.
	l, c, _ = setup(t, nil)
	fail(l, ip1, AuthFailure, 5)
	c.advance(5 * time.Minute)
	if !fail(l, ip1, AuthFailure, 5) {
		t.Fatal("failures spread inside the window did not ban")
	}
	// A drip that never fits 10 into one window never bans.
	l, c, _ = setup(t, nil)
	for range 20 {
		if fail(l, ip1, AuthFailure, 5) {
			t.Fatal("drip below the limit banned")
		}
		c.advance(11 * time.Minute)
	}
}

func TestEscalation(t *testing.T) {
	t.Parallel()
	l, c, s := setup(t, nil)
	want := []time.Duration{15 * time.Minute, time.Hour, 4 * time.Hour, 16 * time.Hour, 64 * time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour}
	for i, d := range want {
		if !fail(l, v6a, AuthFailure, 10) {
			t.Fatalf("strike %d: no ban", i+1)
		}
		b := s.all()[i]
		if b.Strike != i+1 || b.ExpiresAt.Sub(b.CreatedAt) != d {
			t.Fatalf("strike %d: got strike %d for %v, want %v", i+1, b.Strike, b.ExpiresAt.Sub(b.CreatedAt), d)
		}
		c.advance(d)
	}
	// Strikes older than StrikeMemory are forgotten.
	c.advance(30 * 24 * time.Hour)
	fail(l, v6a, AuthFailure, 10)
	if b := s.all()[len(want)]; b.Strike != 1 || b.ExpiresAt.Sub(b.CreatedAt) != 15*time.Minute {
		t.Errorf("after StrikeMemory: %+v", b)
	}

	// LoadStrikes seeds history (v4-mapped keys normalize to IPv4).
	l, _, s = setup(t, nil)
	l.LoadStrikes(map[netip.Prefix]int{
		netip.MustParsePrefix("::ffff:203.0.113.7/128"): 2,
		netip.MustParsePrefix("10.0.0.0/8"):             9, // not a ban unit: ignored
	})
	fail(l, ip1, AuthFailure, 10)
	if b := s.all()[0]; b.Strike != 3 || b.ExpiresAt.Sub(b.CreatedAt) != 4*time.Hour {
		t.Errorf("seeded strike: %+v", b)
	}
	fail(l, netip.MustParseAddr("10.1.2.3"), AuthFailure, 10)
	if b := s.all()[1]; b.Strike != 1 {
		t.Errorf("wide seed applied: %+v", b)
	}
}

func TestAggregation(t *testing.T) {
	t.Parallel()
	l, _, _ := setup(t, nil)
	fail(l, v6a, AuthFailure, 5)
	if !fail(l, v6b, AuthFailure, 5) {
		t.Fatal("one /64 is one counter")
	}
	if !l.Banned(v6a) || !l.Banned(netip.MustParseAddr("2001:db8:1:2:dead::1")) || l.Banned(v6far) {
		t.Error("ban not the /64")
	}
	l, _, _ = setup(t, nil)
	fail(l, netip.MustParseAddr("::ffff:203.0.113.7"), AuthFailure, 5)
	if !fail(l, ip1, AuthFailure, 5) || !l.Banned(netip.MustParseAddr("::ffff:203.0.113.7")) {
		t.Error("v4-mapped and v4 differ")
	}
}

func TestPasswordLock(t *testing.T) {
	t.Parallel()
	l, c, s := setup(t, nil)
	const req = "0b8f3a52-4f0e-4a39-9d8e-5d6a0f0c1a2b"
	for i := range 29 {
		if l.PasswordFailure(req) {
			t.Fatalf("locked after %d", i+1)
		}
	}
	if l.PasswordLocked(req) || l.PasswordLocked("other") {
		t.Fatal("locked early")
	}
	if !l.PasswordFailure(req) || !l.PasswordLocked(req) {
		t.Fatal("30th failure did not lock")
	}
	if l.PasswordFailure(req) {
		t.Error("failure while locked locked again")
	}
	b := s.all()
	if len(b) != 1 || b[0].Scope != ScopePassword || b[0].RequestID != req || b[0].Strike != 1 ||
		b[0].ExpiresAt.Sub(b[0].CreatedAt) != 15*time.Minute {
		t.Fatalf("bans = %+v", b)
	}
	c.advance(15 * time.Minute)
	if l.PasswordLocked(req) {
		t.Error("lock outlived PasswordLock")
	}
	// The window slides for passwords too.
	for range 29 {
		l.PasswordFailure(req)
	}
	c.advance(11 * time.Minute)
	if l.PasswordFailure(req) {
		t.Error("old password failures counted")
	}
}

func TestPreAuthCaps(t *testing.T) {
	t.Parallel()
	l, _, _ := setup(t, func(c *Config) { c.MaxPreAuthPerIP = 2; c.MaxPreAuth = 3 })
	r1, v1 := l.Admit(ip1)
	r2, v2 := l.Admit(netip.MustParseAddr("::ffff:203.0.113.7"))
	if v1 != Admit || v2 != Admit {
		t.Fatal("admit refused")
	}
	if r, v := l.Admit(ip1); v != RejectBusy || r != nil {
		t.Fatal("per-prefix cap not enforced")
	}
	r3, v3 := l.Admit(v6a)
	if v3 != Admit {
		t.Fatal("other prefix refused")
	}
	if _, v := l.Admit(v6far); v != RejectBusy {
		t.Fatal("global cap not enforced")
	}
	// Double release frees one slot, not two.
	r1()
	r1()
	if _, v := l.Admit(ip1); v != Admit {
		t.Fatal("released slot not reusable")
	}
	if _, v := l.Admit(v6far); v != RejectBusy {
		t.Fatal("double release freed two slots")
	}
	r2()
	r3()
	r3()
	if got := l.preAuth.Load(); got != 1 {
		t.Errorf("in flight = %d, want 1", got)
	}
}

func TestSessionCaps(t *testing.T) {
	t.Parallel()
	l, _, _ := setup(t, func(c *Config) { c.MaxSessionsPerOwner = 2; c.MaxSessionsPerTarget = 1 })
	ra, ok := l.AcquireSession("u1", "box-a")
	if !ok {
		t.Fatal("refused")
	}
	if r, ok := l.AcquireSession("u2", "box-a"); ok || r != nil {
		t.Fatal("per-target cap not enforced")
	}
	rb, ok := l.AcquireSession("u1", "box-b")
	if !ok {
		t.Fatal("refused second box")
	}
	if _, ok := l.AcquireSession("u1", "box-c"); ok {
		t.Fatal("per-owner cap not enforced")
	}
	ra()
	ra()
	rc, ok := l.AcquireSession("u1", "box-c")
	if !ok {
		t.Fatal("released session not reusable")
	}
	if _, ok := l.AcquireSession("u1", "box-a"); ok {
		t.Fatal("double release freed two owner slots")
	}
	rb()
	rc()
	if len(l.byOwner) != 0 || len(l.byTarget) != 0 {
		t.Errorf("counts leak: %v %v", l.byOwner, l.byTarget)
	}
}

func TestSyncBans(t *testing.T) {
	t.Parallel()
	l, c, _ := setup(t, nil)
	now := c.now()
	fail(l, ip1, AuthFailure, 10) // local, not yet in the DB
	fail(l, ip2, AuthFailure, 10) // local, will show up in the DB
	for range 30 {
		l.PasswordFailure("x")
	}
	const req = "0b8f3a52-4f0e-4a39-9d8e-5d6a0f0c1a2b"
	db := []Ban{
		{ID: 1, Scope: ScopeIP, Prefix: netip.MustParsePrefix("203.0.113.8/32"), ExpiresAt: now.Add(15 * time.Minute), CreatedAt: now},
		{ID: 2, Scope: ScopeIP, Prefix: netip.MustParsePrefix("2001:db8:1:2::/64"), ExpiresAt: now.Add(time.Hour)},
		{ID: 3, Scope: ScopeIP, Prefix: netip.MustParsePrefix("198.51.0.0/16"), ExpiresAt: now.Add(time.Hour)},
		{ID: 4, Scope: ScopePassword, RequestID: req, ExpiresAt: now.Add(time.Hour)},
		{ID: 5, Scope: ScopeIP, Prefix: netip.MustParsePrefix("192.0.2.1/32"), ExpiresAt: now.Add(-time.Second)},
		{ID: 6, Scope: ScopeIP, Prefix: netip.MustParsePrefix("2001:db8:9::1/128"), ExpiresAt: now.Add(time.Hour)},
	}
	l.SyncBans(db, 0)
	for ip, want := range map[string]bool{
		"203.0.113.7":         true, // young local ban kept
		"203.0.113.8":         true,
		"2001:db8:1:2::77":    true, // operator unit ban
		"198.51.200.3":        true, // operator wide ban
		"::ffff:198.51.200.3": true,
		"198.52.0.1":          false,
		"192.0.2.1":           false, // expired in the DB view
		"2001:db8:9::1":       true,  // narrower than a unit: exact
		"2001:db8:9::2":       false,
	} {
		if got := l.Banned(netip.MustParseAddr(ip)); got != want {
			t.Errorf("after sync Banned(%s) = %v, want %v", ip, got, want)
		}
	}
	if _, v := l.Admit(netip.MustParseAddr("198.51.1.1")); v != RejectBanned {
		t.Error("Admit ignores wide bans")
	}
	if !l.PasswordLocked(req) || !l.PasswordLocked("x") {
		t.Error("password locks not synced/kept")
	}

	// The operator lifts ip2's ban and the /16: they vanish at once (ip2's
	// ban was seen in the DB). ip1's local ban is still young.
	c.advance(time.Minute)
	l.SyncBans(db[1:2], 0)
	if l.Banned(ip2) || l.Banned(netip.MustParseAddr("198.51.200.3")) || l.PasswordLocked(req) {
		t.Error("lifted bans survived")
	}
	if !l.Banned(ip1) || !l.PasswordLocked("x") {
		t.Error("young local bans dropped")
	}
	// Past the grace a local ban the DB never showed is gone.
	c.advance(time.Minute + time.Second)
	l.SyncBans(db[1:2], 0)
	if l.Banned(ip1) || l.PasswordLocked("x") {
		t.Error("unconfirmed local bans kept past the grace")
	}
	if !l.Banned(v6a) {
		t.Error("operator ban lost")
	}
	l.SyncBans(nil, 0)
	if l.Banned(v6a) {
		t.Error("lifted operator ban kept")
	}
}

// The database stores microseconds; the echo of a ban this limiter minted
// must count as that ban, so an operator lift lands on the next sync.
func TestSyncBansEchoThenLift(t *testing.T) {
	t.Parallel()
	l, c, s := setup(t, nil)
	c.advance(123456789 * time.Nanosecond) // sub-microsecond clock
	fail(l, ip1, AuthFailure, 10)
	const req = "0b8f3a52-4f0e-4a39-9d8e-5d6a0f0c1a2b"
	for range 30 {
		l.PasswordFailure(req)
	}
	var echo []Ban
	for i, b := range s.all() {
		b.ID = int64(i + 1)
		b.CreatedAt = b.CreatedAt.Truncate(time.Microsecond)
		b.ExpiresAt = b.ExpiresAt.Truncate(time.Microsecond)
		echo = append(echo, b)
	}
	if len(echo) != 2 {
		t.Fatalf("persisted %d bans", len(echo))
	}
	l.SyncBans(echo, 0)
	if !l.Banned(ip1) || !l.PasswordLocked(req) {
		t.Fatal("echoed bans dropped")
	}
	l.SyncBans(nil, 0) // operator lifted both
	if l.Banned(ip1) || l.PasswordLocked(req) {
		t.Error("lift of an echoed gateway ban did not take effect at once")
	}
}

// An operator can lift a freshly flushed gateway ban before SyncBans ever saw
// it active in the database. MarkPersisted lets SyncBans distinguish that lift
// from an in-flight insert without dropping bans against an older DB snapshot.
func TestSyncBansImmediateLiftAfterPersist(t *testing.T) {
	t.Parallel()
	l, _, s := setup(t, nil)
	fail(l, ip1, AuthFailure, 10)
	const req = "0b8f3a52-4f0e-4a39-9d8e-5d6a0f0c1a2b"
	for range 30 {
		l.PasswordFailure(req)
	}
	flushed := s.all()
	l.MarkPersisted(flushed, 2)
	// A DB snapshot taken before generation 2 must keep the freshly flushed bans.
	l.SyncBans(nil, 1)
	if !l.Banned(ip1) || !l.PasswordLocked(req) {
		t.Fatal("stale DB snapshot dropped freshly persisted bans")
	}
	// A DB snapshot taken at generation 2 that omits them proves they were lifted.
	l.SyncBans(nil, 2)
	if l.Banned(ip1) || l.PasswordLocked(req) {
		t.Error("immediate lift after flush did not take effect on first sync")
	}
}

func TestBanAndStrikeBounds(t *testing.T) {
	t.Parallel()
	l, c, _ := setup(t, func(c *Config) { c.MaxTracked = 1 }) // one shard, one slot
	sh := &l.shards[0]
	l.LoadStrikes(map[netip.Prefix]int{Prefix(ip1): 1})
	l.SyncBans([]Ban{{ID: 9, Scope: ScopeIP, Prefix: Prefix(v6far), CreatedBy: "operator-1",
		CreatedAt: c.now(), ExpiresAt: c.now().Add(30 * time.Minute)}}, 0)
	fail(l, ip1, AuthFailure, 10) // strike 2: 1h
	fail(l, ip2, AuthFailure, 10) // strike 1: 15m, the soonest to expire
	if len(sh.bans) != 2 || len(sh.gwBans) != 1 || len(sh.strikes) != 1 {
		t.Fatalf("bans %d (gateway %d), strikes %d; want 2 (1), 1", len(sh.bans), len(sh.gwBans), len(sh.strikes))
	}
	if !l.Banned(ip1) || l.Banned(ip2) {
		t.Error("evicted the wrong gateway ban")
	}
	if !l.Banned(v6far) {
		t.Error("operator ban evicted")
	}
	if _, ok := sh.strikes[Prefix(ip2)]; !ok {
		t.Error("kept the older strike history")
	}
	// ip1's history was evicted: its next ban starts over at strike 1.
	c.advance(time.Hour)
	fail(l, ip1, AuthFailure, 10)
	if b := sh.bans[Prefix(ip1)]; b == nil || b.Strike != 1 {
		t.Errorf("ban after strike eviction = %+v", b)
	}
	// Sweep keeps the heap consistent with the map.
	c.advance(2 * time.Hour)
	l.Sweep()
	if len(sh.bans) != 0 || len(sh.gwBans) != 0 {
		t.Errorf("after sweep bans %d, gateway %d", len(sh.bans), len(sh.gwBans))
	}
}

// A sweep that read the wide-ban list before a SyncBans replaced it must
// not put the stale list back.
func TestSweepNeverRevertsSyncBans(t *testing.T) {
	t.Parallel()
	l, c, _ := setup(t, nil)
	l.SyncBans([]Ban{{Scope: ScopeIP, Prefix: netip.MustParsePrefix("198.18.0.0/15"), ExpiresAt: c.now().Add(time.Second)}}, 0)
	c.advance(2 * time.Second) // the /15 expired: pruning would rewrite the list
	stale := l.wide.Load()
	l.SyncBans([]Ban{{Scope: ScopeIP, Prefix: netip.MustParsePrefix("198.51.0.0/16"), ExpiresAt: c.now().Add(time.Hour)}}, 0)
	l.pwMu.Lock()
	l.pruneWide(stale, c.now()) // the interleaving Sweep could hit
	l.pwMu.Unlock()
	if !l.Banned(netip.MustParseAddr("198.51.7.7")) {
		t.Fatal("a stale prune reverted SyncBans")
	}
	l.Sweep()
	if !l.Banned(netip.MustParseAddr("198.51.7.7")) || l.Banned(netip.MustParseAddr("198.18.0.1")) {
		t.Error("sweep pruned the wrong wide bans")
	}
}

func TestMaxTrackedEviction(t *testing.T) {
	t.Parallel()
	l, _, _ := setup(t, func(c *Config) { c.MaxTracked = 1 })
	fail(l, ip1, AuthFailure, 9)
	fail(l, ip2, AuthFailure, 1) // evicts ip1
	if l.Fail(ip1, AuthFailure, 1) {
		t.Fatal("evicted prefix kept its count")
	}
	// A prefix with connections in flight is never evicted: its pre-auth
	// cap still holds while others churn.
	l, _, _ = setup(t, func(c *Config) { c.MaxTracked = 1; c.MaxPreAuthPerIP = 3 })
	for range 3 {
		if _, v := l.Admit(ip1); v != Admit {
			t.Fatal("refused")
		}
		fail(l, ip2, ScanFailure, 1)
		fail(l, v6a, ScanFailure, 1)
	}
	if _, v := l.Admit(ip1); v != RejectBusy {
		t.Fatal("in-flight entry evicted")
	}
	total := 0
	for i := range l.shards {
		total += len(l.shards[i].entries)
	}
	if total != 2 { // ip1 (pinned) + the most recent other
		t.Errorf("tracked = %d, want 2", total)
	}

	// The bound holds with many shards too.
	l, _, _ = setup(t, func(c *Config) { c.MaxTracked = 1000 })
	for i := range 5000 {
		l.Fail(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), ScanFailure, 1)
	}
	total = 0
	for i := range l.shards {
		total += len(l.shards[i].entries)
	}
	if total > 1000 || total < 900 {
		t.Errorf("tracked = %d, want <= 1000 and near it", total)
	}
}

func TestSweep(t *testing.T) {
	t.Parallel()
	l, c, _ := setup(t, nil)
	fail(l, ip1, AuthFailure, 10)
	fail(l, ip2, AuthFailure, 3)
	rel, _ := l.Admit(v6a)
	l.PasswordFailure("x")
	c.advance(20 * time.Minute)
	l.Sweep()
	total := 0
	for i := range l.shards {
		s := &l.shards[i]
		total += len(s.entries) + len(s.bans)
	}
	if total != 1 { // v6a still in flight
		t.Errorf("after sweep %d entries+bans, want 1", total)
	}
	if len(l.pwFails) != 0 {
		t.Error("password windows not swept")
	}
	rel()
	// Strike history outlives the ban until StrikeMemory.
	fail(l, ip1, AuthFailure, 10)
	c.advance(31 * 24 * time.Hour)
	l.Sweep()
	for i := range l.shards {
		if len(l.shards[i].strikes) != 0 {
			t.Error("old strikes not swept")
		}
	}
}

func TestConcurrentAccounting(t *testing.T) {
	t.Parallel()
	l, _, _ := setup(t, func(c *Config) { c.MaxPreAuthPerIP = 1 << 20; c.MaxPreAuth = 1 << 20 })
	var wg sync.WaitGroup
	var admitted atomic.Int64
	for g := range 16 {
		wg.Go(func() {
			ip := netip.AddrFrom4([4]byte{10, 0, byte(g), 1})
			for range 500 {
				rel, v := l.Admit(ip)
				if v != Admit {
					t.Error("refused")
					return
				}
				admitted.Add(1)
				// Racing double release must decrement once.
				var racer sync.WaitGroup
				racer.Go(rel)
				rel()
				racer.Wait()
			}
		})
	}
	wg.Wait()
	if got := l.preAuth.Load(); got != 0 || admitted.Load() != 8000 {
		t.Errorf("in flight = %d after releasing all", got)
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Error("zero Window accepted")
		}
	}()
	cfg := DefaultConfig()
	cfg.Window = 0
	New(cfg, nil, time.Now)
}

// BenchmarkAdmitFail is the connection hot path under parallel load: one
// admission, one scan failure and a release per connection. "churn" sends
// every goroutine through 65536 fresh prefixes (beyond MaxTracked overall,
// so most calls evict); "steady" cycles 256 prefixes per goroutine.
// Thresholds are out of reach so every call takes the admitted path.
func BenchmarkAdmitFail(b *testing.B) {
	b.Run("churn", func(b *testing.B) { benchAdmitFail(b, 0xffff) })
	b.Run("steady", func(b *testing.B) { benchAdmitFail(b, 0xff) })
}

func benchAdmitFail(b *testing.B, mask uint32) {
	cfg := DefaultConfig()
	cfg.ScanFailures = 1 << 30
	l := New(cfg, &store{}, time.Now)
	var next atomic.Uint32
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		base := next.Add(1) << 16
		i := uint32(0)
		for pb.Next() {
			i++
			v := base | i&mask
			ip := netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
			rel, verdict := l.Admit(ip)
			if verdict == Admit {
				rel()
			}
			l.Fail(ip, ScanFailure, 1)
		}
	})
}
