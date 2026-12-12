// Package routes is the gateway's username -> upstream table: running boxes
// from Postgres plus operator-defined static routes, swapped atomically so
// every lookup is one lock-free map read.
package routes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"
)

// Route is one target the gateway can log in to.
type Route struct {
	// Name is the canonical gateway username: the box handle (see Handle)
	// or the static route name. Logged as ssh_gateway_sessions.target.
	Name string
	// RequestID and OwnerID are "" for static routes.
	RequestID string
	OwnerID   string
	// Addr is the upstream "ip:port" (a box's private IPv4, port 22).
	Addr string
	// UpstreamUser is the account the gateway logs in as ("root" for boxes).
	UpstreamUser string
	// AuthorizedKeys holds string(pub.Marshal()) of every client key allowed
	// to use this route.
	AuthorizedKeys map[string]struct{}
	// PasswordHash is sha256 of the SSH password; valid only if HasPassword.
	PasswordHash [32]byte
	HasPassword  bool
	// HostKeys are the pinned upstream host keys; never empty.
	HostKeys []ssh.PublicKey
}

// Handle is the short gateway username of a box subdomain: the first DNS
// label, with a trailing `-<32 lowercase hex>` cut to its first 8 hex.
// Labels without that tail are returned whole. Mirrors sshGatewayHandle in
// packages/shared/src/ssh.ts.
func Handle(subdomain string) string {
	label := firstLabel(subdomain)
	// `^(.+-)([0-9a-f]{32})$`: at least one char before the dash.
	const tail = 33
	if len(label) < tail+1 || label[len(label)-tail] != '-' {
		return label
	}
	for i := len(label) - 32; i < len(label); i++ {
		c := label[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return label
		}
	}
	return label[:len(label)-24]
}

func firstLabel(subdomain string) string {
	if i := strings.IndexByte(subdomain, '.'); i >= 0 {
		return subdomain[:i]
	}
	return subdomain
}

// Table is the live route snapshot.
type Table struct {
	snap atomic.Pointer[snapshot]
}

type snapshot struct {
	byName map[string]*Route
	n      int
	// digest identifies the route set (and its build warnings) so an
	// unchanged refresh neither swaps nor logs.
	digest [32]byte
}

func NewTable() *Table {
	t := &Table{}
	t.snap.Store(&snapshot{byName: map[string]*Route{}})
	return t
}

// Lookup resolves a client-supplied username: a route's canonical Name, or
// for boxes also the full first DNS label of the subdomain. A short handle
// shared by two boxes resolves to nothing (their full labels still work).
// For every route r in the snapshot, Lookup(r.Name) returns r: a box whose
// handle collides is named by its full label instead.
func (t *Table) Lookup(user string) (*Route, bool) {
	r, ok := t.snap.Load().byName[user]
	return r, ok
}

// Len is the number of routes (not aliases) in the snapshot.
func (t *Table) Len() int {
	return t.snap.Load().n
}

// Set replaces the snapshot with rs indexed by Name only (no aliases); a
// later route with the same Name wins. Meant for callers that build routes
// themselves, such as gateway tests.
func (t *Table) Set(rs []*Route) {
	byName := make(map[string]*Route, len(rs))
	for _, r := range rs {
		byName[r.Name] = r
	}
	t.snap.Store(&snapshot{byName: byName, n: len(byName)})
}

// Loader refreshes a Table from Postgres and the static routes file.
type Loader struct {
	db           *pgxpool.Pool
	baseDomain   string
	gatewayKeyFP string
	staticPath   string
	table        *Table
	logger       *log.Logger
}

// NewLoader reads routes for boxes under baseDomain ("" = every box) that
// carry gatewayKeyFP (the SHA256 fingerprint of the gateway's client key) in
// server_requests.ssh_gateway_key. staticPath "" means no static routes.
func NewLoader(db *pgxpool.Pool, baseDomain, gatewayKeyFP, staticPath string, table *Table, logger *log.Logger) *Loader {
	return &Loader{
		db:           db,
		baseDomain:   baseDomain,
		gatewayKeyFP: gatewayKeyFP,
		staticPath:   staticPath,
		table:        table,
		logger:       logger,
	}
}

// boxQuery selects routable boxes: running with a private IPv4 and captured
// host keys, carrying the current gateway key, owned by an approved user (or
// an operator) as for managed-service routes, in this env (the worker's
// envScope with $1 = base domain).
const boxQuery = `
	SELECT r.id::text, r.owner_id, r.subdomain, r.ipv4, r.ssh_pubkey,
		r.ssh_password_hash, r.ssh_host_keys
	FROM server_requests r
	JOIN users u ON u.id = r.owner_id
	WHERE r.status = 'running' AND r.ipv4 IS NOT NULL AND r.ssh_host_keys IS NOT NULL
		AND r.ssh_gateway_key = $2::text
		AND (u.account_status = 'approved' OR u.role = 'operator')
		AND ($1::text = '' OR r.subdomain = $1::text
			OR right(r.subdomain, length($1::text) + 1) = '.' || $1::text)
	ORDER BY r.id`

// boxRow is one box read from server_requests.
type boxRow struct {
	id, ownerID, subdomain, ipv4 string
	pubkey, passwordHash         *string
	hostKeys                     string
}

// Refresh does one full read and swaps the snapshot. On error the previous
// snapshot stays live.
func (l *Loader) Refresh(ctx context.Context) error {
	var statics []*Route
	if l.staticPath != "" {
		data, err := os.ReadFile(l.staticPath)
		if err != nil {
			return fmt.Errorf("static routes: %w", err)
		}
		if statics, err = parseStatic(data); err != nil {
			return fmt.Errorf("static routes %s: %w", l.staticPath, err)
		}
	}
	rows, err := l.db.Query(ctx, boxQuery, l.baseDomain, l.gatewayKeyFP)
	if err != nil {
		return fmt.Errorf("load box routes: %w", err)
	}
	defer rows.Close()
	var boxes []boxRow
	for rows.Next() {
		var b boxRow
		if err := rows.Scan(&b.id, &b.ownerID, &b.subdomain, &b.ipv4, &b.pubkey, &b.passwordHash, &b.hostKeys); err != nil {
			return fmt.Errorf("load box routes: %w", err)
		}
		boxes = append(boxes, b)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("load box routes: %w", err)
	}
	snap, notes := build(boxes, statics)
	if old := l.table.snap.Load(); old.digest == snap.digest {
		return nil
	}
	l.table.snap.Store(snap)
	for _, n := range notes.warnings {
		l.logger.Print("sshgw routes: ", n)
	}
	l.logger.Printf("sshgw routes: %d routes (%d boxes, %d static), %d handle collisions, %d static name collisions",
		snap.n, snap.n-len(statics), len(statics), notes.handleCollisions, notes.staticCollisions)
	return nil
}

// Run refreshes every interval until ctx is done; errors are logged. It
// does not refresh at once: call Refresh before Run at startup.
func (l *Loader) Run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := l.Refresh(rctx)
			cancel()
			if err != nil && ctx.Err() == nil {
				l.logger.Printf("sshgw routes: refresh failed, keeping previous routes: %v", err)
			}
		}
	}
}

type buildNotes struct {
	warnings                           []string
	handleCollisions, staticCollisions int
}

// boxRoute pairs a built box route with the names it may claim.
type boxRoute struct {
	r             *Route
	handle, label string
}

// build turns rows into a snapshot. Precedence per name: static route, then
// a box's full label, then a box's handle; a label or handle claimed by two
// boxes maps to nothing. A box is named by its handle when that resolves to
// it, else by its label; a box left with neither is dropped.
func build(rows []boxRow, statics []*Route) (*snapshot, buildNotes) {
	var notes buildNotes
	boxes := make([]boxRoute, 0, len(rows))
	labels := make(map[string]int, len(rows))
	handles := make(map[string]int, len(rows))
	for i := range rows {
		r, warn := boxToRoute(&rows[i])
		if warn != "" {
			notes.warnings = append(notes.warnings, warn)
		}
		if r == nil {
			continue
		}
		b := boxRoute{r: r, handle: Handle(rows[i].subdomain), label: firstLabel(rows[i].subdomain)}
		labels[b.label]++
		handles[b.handle]++
		boxes = append(boxes, b)
	}
	byName := make(map[string]*Route, 2*len(boxes)+len(statics))
	for _, s := range statics {
		byName[s.Name] = s
	}
	collided := map[string]bool{}
	for _, b := range boxes {
		switch _, static := byName[b.label]; {
		case static:
			notes.staticCollisions++
			notes.warnings = append(notes.warnings, fmt.Sprintf("static route %q shadows box %s", b.label, b.r.RequestID))
		case labels[b.label] == 1:
			byName[b.label] = b.r
		case !collided[b.label]:
			// Same first label under two base domains (unscoped gateway).
			collided[b.label] = true
			notes.handleCollisions++
			notes.warnings = append(notes.warnings, fmt.Sprintf("label %q is shared by %d boxes", b.label, labels[b.label]))
		}
	}
	for _, b := range boxes {
		if b.handle == b.label {
			continue
		}
		if s, taken := byName[b.handle]; taken && s.RequestID == "" {
			notes.staticCollisions++
			notes.warnings = append(notes.warnings, fmt.Sprintf("static route %q shadows box %s", b.handle, b.r.RequestID))
			continue
		}
		if handles[b.handle] > 1 || labels[b.handle] > 0 || collided[b.handle] {
			if !collided[b.handle] {
				collided[b.handle] = true
				notes.handleCollisions++
				notes.warnings = append(notes.warnings, fmt.Sprintf("handle %q is shared; only full labels route", b.handle))
			}
			continue
		}
		byName[b.handle] = b.r
	}
	n := len(statics)
	for _, b := range boxes {
		switch {
		case byName[b.handle] == b.r:
			b.r.Name = b.handle
		case byName[b.label] == b.r:
			b.r.Name = b.label
		default:
			notes.warnings = append(notes.warnings, fmt.Sprintf("box %s has no free name; not routed", b.r.RequestID))
			continue
		}
		n++
	}
	snap := &snapshot{byName: byName, n: n}
	snap.digest = digest(byName, notes.warnings)
	return snap, notes
}

// boxToRoute builds a box's route, or nil when it cannot be routed. The
// warning names the row id only, never key material.
func boxToRoute(b *boxRow) (*Route, string) {
	addr, err := netip.ParseAddr(b.ipv4)
	if err != nil || !addr.Is4() {
		return nil, fmt.Sprintf("box %s: ipv4 is not an IPv4 address; not routed", b.id)
	}
	r := &Route{
		RequestID:    b.id,
		OwnerID:      b.ownerID,
		Addr:         netip.AddrPortFrom(addr, 22).String(),
		UpstreamUser: "root",
	}
	var warns []string
	hostKeys, bad := parseKeyLines(b.hostKeys)
	if len(hostKeys) == 0 {
		return nil, fmt.Sprintf("box %s: no valid host keys; not routed", b.id)
	}
	if bad > 0 {
		warns = append(warns, fmt.Sprintf("%d invalid host key lines ignored", bad))
	}
	r.HostKeys = hostKeys
	if b.pubkey != nil && strings.TrimSpace(*b.pubkey) != "" {
		if pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(*b.pubkey)); err == nil {
			r.AuthorizedKeys = map[string]struct{}{string(pub.Marshal()): {}}
		} else {
			warns = append(warns, "invalid ssh_pubkey; password only")
		}
	}
	if b.passwordHash != nil {
		// Length first: hex.Decode into the fixed array panics on longer
		// input.
		if h := *b.passwordHash; len(h) == 2*len(r.PasswordHash) {
			if _, err := hex.Decode(r.PasswordHash[:], []byte(h)); err == nil {
				r.HasPassword = true
			}
		}
		if !r.HasPassword {
			r.PasswordHash = [32]byte{}
			warns = append(warns, "invalid ssh_password_hash; keys only")
		}
	}
	if len(warns) == 0 {
		return r, ""
	}
	return r, fmt.Sprintf("box %s: %s", b.id, strings.Join(warns, "; "))
}

// parseKeyLines parses newline-separated authorized_keys-style lines,
// skipping blanks and counting lines that fail to parse.
func parseKeyLines(s string) (keys []ssh.PublicKey, bad int) {
	for line := range strings.Lines(s) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			bad++
			continue
		}
		keys = append(keys, pub)
	}
	return keys, bad
}

// digest hashes every name -> route mapping and the build warnings, in a
// stable order.
func digest(byName map[string]*Route, warnings []string) [32]byte {
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	var buf []byte
	field := func(s string) {
		buf = binary.AppendUvarint(buf[:0], uint64(len(s)))
		h.Write(buf)
		h.Write([]byte(s))
	}
	for _, name := range names {
		r := byName[name]
		field(name)
		field(r.Name)
		field(r.RequestID)
		field(r.OwnerID)
		field(r.Addr)
		field(r.UpstreamUser)
		if r.HasPassword {
			field(string(r.PasswordHash[:]))
		} else {
			field("")
		}
		keys := make([]string, 0, len(r.AuthorizedKeys))
		for k := range r.AuthorizedKeys {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		field(strconv.Itoa(len(keys)))
		for _, k := range keys {
			field(k)
		}
		field(strconv.Itoa(len(r.HostKeys)))
		for _, k := range r.HostKeys {
			field(string(k.Marshal()))
		}
	}
	field("warnings")
	for _, w := range warnings {
		field(w)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// staticRoute is one entry of the SSHGW_STATIC_ROUTES JSON file.
type staticRoute struct {
	Name           string   `json:"name"`
	Addr           string   `json:"addr"`
	User           string   `json:"user"`
	AuthorizedKeys []string `json:"authorizedKeys"`
	HostKeys       []string `json:"hostKeys"`
}

var (
	staticNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	unixUserRe   = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
)

// parseStatic validates the whole file; any invalid entry rejects it.
func parseStatic(data []byte) ([]*Route, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var entries []staticRoute
	if err := dec.Decode(&entries); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("trailing data after the route list")
	}
	if entries == nil {
		return nil, errors.New("want a JSON array of routes")
	}
	out := make([]*Route, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for i, e := range entries {
		r, err := staticToRoute(e)
		if err != nil {
			return nil, fmt.Errorf("route %d: %w", i, err)
		}
		if seen[r.Name] {
			return nil, fmt.Errorf("route %d: duplicate name %q", i, r.Name)
		}
		seen[r.Name] = true
		out = append(out, r)
	}
	return out, nil
}

func staticToRoute(e staticRoute) (*Route, error) {
	if !staticNameRe.MatchString(e.Name) {
		return nil, fmt.Errorf("name %q must match %s", e.Name, staticNameRe)
	}
	ap, err := netip.ParseAddrPort(e.Addr)
	if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" {
		return nil, fmt.Errorf("%s: addr must be ip:port", e.Name)
	}
	if !unixUserRe.MatchString(e.User) {
		return nil, fmt.Errorf("%s: user must match %s", e.Name, unixUserRe)
	}
	if len(e.AuthorizedKeys) == 0 {
		return nil, fmt.Errorf("%s: authorizedKeys required (static routes are keys only)", e.Name)
	}
	if len(e.HostKeys) == 0 {
		return nil, fmt.Errorf("%s: hostKeys required", e.Name)
	}
	r := &Route{
		Name:           e.Name,
		Addr:           netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()).String(),
		UpstreamUser:   e.User,
		AuthorizedKeys: make(map[string]struct{}, len(e.AuthorizedKeys)),
	}
	for j, k := range e.AuthorizedKeys {
		pub, err := parseOneKey(k)
		if err != nil {
			return nil, fmt.Errorf("%s: authorizedKeys[%d]: %w", e.Name, j, err)
		}
		r.AuthorizedKeys[string(pub.Marshal())] = struct{}{}
	}
	for j, k := range e.HostKeys {
		pub, err := parseOneKey(k)
		if err != nil {
			return nil, fmt.Errorf("%s: hostKeys[%d]: %w", e.Name, j, err)
		}
		r.HostKeys = append(r.HostKeys, pub)
	}
	return r, nil
}

// parseOneKey accepts exactly one "type base64 [comment]" line without
// authorized_keys options.
func parseOneKey(s string) (ssh.PublicKey, error) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, errors.New("must be a single line")
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	if err != nil {
		return nil, errors.New("not an OpenSSH public key")
	}
	if len(options) > 0 || len(rest) > 0 {
		return nil, errors.New("options are not supported")
	}
	return pub, nil
}
