package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/sshgw/internal/audit"
	"github.com/MjxOro/homehost/apps/sshgw/internal/policy"
	"github.com/MjxOro/homehost/apps/sshgw/internal/routes"
)

// wiringDB is a throwaway schema with apps/api/migrations applied.
func wiringDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL unset")
	}
	ctx := context.Background()
	b := make([]byte, 16)
	rand.Read(b)
	schema := "test_" + hex.EncodeToString(b)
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
		admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		admin.Close(context.Background())
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 4
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	files, err := filepath.Glob("../../../api/migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("migrations not found: %v", err)
	}
	slices.Sort(files)
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, string(src)); err != nil {
			t.Fatalf("%s: %v", filepath.Base(f), err)
		}
	}
	return db
}

// TestWiringWithRealComponents runs the gateway with the production route
// table, limiter and recorder and checks the rows the database ends up with.
func TestWiringWithRealComponents(t *testing.T) {
	t.Parallel()
	db := wiringDB(t)
	ctx := context.Background()
	logger := log.New(io.Discard, "", 0)

	rec := audit.New(db, logger)
	if err := rec.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	recCtx, recCancel := context.WithCancel(ctx)
	recDone := make(chan struct{})
	go func() { defer close(recDone); rec.Run(recCtx) }()
	limiter := policy.New(policy.DefaultConfig(), rec, time.Now)

	gwClient, gwHost, userKey := newSigner(t), newSigner(t), newSigner(t)
	box := newTestBox(t, gwClient.PublicKey())
	table := routes.NewTable()
	route := &routes.Route{
		Name:           "potluk-test",
		Addr:           box.addr(),
		UpstreamUser:   "root",
		AuthorizedKeys: map[string]struct{}{string(userKey.PublicKey().Marshal()): {}},
		HostKeys:       []ssh.PublicKey{box.hostKey.PublicKey()},
	}
	table.Set([]*routes.Route{route})

	gw, err := New(Config{HostKeys: []ssh.Signer{gwHost}, ClientKey: gwClient, NewID: audit.NewID, Logger: logger},
		table, limiter, rec)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- gw.Serve(ln) }()
	dial := func(auth ssh.AuthMethod) (*ssh.Client, error) {
		return ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
			User: route.Name, Auth: []ssh.AuthMethod{auth}, HostKeyCallback: ssh.FixedHostKey(gwHost.PublicKey()),
		})
	}

	c, err := dial(ssh.PublicKeys(userKey))
	if err != nil {
		t.Fatal(err)
	}
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := sess.Output("stderr"); string(out) != "out\n" || err == nil {
		t.Fatalf("exec: %q %v", out, err)
	}
	c.Close()
	if _, err := dial(ssh.PublicKeys(newSigner(t))); err == nil {
		t.Fatal("unknown key accepted")
	}
	// A session still live at shutdown is recorded as closed too.
	c2, err := dial(ssh.PublicKeys(userKey))
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	// The channel opens only once the box login is done and relaying.
	if _, err := c2.NewSession(); err != nil {
		t.Fatal(err)
	}

	gw.Shutdown()
	if err := <-served; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	recCancel()
	<-recDone

	rows, err := db.Query(ctx, `SELECT outcome, auth_method, key_fingerprint, auth_failures, bytes_in, bytes_out,
		request_id IS NULL AND user_id IS NULL, authed_at IS NOT NULL, ended_at IS NOT NULL
		FROM ssh_gateway_sessions WHERE target = $1 ORDER BY started_at, id`, route.Name)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		outcome               string
		method, fp            *string
		failures              int16
		in, out               int64
		static, authed, ended bool
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.outcome, &x.method, &x.fp, &x.failures, &x.in, &x.out, &x.static, &x.authed, &x.ended)
		return x, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("%d session rows, want 3: %+v", len(got), got)
	}
	fp := ssh.FingerprintSHA256(userKey.PublicKey())
	byOutcome := map[string][]row{}
	for _, r := range got {
		byOutcome[r.outcome] = append(byOutcome[r.outcome], r)
		if !r.static || !r.ended {
			t.Fatalf("row %+v", r)
		}
	}
	closed, failed := byOutcome[audit.OutcomeClosed], byOutcome[audit.OutcomeAuthFailed]
	if len(closed) != 2 || len(failed) != 1 {
		t.Fatalf("outcomes %+v", got)
	}
	for _, r := range closed {
		if !r.authed || r.method == nil || *r.method != "publickey" || r.fp == nil || *r.fp != fp {
			t.Fatalf("closed row %+v", r)
		}
	}
	if !slices.ContainsFunc(closed, func(r row) bool { return r.in == 0 && r.out == int64(len("out\nerr\n")) }) {
		t.Fatalf("no row carries the exec's byte counts: %+v", closed)
	}
	if f := failed[0]; f.authed || f.failures != 1 || f.method == nil || *f.method != "publickey" {
		t.Fatalf("failed row %+v", f)
	}

	var connections, opened, authFailed int
	if err := db.QueryRow(ctx, `SELECT coalesce(sum(connections),0), coalesce(sum(sessions_opened),0),
		coalesce(sum(auth_failed),0) FROM ssh_gateway_stats`).Scan(&connections, &opened, &authFailed); err != nil {
		t.Fatal(err)
	}
	if connections != 3 || opened != 2 || authFailed != 1 {
		t.Fatalf("stats connections %d opened %d auth_failed %d", connections, opened, authFailed)
	}
}
