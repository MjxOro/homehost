package routes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"
)

func TestHandle(t *testing.T) {
	t.Parallel()
	for sub, want := range map[string]string{
		"web-matt-0123456789abcdef0123456789abcdef.homehost.risktozero.sh":  "web-matt-01234567",
		"srv-x-ffffffffffffffffffffffffffffffff.dev.homehost.risktozero.sh": "srv-x-ffffffff",
		"legacy-box.homehost.risktozero.sh":                                 "legacy-box",
		"a-0123456789ABCDEF0123456789abcdef.homehost.risktozero.sh":         "a-0123456789ABCDEF0123456789abcdef",
		"0123456789abcdef0123456789abcdef.homehost.risktozero.sh":           "0123456789abcdef0123456789abcdef",
		// Edge cases of `^(.+-)([0-9a-f]{32})$`.
		"-0123456789abcdef0123456789abcdef.x":   "-0123456789abcdef0123456789abcdef",
		"--0123456789abcdef0123456789abcdef.x":  "--01234567",
		"a-0123456789abcdef0123456789abcdef0.x": "a-0123456789abcdef0123456789abcdef0",
		"nodots":                                "nodots",
	} {
		if got := Handle(sub); got != want {
			t.Errorf("Handle(%q) = %q, want %q", sub, got, want)
		}
	}
}

func newKey(t testing.TB) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func keyLine(k ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

func hexID(t testing.TB) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func box(t testing.TB, id, sub string) boxRow {
	return boxRow{id: id, ownerID: "owner-" + id, subdomain: sub, ipv4: "10.0.0.7", hostKeys: keyLine(newKey(t)) + "\n"}
}

func lookupID(t *testing.T, s *snapshot, name string) string {
	t.Helper()
	r, ok := s.byName[name]
	if !ok {
		return ""
	}
	if r.RequestID == "" {
		return "static:" + r.Name
	}
	return r.RequestID
}

func TestBuildAliasesAndCollisions(t *testing.T) {
	t.Parallel()
	h1, h2 := "0123456789abcdef"+hexID(t)[:16], "0123456789abcdef"+hexID(t)[:16]
	rows := []boxRow{
		box(t, "a", "web-"+h1+".homehost.test"),
		box(t, "b", "web-"+h2+".homehost.test"), // same handle web-01234567 as a
		box(t, "c", "solo-"+hexID(t)+".homehost.test"),
		box(t, "d", "legacy.homehost.test"),
		box(t, "e", "potluk.homehost.test"),          // shadowed by static
		box(t, "f", "db-"+hexID(t)+".homehost.test"), // handle shadowed by static
		box(t, "g", "web-"+h1+".dev.homehost.test"),  // same label as a, other env
		box(t, "h", "x-feedfacefeedfacefeedfacefeedface.test"),
		box(t, "i", "x-feedface.test"), // its label equals h's handle
	}
	fHandle := Handle(rows[5].subdomain)
	statics := []*Route{{Name: "potluk"}, {Name: fHandle}}
	snap, notes := build(rows, statics)

	for name, want := range map[string]string{
		"web-01234567":                       "", // shared handle routes nowhere
		"web-" + h1:                          "", // label shared by a and g (two envs)
		"web-" + h2:                          "b",
		Handle(rows[2].subdomain):            "c",
		firstLabel(rows[2].subdomain):        "c",
		"legacy":                             "d",
		"potluk":                             "static:potluk",
		fHandle:                              "static:" + fHandle,
		firstLabel(rows[5].subdomain):        "f",
		"x-feedface":                         "i", // a full label beats a handle
		"x-feedfacefeedfacefeedfaceZZ":       "",
		"x-feedfacefeedfacefeedfacefeedface": "h",
	} {
		if got := lookupID(t, snap, name); got != want {
			t.Errorf("lookup %q = %q, want %q", name, got, want)
		}
	}
	// Every routed box is reachable under its Name.
	for name, r := range snap.byName {
		if snap.byName[r.Name] != r {
			t.Errorf("alias %q -> route %q, but Lookup(Name) differs", name, r.Name)
		}
	}
	if got := snap.byName["web-"+h2].Name; got != "web-"+h2 {
		t.Errorf("collided box b Name = %q, want its full label", got)
	}
	if got := snap.byName["legacy"].Name; got != "legacy" {
		t.Errorf("legacy Name = %q", got)
	}
	if got := snap.byName[Handle(rows[2].subdomain)].Name; got != Handle(rows[2].subdomain) {
		t.Errorf("c Name = %q, want handle", got)
	}
	// a and g share a label and a handle: unroutable. e is fully shadowed.
	// Routed: b c d f h i + 2 statics.
	if snap.n != 8 {
		t.Errorf("n = %d, want 8", snap.n)
	}
	if notes.staticCollisions != 2 {
		t.Errorf("static collisions = %d, want 2", notes.staticCollisions)
	}
	// web-01234567 (handle), web-<h1> (label), x-feedface (handle vs label).
	if notes.handleCollisions != 3 {
		t.Errorf("handle collisions = %d, want 3 (%v)", notes.handleCollisions, notes.warnings)
	}
}

func TestBoxToRoute(t *testing.T) {
	t.Parallel()
	hk1, hk2, user := newKey(t), newKey(t), newKey(t)
	pw := sha256.Sum256([]byte(hexID(t)))
	pwHex := hex.EncodeToString(pw[:])
	pub := keyLine(user) + " me@laptop"
	b := boxRow{id: "r1", ownerID: "u1", subdomain: "x.test", ipv4: "10.0.0.9",
		pubkey: &pub, passwordHash: &pwHex,
		hostKeys: keyLine(hk1) + "\n\nnot a key\n" + keyLine(hk2) + "\n"}
	r, warn := boxToRoute(&b)
	if r == nil {
		t.Fatal("route dropped")
	}
	if r.Addr != "10.0.0.9:22" || r.UpstreamUser != "root" || r.OwnerID != "u1" || r.RequestID != "r1" {
		t.Errorf("route = %+v", r)
	}
	if !r.HasPassword || r.PasswordHash != pw {
		t.Error("password hash not decoded")
	}
	if _, ok := r.AuthorizedKeys[string(user.Marshal())]; !ok || len(r.AuthorizedKeys) != 1 {
		t.Error("owner key missing")
	}
	if len(r.HostKeys) != 2 || !strings.Contains(warn, "1 invalid host key") {
		t.Errorf("host keys %d, warn %q", len(r.HostKeys), warn)
	}

	bad := "ssh-ed25519 AAAAnotbase64"
	b2 := b
	b2.pubkey = &bad
	r, warn = boxToRoute(&b2)
	if r == nil || r.AuthorizedKeys != nil || !r.HasPassword {
		t.Errorf("bad pubkey must leave a password route: %+v", r)
	}
	if strings.Contains(warn, bad) || !strings.Contains(warn, "r1") {
		t.Errorf("warning must name the row only: %q", warn)
	}

	for _, h := range []string{pwHex + "00", pwHex[:62], strings.Repeat("zz", 32), ""} {
		c := b
		c.passwordHash = &h
		r, warn := boxToRoute(&c)
		if r == nil || r.HasPassword || r.PasswordHash != [32]byte{} || !strings.Contains(warn, "keys only") {
			t.Errorf("hash of %d chars: %+v %q", len(h), r, warn)
		}
	}

	for name, mut := range map[string]func(*boxRow){
		"no host keys": func(b *boxRow) { b.hostKeys = "garbage\n" },
		"ipv6 addr":    func(b *boxRow) { b.ipv4 = "fd00::1" },
		"mapped v4":    func(b *boxRow) { b.ipv4 = "::ffff:10.0.0.1" },
		"not an ip":    func(b *boxRow) { b.ipv4 = "10.0.0.1:22" },
	} {
		c := b
		mut(&c)
		if r, _ := boxToRoute(&c); r != nil {
			t.Errorf("%s: route kept", name)
		}
	}
}

func TestParseStatic(t *testing.T) {
	t.Parallel()
	user, host := keyLine(newKey(t)), keyLine(newKey(t))
	entry := func(name, addr, u string, ak, hk []string) map[string]any {
		return map[string]any{"name": name, "addr": addr, "user": u, "authorizedKeys": ak, "hostKeys": hk}
	}
	enc := func(v any) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	good := entry("potluk-desmond", "10.0.0.26:22", "potluk", []string{user + " x"}, []string{host})
	rs, err := parseStatic(enc([]any{good}))
	if err != nil {
		t.Fatal(err)
	}
	r := rs[0]
	if r.Name != "potluk-desmond" || r.Addr != "10.0.0.26:22" || r.UpstreamUser != "potluk" ||
		r.HasPassword || r.RequestID != "" || len(r.AuthorizedKeys) != 1 || len(r.HostKeys) != 1 {
		t.Errorf("route = %+v", r)
	}
	if rs, err := parseStatic([]byte("[]")); err != nil || len(rs) != 0 {
		t.Errorf("empty list: %v %v", rs, err)
	}

	invalid := map[string][]byte{
		"not json":         []byte("{"),
		"object":           []byte(`{"name":"x"}`),
		"null":             []byte("null"),
		"trailing":         append(enc([]any{good}), []byte("[]")...),
		"trailing garbage": append(enc([]any{good}), []byte(" garbage")...),
		"unknown field":    []byte(`[{"name":"a","addr":"10.0.0.1:22","user":"u","authorizedKeys":["` + user + `"],"hostKeys":["` + host + `"],"password":"x"}]`),
		"upper name":       enc([]any{entry("Potluk", "10.0.0.1:22", "u", []string{user}, []string{host})}),
		"dash first":       enc([]any{entry("-x", "10.0.0.1:22", "u", []string{user}, []string{host})}),
		"long name":        enc([]any{entry(strings.Repeat("a", 64), "10.0.0.1:22", "u", []string{user}, []string{host})}),
		"hostname addr":    enc([]any{entry("a", "box.lan:22", "u", []string{user}, []string{host})}),
		"no port":          enc([]any{entry("a", "10.0.0.1", "u", []string{user}, []string{host})}),
		"port 0":           enc([]any{entry("a", "10.0.0.1:0", "u", []string{user}, []string{host})}),
		"bad user":         enc([]any{entry("a", "10.0.0.1:22", "u;rm", []string{user}, []string{host})}),
		"no keys":          enc([]any{entry("a", "10.0.0.1:22", "u", nil, []string{host})}),
		"no host keys":     enc([]any{entry("a", "10.0.0.1:22", "u", []string{user}, nil)}),
		"bad key":          enc([]any{entry("a", "10.0.0.1:22", "u", []string{"ssh-ed25519 nope"}, []string{host})}),
		"key options":      enc([]any{entry("a", "10.0.0.1:22", "u", []string{`from="1.2.3.4" ` + user}, []string{host})}),
		"two keys/line":    enc([]any{entry("a", "10.0.0.1:22", "u", []string{user + "\n" + host}, []string{host})}),
		"bad host key":     enc([]any{entry("a", "10.0.0.1:22", "u", []string{user}, []string{"x"})}),
		"duplicate name":   enc([]any{good, good}),
	}
	for name, data := range invalid {
		if _, err := parseStatic(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTableSet(t *testing.T) {
	t.Parallel()
	tb := NewTable()
	if _, ok := tb.Lookup("x"); ok || tb.Len() != 0 {
		t.Fatal("new table not empty")
	}
	r := &Route{Name: "x"}
	tb.Set([]*Route{r})
	if got, ok := tb.Lookup("x"); !ok || got != r || tb.Len() != 1 {
		t.Fatal("Set route not found")
	}
}

// Integration tests against the real schema (apps/api/migrations) in a
// throwaway Postgres schema. Skipped without TEST_DATABASE_URL.

func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL unset")
	}
	ctx := context.Background()
	schema := "test_" + hexID(t)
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

func uuid(t testing.TB) string {
	h := hexID(t)
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// addBox inserts an owner and a box; returns the request id.
func addBox(t *testing.T, db *pgxpool.Pool, subdomain, accountStatus, role, status string, ipv4, hostKeys, gatewayKey *string) string {
	t.Helper()
	ctx := context.Background()
	userID, reqID := uuid(t), uuid(t)
	if _, err := db.Exec(ctx, `INSERT INTO users (id, name, email, role, tier, account_status)
		VALUES ($1, 'Owner', $2, $3, 'nontechnical', $4)`, userID, userID+"@example.test", role, accountStatus); err != nil {
		t.Fatal(err)
	}
	pw := sha256.Sum256([]byte(reqID))
	if _, err := db.Exec(ctx, `INSERT INTO server_requests
		(id, owner_id, owner_name, name, plan_id, status, subdomain, cpu, memory_mb, disk_gb,
		 ipv4, ssh_password_hash, ssh_host_keys, ssh_gateway_key)
		VALUES ($1, $2, 'Owner', 'Gateway fixture', 'container-small', $3, $4, 1, 512, 10, $5, $6, $7, $8)`,
		reqID, userID, status, subdomain, ipv4, hex.EncodeToString(pw[:]), hostKeys, gatewayKey); err != nil {
		t.Fatal(err)
	}
	return reqID
}

func TestLoaderRefresh(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	fp := ssh.FingerprintSHA256(newKey(t))
	hk := new(keyLine(newKey(t)))
	ip := new("10.0.0.5")
	base := "homehost.test"
	sub := func(env string) string { return "box-" + hexID(t) + "." + env }

	routed := map[string]string{} // request id -> subdomain
	add := func(want bool, subdomain, acct, role, status string, ipv4, hostKeys, gkey *string) {
		id := addBox(t, db, subdomain, acct, role, status, ipv4, hostKeys, gkey)
		if want {
			routed[id] = subdomain
		}
	}
	add(true, sub(base), "approved", "member", "running", ip, hk, &fp)
	add(true, sub(base), "suspended", "operator", "running", ip, hk, &fp)     // operators always route
	add(true, base, "approved", "member", "running", ip, hk, &fp)             // apex label
	add(true, sub("dev."+base), "approved", "member", "running", ip, hk, &fp) // any depth, as the worker's envScope
	add(false, sub("other.test"), "approved", "member", "running", ip, hk, &fp)
	add(false, sub("x"+base), "approved", "member", "running", ip, hk, &fp) // suffix without a dot
	add(false, sub(base), "suspended", "member", "running", ip, hk, &fp)
	add(false, sub(base), "pending", "member", "running", ip, hk, &fp)
	add(false, sub(base), "approved", "member", "stopped", ip, hk, &fp)
	add(false, sub(base), "approved", "member", "running", nil, hk, &fp)
	add(false, sub(base), "approved", "member", "running", ip, nil, &fp)
	add(false, sub(base), "approved", "member", "running", ip, hk, nil)
	add(false, sub(base), "approved", "member", "running", ip, hk, new("SHA256:stale"))

	var logs strings.Builder
	logger := log.New(&logs, "", 0)
	table := NewTable()
	l := NewLoader(db, base, fp, "", table, logger)
	if err := l.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if table.Len() != len(routed) {
		t.Fatalf("Len = %d, want %d", table.Len(), len(routed))
	}
	for id, subdomain := range routed {
		r, ok := table.Lookup(Handle(subdomain))
		if !ok || r.RequestID != id || r.Addr != "10.0.0.5:22" || !r.HasPassword || len(r.HostKeys) != 1 {
			t.Errorf("box %s (%s): %+v %v", id, subdomain, r, ok)
		}
		if r2, ok := table.Lookup(firstLabel(subdomain)); !ok || r2 != r {
			t.Errorf("box %s: full label alias missing", id)
		}
	}
	if n := strings.Count(logs.String(), "routes ("); n != 1 {
		t.Errorf("summary logged %d times, want 1:\n%s", n, logs.String())
	}

	// An unchanged refresh neither swaps nor logs.
	before := table.snap.Load()
	if err := l.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if table.snap.Load() != before || strings.Count(logs.String(), "routes (") != 1 {
		t.Error("unchanged refresh swapped or logged")
	}

	// Unscoped gateway sees every env.
	all := NewTable()
	if err := NewLoader(db, "", fp, "", all, log.New(io.Discard, "", 0)).Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if all.Len() != len(routed)+2 {
		t.Errorf("unscoped Len = %d, want %d", all.Len(), len(routed)+2)
	}

	// Static routes: the apex box's label "homehost" is taken by a static
	// route; an invalid file keeps the previous snapshot.
	dir := t.TempDir()
	path := filepath.Join(dir, "static.json")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(fmt.Sprintf(`[{"name":"homehost","addr":"10.0.0.26:22","user":"potluk","authorizedKeys":[%q],"hostKeys":[%q]}]`,
		keyLine(newKey(t)), keyLine(newKey(t))))
	sl := NewLoader(db, base, fp, path, table, logger)
	if err := sl.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if r, ok := table.Lookup("homehost"); !ok || r.RequestID != "" || r.UpstreamUser != "potluk" {
		t.Errorf("static route did not win: %+v", r)
	}
	if !strings.Contains(logs.String(), "1 static name collisions") {
		t.Errorf("collision not logged:\n%s", logs.String())
	}
	good := table.snap.Load()
	write(`[{"name":"BAD"}]`)
	if err := sl.Refresh(ctx); err == nil {
		t.Fatal("invalid static file accepted")
	}
	if table.snap.Load() != good {
		t.Error("invalid static file replaced the snapshot")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := sl.Refresh(ctx); err == nil || table.snap.Load() != good {
		t.Error("missing static file must fail and keep the snapshot")
	}
}
