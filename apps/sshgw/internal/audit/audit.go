// Package audit is the gateway's tracking store: session rows, ban rows and
// per-minute counters in Postgres, written by one batching goroutine so the
// SSH path never waits on the database. Metadata only: no session content,
// commands or passwords ever reach it.
package audit

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MjxOro/homehost/apps/sshgw/internal/policy"
)

var idState struct {
	sync.Mutex
	ms  int64
	seq uint16
}

// NewID returns a UUIDv7 string (time-ordered) for a session row. IDs from
// one process are strictly increasing: rand_a is a 12-bit counter seeded
// randomly each millisecond (RFC 9562 section 6.2, method 1).
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[6:]) // crypto/rand.Read never fails
	ms := time.Now().UnixMilli()
	idState.Lock()
	if ms > idState.ms {
		idState.ms = ms
		// Seed below 0x800 so the counter has room within the millisecond.
		idState.seq = binary.BigEndian.Uint16(b[6:8]) & 0x7ff
	} else {
		// Same (or an earlier, after a clock step) millisecond: count on;
		// overflow borrows the next millisecond.
		idState.seq++
		if idState.seq > 0xfff {
			idState.ms++
			idState.seq = 0
		}
	}
	ms, seq := idState.ms, idState.seq
	idState.Unlock()
	b[0], b[1], b[2], b[3], b[4], b[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	b[6] = 0x70 | byte(seq>>8)
	b[7] = byte(seq)
	b[8] = b[8]&0x3f | 0x80
	return formatUUID(b)
}

func formatUUID(b [16]byte) string {
	var s [36]byte
	hex.Encode(s[0:8], b[0:4])
	s[8] = '-'
	hex.Encode(s[9:13], b[4:6])
	s[13] = '-'
	hex.Encode(s[14:18], b[6:8])
	s[18] = '-'
	hex.Encode(s[19:23], b[8:10])
	s[23] = '-'
	hex.Encode(s[24:], b[10:])
	return string(s[:])
}

// parseUUID accepts the canonical 36-char form.
func parseUUID(s string) (pgtype.UUID, bool) {
	var u pgtype.UUID
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return u, false
	}
	var h [32]byte
	copy(h[0:8], s[0:8])
	copy(h[8:12], s[9:13])
	copy(h[12:16], s[14:18])
	copy(h[16:20], s[19:23])
	copy(h[20:32], s[24:36])
	if _, err := hex.Decode(u.Bytes[:], h[:]); err != nil {
		return pgtype.UUID{}, false
	}
	u.Valid = true
	return u, true
}

// Session identifies one connection that named a real target.
type Session struct {
	ID            string // NewID()
	StartedAt     time.Time
	ClientIP      netip.Addr
	ClientPort    int
	Target        string // routes.Route.Name
	RequestID     string // "" for static routes
	UserID        string // "" for static routes
	ClientVersion string // truncated to 128 bytes by the recorder
}

// Outcome values match ssh_gateway_sessions.outcome.
const (
	OutcomeClosed         = "closed"
	OutcomeAuthFailed     = "auth_failed"
	OutcomeRateLimited    = "rate_limited"
	OutcomePolicyDenied   = "policy_denied"
	OutcomeUpstreamFailed = "upstream_failed"
)

// outcomeOpen marks a session row whose Closed has not been written yet.
const outcomeOpen = "open"

// Counter names one ssh_gateway_stats column.
type Counter int

const (
	Connections Counter = iota
	RejectedBanned
	RejectedBusy
	HandshakeFailed
	UnknownTarget
	AuthFailed
	RateLimited
	PolicyDenied
	UpstreamFailed
	SessionsOpened
	BansCreated
	numCounters
)

// droppedEvents is the extra stats slot for events the recorder dropped.
const droppedEvents = numCounters

// statColumns are the ssh_gateway_stats columns by Counter, then
// droppedEvents.
var statColumns = [numCounters + 1]string{
	"connections", "rejected_banned", "rejected_busy", "handshake_failed",
	"unknown_target", "auth_failed", "rate_limited", "policy_denied",
	"upstream_failed", "sessions_opened", "bans_created", "dropped_events",
}

const (
	// queueSize bounds both the event channel and each pending backlog.
	queueSize     = 65536
	flushEvery    = time.Second
	flushAt       = 512
	purgeEvery    = time.Hour
	purgeBatch    = 5000
	maxStatMins   = 7 * 24 * 60
	finalFlushFor = 10 * time.Second
	maxVersion    = 128
)

// row is one ssh_gateway_sessions row waiting to be inserted.
type row struct {
	id             pgtype.UUID
	startedAt      time.Time
	authedAt       pgtype.Timestamptz
	endedAt        pgtype.Timestamptz
	clientIP       netip.Addr
	clientPort     int32
	target         string
	requestID      pgtype.UUID
	userID         pgtype.Text
	authMethod     pgtype.Text
	keyFingerprint pgtype.Text
	outcome        string
	authFailures   int16
	bytesIn        int64
	bytesOut       int64
	clientVersion  pgtype.Text
}

// closeRec finishes a row inserted by an earlier flush.
type closeRec struct {
	id                pgtype.UUID
	endedAt           time.Time
	bytesIn, bytesOut int64
}

// event is one queued producer call; exactly one field is set.
type event struct {
	row   *row
	close *closeRec
	ban   *policy.Ban
}

// Recorder implements policy.BanStore.
type Recorder struct {
	db     *pgxpool.Pool
	logger *log.Logger
	ch     chan event
	// counts are stats deltas not yet moved into a minute bucket.
	counts [numCounters + 1]atomic.Int64
	now    func() time.Time
	// flushGen increments after each flush that commits ban rows and invokes
	// onBansPersisted; callers sample FlushGen before ActiveBans.
	flushGen        atomic.Uint64
	onBansPersisted func([]policy.Ban, uint64)

	// Owned by the Run goroutine.
	inserts   []*row
	pendingBy map[pgtype.UUID]*row
	closes    []closeRec
	bans      []policy.Ban
	stats     map[time.Time]*[numCounters + 1]int64
	failing   bool
	lastErrAt time.Time
}

var _ policy.BanStore = (*Recorder)(nil)

func New(db *pgxpool.Pool, logger *log.Logger) *Recorder {
	return &Recorder{
		db:        db,
		logger:    logger,
		ch:        make(chan event, queueSize),
		now:       time.Now,
		pendingBy: map[pgtype.UUID]*row{},
		stats:     map[time.Time]*[numCounters + 1]int64{},
	}
}

// OnBansPersisted registers a callback run from the flush goroutine after a
// batch of ban rows commits, before FlushGen advances. Call before Run.
func (r *Recorder) OnBansPersisted(fn func([]policy.Ban, uint64)) {
	r.onBansPersisted = fn
}

// FlushGen returns the latest committed ban-flush generation. Sample it before
// calling ActiveBans so SyncBans knows which local bans were already visible to
// that database snapshot.
func (r *Recorder) FlushGen() uint64 {
	return r.flushGen.Load()
}

// Recover marks rows a previous process left 'open' as 'interrupted'. Call
// once before accepting connections.
func (r *Recorder) Recover(ctx context.Context) error {
	tag, err := r.db.Exec(ctx, `UPDATE ssh_gateway_sessions
		SET outcome = 'interrupted', ended_at = now() WHERE outcome = 'open'`)
	if err != nil {
		return err
	}
	if n := tag.RowsAffected(); n > 0 {
		r.logger.Printf("sshgw audit: marked %d sessions from a previous run interrupted", n)
	}
	return nil
}

// Run flushes queued events until ctx is done, then flushes once more and
// returns. It also purges rows past retention (sessions 90d, stats 30d,
// expired or lifted bans 90d) hourly, the first time right away.
func (r *Recorder) Run(ctx context.Context) {
	var purging sync.WaitGroup
	purging.Go(func() {
		t := time.NewTicker(purgeEvery)
		defer t.Stop()
		for {
			if err := r.purge(ctx); err != nil && ctx.Err() == nil {
				r.logger.Printf("sshgw audit: retention purge failed: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			r.drain()
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalFlushFor)
			r.flush(fctx)
			cancel()
			purging.Wait()
			return
		case ev := <-r.ch:
			r.apply(ev)
			// A failing database is retried on the tick, not per event.
			if !r.failing && r.pending() >= flushAt {
				r.flush(ctx)
			}
		case <-tick.C:
			r.flush(ctx)
		}
	}
}

func (r *Recorder) enqueue(ev event) {
	select {
	case r.ch <- ev:
	default:
		r.counts[droppedEvents].Add(1)
	}
}

// drain applies every queued event without blocking.
func (r *Recorder) drain() {
	for {
		select {
		case ev := <-r.ch:
			r.apply(ev)
		default:
			return
		}
	}
}

func (r *Recorder) pending() int { return len(r.inserts) + len(r.closes) + len(r.bans) }

// apply moves one event into the pending batch, dropping the oldest entry
// of a backlog that is full.
func (r *Recorder) apply(ev event) {
	switch {
	case ev.row != nil:
		if len(r.inserts) >= queueSize {
			delete(r.pendingBy, r.inserts[0].id)
			r.inserts[0] = nil
			r.inserts = r.inserts[1:]
			r.counts[droppedEvents].Add(1)
		}
		r.inserts = append(r.inserts, ev.row)
		if ev.row.outcome == outcomeOpen {
			r.pendingBy[ev.row.id] = ev.row
		}
	case ev.close != nil:
		// Opened and Closed in one batch become one 'closed' insert.
		if p := r.pendingBy[ev.close.id]; p != nil {
			p.outcome = OutcomeClosed
			p.endedAt = pgtype.Timestamptz{Time: ev.close.endedAt, Valid: true}
			p.bytesIn, p.bytesOut = ev.close.bytesIn, ev.close.bytesOut
			delete(r.pendingBy, ev.close.id)
			return
		}
		if len(r.closes) >= queueSize {
			r.closes = r.closes[1:]
			r.counts[droppedEvents].Add(1)
		}
		r.closes = append(r.closes, *ev.close)
	case ev.ban != nil:
		if len(r.bans) >= queueSize {
			r.bans = r.bans[1:]
			r.counts[droppedEvents].Add(1)
		}
		r.bans = append(r.bans, *ev.ban)
	}
}

// takeCounts moves the counter deltas into the current minute's bucket.
func (r *Recorder) takeCounts() {
	var d [numCounters + 1]int64
	nonzero := false
	for i := range d {
		if d[i] = r.counts[i].Swap(0); d[i] != 0 {
			nonzero = true
		}
	}
	if !nonzero {
		return
	}
	minute := r.now().UTC().Truncate(time.Minute)
	b := r.stats[minute]
	if b == nil {
		if len(r.stats) >= maxStatMins {
			oldest := minute
			for m := range r.stats {
				if m.Before(oldest) {
					oldest = m
				}
			}
			delete(r.stats, oldest)
		}
		b = new([numCounters + 1]int64)
		r.stats[minute] = b
	}
	for i := range d {
		b[i] += d[i]
	}
}

// flush writes the pending batch in one transaction; on error everything
// stays pending for the next tick.
func (r *Recorder) flush(ctx context.Context) {
	r.takeCounts()
	if r.pending() == 0 && len(r.stats) == 0 {
		return
	}
	err := r.write(ctx, false)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		// A commit whose reply was lost already stored some rows; insert
		// around them.
		err = r.write(ctx, true)
	}
	if err != nil {
		if !r.failing || r.now().Sub(r.lastErrAt) >= time.Minute {
			r.logger.Printf("sshgw audit: flush failed, keeping %d events for retry: %v", r.pending(), err)
			r.lastErrAt = r.now()
		}
		r.failing = true
		return
	}
	if r.failing {
		r.logger.Print("sshgw audit: flush recovered")
		r.failing = false
	}
	if len(r.bans) > 0 {
		next := r.flushGen.Load() + 1
		if r.onBansPersisted != nil {
			r.onBansPersisted(r.bans, next)
		}
		r.flushGen.Store(next)
	}
	clear(r.inserts)
	r.inserts = r.inserts[:0]
	clear(r.pendingBy)
	r.closes = r.closes[:0]
	r.bans = r.bans[:0]
	clear(r.stats)
}

var sessionColumns = []string{
	"id", "started_at", "authed_at", "ended_at", "client_ip", "client_port",
	"target", "request_id", "user_id", "auth_method", "key_fingerprint",
	"outcome", "auth_failures", "bytes_in", "bytes_out", "client_version",
}

func (rw *row) values() []any {
	return []any{
		rw.id, rw.startedAt, rw.authedAt, rw.endedAt, rw.clientIP, rw.clientPort,
		rw.target, rw.requestID, rw.userID, rw.authMethod, rw.keyFingerprint,
		rw.outcome, rw.authFailures, rw.bytesIn, rw.bytesOut, rw.clientVersion,
	}
}

func (r *Recorder) write(ctx context.Context, onConflict bool) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit
	if len(r.inserts) > 0 {
		if err := insertSessions(ctx, tx, r.inserts, onConflict); err != nil {
			return err
		}
	}
	if len(r.closes) > 0 {
		ids := make([]pgtype.UUID, len(r.closes))
		ended := make([]time.Time, len(r.closes))
		in := make([]int64, len(r.closes))
		out := make([]int64, len(r.closes))
		for i, c := range r.closes {
			ids[i], ended[i], in[i], out[i] = c.id, c.endedAt, c.bytesIn, c.bytesOut
		}
		if _, err := tx.Exec(ctx, `UPDATE ssh_gateway_sessions s
			SET outcome = 'closed', ended_at = u.ended_at, bytes_in = u.bytes_in, bytes_out = u.bytes_out
			FROM unnest($1::uuid[], $2::timestamptz[], $3::int8[], $4::int8[]) AS u(id, ended_at, bytes_in, bytes_out)
			WHERE s.id = u.id AND s.outcome = 'open'`, ids, ended, in, out); err != nil {
			return err
		}
	}
	if len(r.bans) > 0 {
		if err := insertBans(ctx, tx, r.bans); err != nil {
			return err
		}
	}
	for minute, d := range r.stats {
		if err := upsertStats(ctx, tx, minute, d); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func insertSessions(ctx context.Context, tx pgx.Tx, rows []*row, onConflict bool) error {
	if !onConflict {
		_, err := tx.CopyFrom(ctx, pgx.Identifier{"ssh_gateway_sessions"}, sessionColumns,
			pgx.CopyFromSlice(len(rows), func(i int) ([]any, error) { return rows[i].values(), nil }))
		return err
	}
	b := &pgx.Batch{}
	for _, rw := range rows {
		b.Queue(`INSERT INTO ssh_gateway_sessions (`+strings.Join(sessionColumns, ", ")+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (id) DO NOTHING`, rw.values()...)
	}
	return tx.SendBatch(ctx, b).Close()
}

func insertBans(ctx context.Context, tx pgx.Tx, bans []policy.Ban) error {
	n := len(bans)
	scope := make([]string, n)
	cidr := make([]pgtype.Text, n)
	reqID := make([]pgtype.UUID, n)
	reason := make([]string, n)
	failures := make([]int32, n)
	strike := make([]int16, n)
	createdBy := make([]string, n)
	createdAt := make([]time.Time, n)
	expiresAt := make([]time.Time, n)
	for i, b := range bans {
		scope[i], reason[i], createdBy[i] = b.Scope, b.Reason, b.CreatedBy
		if b.Scope == policy.ScopeIP {
			cidr[i] = pgtype.Text{String: b.Prefix.String(), Valid: true}
		} else {
			reqID[i], _ = parseUUID(b.RequestID)
		}
		failures[i] = int32(min(b.Failures, 1<<31-1))
		strike[i] = int16(min(b.Strike, 1<<15-1))
		createdAt[i], expiresAt[i] = b.CreatedAt, b.ExpiresAt
	}
	_, err := tx.Exec(ctx, `INSERT INTO ssh_gateway_bans
		(scope, cidr, request_id, reason, failures, strike, created_by, created_at, expires_at)
		SELECT u.scope, u.cidr::cidr, u.request_id, u.reason, u.failures, u.strike, u.created_by, u.created_at, u.expires_at
		FROM unnest($1::text[], $2::text[], $3::uuid[], $4::text[], $5::int4[], $6::int2[], $7::text[],
			$8::timestamptz[], $9::timestamptz[])
			AS u(scope, cidr, request_id, reason, failures, strike, created_by, created_at, expires_at)`,
		scope, cidr, reqID, reason, failures, strike, createdBy, createdAt, expiresAt)
	return err
}

var statsUpsert = func() string {
	var cols, vals, sets strings.Builder
	for i, c := range statColumns {
		cols.WriteString(", " + c)
		vals.WriteString(", $" + strconv.Itoa(i+2))
		if i > 0 {
			sets.WriteString(", ")
		}
		sets.WriteString(c + " = ssh_gateway_stats." + c + " + EXCLUDED." + c)
	}
	return "INSERT INTO ssh_gateway_stats (minute" + cols.String() + ") VALUES ($1" + vals.String() +
		") ON CONFLICT (minute) DO UPDATE SET " + sets.String()
}()

func upsertStats(ctx context.Context, tx pgx.Tx, minute time.Time, d *[numCounters + 1]int64) error {
	args := make([]any, 0, len(d)+1)
	args = append(args, minute)
	for _, v := range d {
		args = append(args, int32(min(v, 1<<31-1)))
	}
	_, err := tx.Exec(ctx, statsUpsert, args...)
	return err
}

// purge deletes rows past retention in small batches so no statement holds
// locks for long.
func (r *Recorder) purge(ctx context.Context) error {
	for _, q := range []string{
		`DELETE FROM ssh_gateway_sessions WHERE ctid IN (SELECT ctid FROM ssh_gateway_sessions
			WHERE started_at < now() - interval '90 days' LIMIT 5000)`,
		`DELETE FROM ssh_gateway_stats WHERE ctid IN (SELECT ctid FROM ssh_gateway_stats
			WHERE minute < now() - interval '30 days' LIMIT 5000)`,
		`DELETE FROM ssh_gateway_bans WHERE ctid IN (SELECT ctid FROM ssh_gateway_bans
			WHERE expires_at < now() - interval '90 days' OR lifted_at < now() - interval '90 days' LIMIT 5000)`,
	} {
		for {
			tag, err := r.db.Exec(ctx, q)
			if err != nil {
				return err
			}
			if tag.RowsAffected() < purgeBatch {
				break
			}
		}
	}
	return nil
}

// Opened records an authenticated session (outcome 'open'). method is
// "publickey" or "password"; fingerprint is "" for passwords.
func (r *Recorder) Opened(s Session, authedAt time.Time, method, fingerprint string) {
	rw, ok := r.newRow(s, outcomeOpen, method)
	if !ok {
		return
	}
	rw.authedAt = pgtype.Timestamptz{Time: authedAt, Valid: true}
	if fingerprint != "" {
		rw.keyFingerprint = pgtype.Text{String: truncateUTF8(clean(fingerprint), 128), Valid: true}
	}
	r.enqueue(event{row: rw})
}

// Closed finishes a session Opened earlier.
func (r *Recorder) Closed(id string, endedAt time.Time, bytesIn, bytesOut int64) {
	u, ok := parseUUID(id)
	if !ok {
		r.logger.Print("sshgw audit: Closed with a malformed session id; dropped")
		r.counts[droppedEvents].Add(1)
		return
	}
	r.enqueue(event{close: &closeRec{id: u, endedAt: endedAt, bytesIn: max(bytesIn, 0), bytesOut: max(bytesOut, 0)}})
}

// Failed records a connection to a real target that never opened a
// session. method is "" when no credential was tried.
func (r *Recorder) Failed(s Session, endedAt time.Time, outcome string, authFailures int, method string) {
	switch outcome {
	case OutcomeAuthFailed, OutcomeRateLimited, OutcomePolicyDenied, OutcomeUpstreamFailed:
	default:
		r.logger.Printf("sshgw audit: Failed with unknown outcome %q; dropped", outcome)
		r.counts[droppedEvents].Add(1)
		return
	}
	rw, ok := r.newRow(s, outcome, method)
	if !ok {
		return
	}
	rw.endedAt = pgtype.Timestamptz{Time: endedAt, Valid: true}
	rw.authFailures = int16(min(max(authFailures, 0), 1<<15-1))
	r.enqueue(event{row: rw})
}

// newRow validates s against the table's constraints so a bad event is
// dropped here instead of failing a whole batch later.
func (r *Recorder) newRow(s Session, outcome, method string) (*row, bool) {
	id, ok := parseUUID(s.ID)
	if !ok || !s.ClientIP.IsValid() || s.ClientPort < 0 || s.ClientPort > 65535 ||
		s.Target == "" || len(s.Target) > 64 || !utf8.ValidString(s.Target) {
		r.logger.Printf("sshgw audit: malformed %s session event; dropped", outcome)
		r.counts[droppedEvents].Add(1)
		return nil, false
	}
	rw := &row{
		id:         id,
		startedAt:  s.StartedAt,
		clientIP:   s.ClientIP.Unmap().WithZone(""),
		clientPort: int32(s.ClientPort),
		target:     s.Target,
		outcome:    outcome,
	}
	if s.RequestID != "" {
		rw.requestID, _ = parseUUID(s.RequestID)
	}
	if s.UserID != "" {
		rw.userID = pgtype.Text{String: clean(s.UserID), Valid: true}
	}
	if method == "publickey" || method == "password" {
		rw.authMethod = pgtype.Text{String: method, Valid: true}
	}
	if v := truncateUTF8(clean(s.ClientVersion), maxVersion); v != "" {
		rw.clientVersion = pgtype.Text{String: v, Valid: true}
	}
	return rw, true
}

// clean drops invalid UTF-8 and control characters (Postgres text rejects
// NUL; logs and UIs should never see escapes from a client string).
func clean(s string) string {
	ok := true
	for _, c := range s {
		if c == utf8.RuneError || unicode.IsControl(c) {
			ok = false
			break
		}
	}
	if ok {
		return s
	}
	var b strings.Builder
	for _, c := range strings.ToValidUTF8(s, "") {
		if !unicode.IsControl(c) {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Count adds n to the current minute's counter c. It never blocks or
// drops: deltas are attributed to the minute of the next flush (within a
// second).
func (r *Recorder) Count(c Counter, n int) {
	if c < 0 || c >= numCounters || n == 0 {
		return
	}
	r.counts[c].Add(int64(n))
}

// PersistBan queues a ban row (policy.BanStore) and counts BansCreated.
func (r *Recorder) PersistBan(b policy.Ban) {
	// Normalize to what the row will hold, then validate that against the
	// table's checks, so one bad ban never fails a whole flush.
	b.Reason = truncateUTF8(clean(b.Reason), 200)
	b.CreatedBy = clean(b.CreatedBy)
	b.Prefix = b.Prefix.Masked()
	b.CreatedAt = b.CreatedAt.Truncate(time.Microsecond)
	b.ExpiresAt = b.ExpiresAt.Truncate(time.Microsecond)
	valid := b.Reason != "" && b.CreatedBy != "" && b.ExpiresAt.After(b.CreatedAt)
	switch b.Scope {
	case policy.ScopeIP:
		valid = valid && b.Prefix.IsValid()
	case policy.ScopePassword:
		_, ok := parseUUID(b.RequestID)
		valid = valid && ok
	default:
		valid = false
	}
	if !valid {
		r.logger.Printf("sshgw audit: malformed %q ban; dropped", b.Scope)
		r.counts[droppedEvents].Add(1)
		return
	}
	b.Strike = max(b.Strike, 1)
	b.Failures = max(b.Failures, 0)
	r.counts[BansCreated].Add(1)
	r.enqueue(event{ban: &b})
}

const banColumns = `id, scope, cidr, request_id::text, reason, failures, strike, created_by, created_at, expires_at`

// ActiveBans reads bans not lifted and not expired.
func (r *Recorder) ActiveBans(ctx context.Context) ([]policy.Ban, error) {
	rows, err := r.db.Query(ctx, `SELECT `+banColumns+` FROM ssh_gateway_bans
		WHERE lifted_at IS NULL AND expires_at > now() ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []policy.Ban
	for rows.Next() {
		var (
			b      policy.Ban
			cidr   *netip.Prefix
			reqID  *string
			strike int16
		)
		if err := rows.Scan(&b.ID, &b.Scope, &cidr, &reqID, &b.Reason, &b.Failures, &strike,
			&b.CreatedBy, &b.CreatedAt, &b.ExpiresAt); err != nil {
			return nil, err
		}
		if cidr != nil {
			b.Prefix = *cidr
		}
		if reqID != nil {
			b.RequestID = *reqID
		}
		b.Strike = int(strike)
		out = append(out, b)
	}
	return out, rows.Err()
}

// StrikeCounts reads the number of IP bans per prefix created since since.
// Lifted bans are not counted: an operator lifting a ban says it was wrong.
func (r *Recorder) StrikeCounts(ctx context.Context, since time.Time) (map[netip.Prefix]int, error) {
	rows, err := r.db.Query(ctx, `SELECT cidr, count(*) FROM ssh_gateway_bans
		WHERE scope = 'ip' AND created_at >= $1 AND lifted_at IS NULL GROUP BY cidr`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[netip.Prefix]int{}
	for rows.Next() {
		var (
			p netip.Prefix
			n int
		)
		if err := rows.Scan(&p, &n); err != nil {
			return nil, err
		}
		out[p] = n
	}
	return out, rows.Err()
}
