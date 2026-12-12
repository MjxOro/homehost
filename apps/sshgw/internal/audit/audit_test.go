package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MjxOro/homehost/apps/sshgw/internal/policy"
)

var uuidV7 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestNewID(t *testing.T) {
	t.Parallel()
	before := time.Now().UnixMilli()
	prev := ""
	for range 20000 {
		id := NewID()
		if !uuidV7.MatchString(id) {
			t.Fatalf("not a UUIDv7: %s", id)
		}
		if id <= prev {
			t.Fatalf("not increasing: %s after %s", id, prev)
		}
		prev = id
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(prev, "-", "")[:12])
	if err != nil {
		t.Fatal(err)
	}
	var ms int64
	for _, b := range raw {
		ms = ms<<8 | int64(b)
	}
	// The counter may borrow a few milliseconds ahead under a burst.
	if now := time.Now().UnixMilli(); ms < before || ms > now+50 {
		t.Errorf("timestamp %d outside [%d, %d]", ms, before, now)
	}
	if u, ok := parseUUID(prev); !ok || formatUUID(u.Bytes) != prev {
		t.Error("parse/format round trip failed")
	}
	for _, bad := range []string{"", "x", strings.Repeat("g", 36), "0123456789abcdef0123456789abcdef0123"} {
		if _, ok := parseUUID(bad); ok {
			t.Errorf("parseUUID(%q) accepted", bad)
		}
	}
}

func TestCleanAndTruncate(t *testing.T) {
	t.Parallel()
	if got := clean("SSH-2.0-Open\x00SSH\r\n\x1b[31m\x7f\u0085ok"); got != "SSH-2.0-OpenSSH[31mok" {
		t.Errorf("clean = %q", got)
	}
	if got := clean("bad\xffutf8"); got != "badutf8" {
		t.Errorf("clean invalid = %q", got)
	}
	s := strings.Repeat("a", 127) + "é" // é is 2 bytes and straddles 128
	if got := truncateUTF8(s, 128); got != strings.Repeat("a", 127) {
		t.Errorf("truncate split a rune: %q", got)
	}
	long := strings.Repeat("日本", 100)
	got := truncateUTF8(long, 128)
	if len(got) > 128 || !utf8.ValidString(got) || len(got) < 126 {
		t.Errorf("truncate = %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
}

func session(target string) Session {
	return Session{
		ID:            NewID(),
		StartedAt:     time.Now().Add(-time.Minute).Truncate(time.Microsecond),
		ClientIP:      netip.MustParseAddr("::ffff:203.0.113.7"),
		ClientPort:    51515,
		Target:        target,
		RequestID:     uuid(),
		UserID:        "user-1",
		ClientVersion: "SSH-2.0-OpenSSH_9.9\x00\r\n" + strings.Repeat("x", 200),
	}
}

func TestDropOnFull(t *testing.T) {
	t.Parallel()
	r := New(nil, log.New(io.Discard, "", 0))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range queueSize + 10 {
			r.Opened(session("box"), time.Now(), "password", "")
		}
		r.Closed(NewID(), time.Now(), 1, 2)
		r.PersistBan(policy.Ban{Scope: policy.ScopeIP, Prefix: netip.MustParsePrefix("10.0.0.1/32"),
			Reason: "x", CreatedBy: "gateway", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("producers blocked on a full queue")
	}
	if got := r.counts[droppedEvents].Load(); got != 12 {
		t.Errorf("dropped = %d, want 12", got)
	}
	if got := r.counts[BansCreated].Load(); got != 1 {
		t.Errorf("bans created = %d, want 1 (counted even when the row is dropped)", got)
	}
}

func TestMalformedEventsDropped(t *testing.T) {
	t.Parallel()
	r := New(nil, log.New(io.Discard, "", 0))
	s := session("box")
	s.ID = "nope"
	r.Opened(s, time.Now(), "password", "")
	r.Failed(session("box"), time.Now(), "exploded", 0, "")
	r.Failed(session(""), time.Now(), OutcomeAuthFailed, 0, "")
	r.Closed("nope", time.Now(), 0, 0)
	r.PersistBan(policy.Ban{Scope: policy.ScopePassword, RequestID: "not-a-uuid", Reason: "x", CreatedBy: "gateway",
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)})
	if len(r.ch) != 0 || r.counts[droppedEvents].Load() != 5 {
		t.Errorf("queued %d, dropped %d", len(r.ch), r.counts[droppedEvents].Load())
	}
}

// Bans that would break the table's checks are normalized or dropped
// before they reach a batch.
func TestPersistBanNormalizes(t *testing.T) {
	t.Parallel()
	r := New(nil, log.New(io.Discard, "", 0))
	now := time.Now()
	good := policy.Ban{Scope: policy.ScopeIP, Prefix: netip.MustParsePrefix("10.1.2.3/8"), Reason: "scan\x00\n",
		Failures: 3, Strike: 1, CreatedBy: "gateway", CreatedAt: now, ExpiresAt: now.Add(time.Minute)}
	r.PersistBan(good)
	for _, mut := range []func(*policy.Ban){
		func(b *policy.Ban) { b.Reason = "\x00\x01\n" },
		func(b *policy.Ban) { b.CreatedBy = "\x1b" },
		func(b *policy.Ban) {
			b.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 1000, time.UTC)
			b.ExpiresAt = b.CreatedAt.Add(999 * time.Nanosecond)
		},
	} {
		b := good
		mut(&b)
		r.PersistBan(b)
	}
	if len(r.ch) != 1 || r.counts[droppedEvents].Load() != 3 {
		t.Fatalf("queued %d, dropped %d", len(r.ch), r.counts[droppedEvents].Load())
	}
	b := (<-r.ch).ban
	if b.Prefix.String() != "10.0.0.0/8" || b.Reason != "scan" || b.CreatedAt.Nanosecond()%1000 != 0 {
		t.Errorf("queued ban = %+v", b)
	}
}

// Integration tests against the real schema (apps/api/migrations) in a
// throwaway Postgres schema. Skipped without TEST_DATABASE_URL.

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	var u [16]byte
	copy(u[:], b)
	return formatUUID(u)
}

func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL unset")
	}
	ctx := context.Background()
	schema := "test_" + strings.ReplaceAll(uuid(), "-", "")
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	// Install pgcrypto once in public under an advisory lock so parallel
	// test schemas neither race on 0001_init.sql nor drop the extension on
	// schema teardown.
	if _, err := admin.Exec(ctx, `DO $$ BEGIN
		PERFORM pg_advisory_xact_lock(hashtext('homehost_test_pgcrypto'));
		CREATE EXTENSION IF NOT EXISTS pgcrypto SCHEMA public;
	END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_ = admin.Close(context.Background())
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	files, err := filepath.Glob("../../../api/migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("migrations not found: %v", err)
	}
	sort.Strings(files)
	for _, file := range files {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(source)); err != nil {
			t.Fatalf("%s: %v", filepath.Base(file), err)
		}
	}
	return pool
}

type sessionRow struct {
	outcome       string
	authedAt      *time.Time
	endedAt       *time.Time
	clientIP      netip.Addr
	requestID     *string
	authMethod    *string
	fingerprint   *string
	authFailures  int16
	bytesIn       int64
	bytesOut      int64
	clientVersion *string
}

func readSession(t *testing.T, db *pgxpool.Pool, id string) (sessionRow, bool) {
	t.Helper()
	var s sessionRow
	err := db.QueryRow(context.Background(), `SELECT outcome, authed_at, ended_at, client_ip, request_id::text,
		auth_method, key_fingerprint, auth_failures, bytes_in, bytes_out, client_version
		FROM ssh_gateway_sessions WHERE id = $1`, id).Scan(&s.outcome, &s.authedAt, &s.endedAt, &s.clientIP,
		&s.requestID, &s.authMethod, &s.fingerprint, &s.authFailures, &s.bytesIn, &s.bytesOut, &s.clientVersion)
	if err == pgx.ErrNoRows {
		return s, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return s, true
}

func count(t *testing.T, db *pgxpool.Pool, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// step applies everything queued and flushes, as one Run iteration does.
func step(t *testing.T, r *Recorder) {
	t.Helper()
	r.drain()
	r.flush(context.Background())
	if r.failing {
		t.Fatal("flush failed")
	}
}

func TestRecorderFlush(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	r := New(db, log.New(io.Discard, "", 0))
	now := time.Now().Truncate(time.Microsecond)

	a, b, c := session("box-a"), session("box-b"), session("static-route")
	c.RequestID, c.UserID = "", ""
	r.Opened(a, now, "publickey", "SHA256:abc")
	r.Opened(b, now, "password", "")
	r.Closed(a.ID, now.Add(time.Second), 100, 200)
	r.Failed(c, now, OutcomeAuthFailed, 3, "password")
	r.PersistBan(policy.Ban{Scope: policy.ScopeIP, Prefix: netip.MustParsePrefix("2001:db8:1:2::5/64"), Reason: "scan",
		Failures: 30, Strike: 2, CreatedBy: "gateway", CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	pwReq := uuid()
	r.PersistBan(policy.Ban{Scope: policy.ScopePassword, RequestID: pwReq, Reason: "pw",
		Failures: 30, Strike: 1, CreatedBy: "gateway", CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	r.Count(Connections, 5)
	r.Count(UnknownTarget, 2)
	step(t, r)

	// Opened+Closed in one batch: one closed row.
	sa, ok := readSession(t, db, a.ID)
	if !ok || sa.outcome != "closed" || sa.endedAt == nil || !sa.endedAt.Equal(now.Add(time.Second)) ||
		sa.bytesIn != 100 || sa.bytesOut != 200 || sa.authMethod == nil || *sa.authMethod != "publickey" ||
		sa.fingerprint == nil || *sa.fingerprint != "SHA256:abc" || sa.authedAt == nil {
		t.Errorf("coalesced row = %+v", sa)
	}
	if sa.clientIP != netip.MustParseAddr("203.0.113.7") || sa.requestID == nil || *sa.requestID != a.RequestID {
		t.Errorf("ip/request = %v %v", sa.clientIP, sa.requestID)
	}
	if v := sa.clientVersion; v == nil || len(*v) != 128 || strings.ContainsAny(*v, "\x00\r\n") ||
		!strings.HasPrefix(*v, "SSH-2.0-OpenSSH_9.9x") {
		t.Errorf("client_version = %q", *v)
	}
	sb, _ := readSession(t, db, b.ID)
	if sb.outcome != "open" || sb.endedAt != nil || sb.fingerprint != nil {
		t.Errorf("open row = %+v", sb)
	}
	sc, _ := readSession(t, db, c.ID)
	if sc.outcome != "auth_failed" || sc.authFailures != 3 || sc.endedAt == nil || sc.authedAt != nil ||
		sc.requestID != nil || *sc.authMethod != "password" {
		t.Errorf("failed row = %+v", sc)
	}

	// Close after the insert was flushed: the update path.
	r.Closed(b.ID, now.Add(2*time.Second), 7, 9)
	r.Failed(session("box-b"), now, OutcomeUpstreamFailed, 0, "")
	step(t, r)
	sb, _ = readSession(t, db, b.ID)
	if sb.outcome != "closed" || sb.bytesIn != 7 || sb.bytesOut != 9 || sb.endedAt == nil {
		t.Errorf("closed-after-flush row = %+v", sb)
	}
	if n := count(t, db, `SELECT count(*) FROM ssh_gateway_sessions WHERE outcome = 'upstream_failed' AND auth_method IS NULL`); n != 1 {
		t.Errorf("upstream_failed rows = %d", n)
	}

	// Stats accumulate across flushes.
	r.Count(Connections, 4)
	r.Count(SessionsOpened, 1)
	step(t, r)
	var conns, unknown, opened, bans int
	if err := db.QueryRow(ctx, `SELECT sum(connections), sum(unknown_target), sum(sessions_opened), sum(bans_created)
		FROM ssh_gateway_stats`).Scan(&conns, &unknown, &opened, &bans); err != nil {
		t.Fatal(err)
	}
	if conns != 9 || unknown != 2 || opened != 1 || bans != 2 {
		t.Errorf("stats = %d %d %d %d", conns, unknown, opened, bans)
	}

	active, err := r.ActiveBans(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 2 {
		t.Fatalf("active bans = %+v", active)
	}
	ip, pw := active[0], active[1]
	if ip.Scope != policy.ScopeIP || ip.Prefix.String() != "2001:db8:1:2::/64" || ip.Strike != 2 || ip.Failures != 30 ||
		ip.ID == 0 || ip.CreatedBy != "gateway" || !ip.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Errorf("ip ban = %+v", ip)
	}
	if pw.Scope != policy.ScopePassword || pw.RequestID != pwReq || pw.Prefix.IsValid() {
		t.Errorf("password ban = %+v", pw)
	}
	if _, err := db.Exec(ctx, `INSERT INTO ssh_gateway_bans (scope, cidr, reason, created_by, created_at, expires_at, lifted_at)
		VALUES ('ip', '2001:db8:1:2::/64', 'old', 'gateway', now() - interval '40 days', now() - interval '39 days', NULL),
		       ('ip', '2001:db8:1:2::/64', 'lifted', 'op', now(), now() + interval '1 hour', now()),
		       ('ip', '198.51.100.0/24', 'expired', 'op', now() - interval '2 hours', now() - interval '1 hour', NULL)`); err != nil {
		t.Fatal(err)
	}
	if active, err := r.ActiveBans(ctx); err != nil || len(active) != 2 {
		t.Errorf("lifted/expired bans listed: %+v %v", active, err)
	}
	strikes, err := r.StrikeCounts(ctx, time.Now().Add(-30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(strikes) != 2 || strikes[netip.MustParsePrefix("2001:db8:1:2::/64")] != 1 ||
		strikes[netip.MustParsePrefix("198.51.100.0/24")] != 1 {
		t.Errorf("strikes = %v", strikes)
	}
}

func TestRecorderRetriesAndConflicts(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	var logs strings.Builder
	r := New(db, log.New(&logs, "", 0))
	now := time.Now()

	// The database fails: everything stays queued and lands later, once.
	if _, err := db.Exec(ctx, `ALTER TABLE ssh_gateway_sessions RENAME TO ssh_gateway_sessions_off`); err != nil {
		t.Fatal(err)
	}
	a := session("box-a")
	r.Opened(a, now, "password", "")
	r.Count(Connections, 1)
	r.drain()
	r.flush(ctx)
	if !r.failing || r.pending() != 1 {
		t.Fatalf("failed flush dropped the batch: failing=%v pending=%d", r.failing, r.pending())
	}
	r.Closed(a.ID, now, 1, 1)
	r.Count(Connections, 1)
	r.drain()
	r.flush(ctx)
	if _, err := db.Exec(ctx, `ALTER TABLE ssh_gateway_sessions_off RENAME TO ssh_gateway_sessions`); err != nil {
		t.Fatal(err)
	}
	step(t, r)
	if s, ok := readSession(t, db, a.ID); !ok || s.outcome != "closed" {
		t.Errorf("retried row = %+v %v", s, ok)
	}
	if n := count(t, db, `SELECT sum(connections)::int FROM ssh_gateway_stats`); n != 2 {
		t.Errorf("connections = %d, want 2", n)
	}
	if strings.Count(logs.String(), "flush failed") != 1 || !strings.Contains(logs.String(), "recovered") {
		t.Errorf("logs:\n%s", logs.String())
	}

	// A batch whose rows already exist (commit reply lost) still lands.
	b := session("box-b")
	r.Opened(a, now, "password", "") // duplicate id
	r.Opened(b, now, "password", "")
	step(t, r)
	if s, _ := readSession(t, db, a.ID); s.outcome != "closed" {
		t.Errorf("duplicate insert overwrote the row: %+v", s)
	}
	if _, ok := readSession(t, db, b.ID); !ok {
		t.Error("row beside a duplicate lost")
	}
}

func TestRecoverAndRun(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	r := New(db, log.New(io.Discard, "", 0))
	stale := session("box-a")
	r.Opened(stale, time.Now(), "password", "")
	step(t, r)

	r2 := New(db, log.New(io.Discard, "", 0))
	if err := r2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if s, _ := readSession(t, db, stale.ID); s.outcome != "interrupted" || s.endedAt == nil {
		t.Errorf("recovered row = %+v", s)
	}

	// Run flushes what is queued when its context ends, then returns.
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { r2.Run(runCtx); close(done) }()
	a := session("box-a")
	r2.Opened(a, time.Now(), "publickey", "SHA256:x")
	r2.Closed(a.ID, time.Now(), 3, 4)
	r2.Count(RejectedBanned, 2)
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return")
	}
	if s, ok := readSession(t, db, a.ID); !ok || s.outcome != "closed" || s.bytesOut != 4 {
		t.Errorf("final flush row = %+v %v", s, ok)
	}
	if n := count(t, db, `SELECT coalesce(sum(rejected_banned), 0)::int FROM ssh_gateway_stats`); n != 2 {
		t.Errorf("rejected_banned = %d", n)
	}
}

func TestPurge(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	r := New(db, log.New(io.Discard, "", 0))
	if _, err := db.Exec(ctx, `
		INSERT INTO ssh_gateway_sessions (id, started_at, client_ip, client_port, target, outcome)
		SELECT gen_random_uuid(), now() - interval '91 days', '10.0.0.1', 1, 'old', 'closed' FROM generate_series(1, 5003);
		INSERT INTO ssh_gateway_sessions (id, started_at, client_ip, client_port, target, outcome)
		VALUES (gen_random_uuid(), now() - interval '89 days', '10.0.0.1', 1, 'kept', 'closed');
		INSERT INTO ssh_gateway_stats (minute, connections)
		VALUES (date_trunc('minute', now() - interval '31 days'), 1), (date_trunc('minute', now() - interval '29 days'), 1);
		INSERT INTO ssh_gateway_bans (scope, cidr, reason, created_by, created_at, expires_at, lifted_at) VALUES
		  ('ip', '10.0.0.1/32', 'expired long ago', 'gateway', now() - interval '100 days', now() - interval '91 days', NULL),
		  ('ip', '10.0.0.2/32', 'lifted long ago', 'gateway', now() - interval '100 days', now() + interval '1 day', now() - interval '91 days'),
		  ('ip', '10.0.0.3/32', 'expired recently', 'gateway', now() - interval '100 days', now() - interval '89 days', NULL),
		  ('ip', '10.0.0.4/32', 'active', 'gateway', now(), now() + interval '1 day', NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := r.purge(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM ssh_gateway_sessions`); n != 1 {
		t.Errorf("sessions left = %d, want 1", n)
	}
	if n := count(t, db, `SELECT count(*) FROM ssh_gateway_stats`); n != 1 {
		t.Errorf("stats left = %d, want 1", n)
	}
	if n := count(t, db, `SELECT count(*) FROM ssh_gateway_bans`); n != 2 {
		t.Errorf("bans left = %d, want 2", n)
	}
}
