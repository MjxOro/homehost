package worker

import (
	"context"
	"io"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const appTestBase = "lab.example.test"

// appBox is a running box with an approved owner; tweak it per case.
func appBox(t *testing.T, db *pgxpool.Pool, ipv4 string) owner {
	t.Helper()
	o := fixture(t, db, "running", nil)
	if _, err := db.Exec(context.Background(), `UPDATE server_requests SET ipv4 = $2 WHERE id = $1`, o.requestID, ipv4); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(context.Background(), `UPDATE users SET account_status = 'approved' WHERE id = $1`, o.userID); err != nil {
		t.Fatal(err)
	}
	return o
}

// appService inserts a service (port may be nil) and returns id and hostname.
func appService(t *testing.T, db *pgxpool.Pool, o owner, name string, port *int) (id, hostname string) {
	t.Helper()
	err := db.QueryRow(context.Background(), `INSERT INTO services
		(request_id, user_id, name, kind, runtime, repo_url, start_command, port)
		VALUES ($1, $2, $3, 'git', 'node', 'https://example.test/r.git', 'node .', $4)
		RETURNING id::text, hostname`, o.requestID, o.userID, name, port).Scan(&id, &hostname)
	if err != nil {
		t.Fatal(err)
	}
	return id, hostname
}

func appDomainRow(t *testing.T, db *pgxpool.Pool, o owner, serviceID, hostname, status string) string {
	t.Helper()
	var id string
	err := db.QueryRow(context.Background(), `INSERT INTO service_domains
		(service_id, user_id, hostname, verify_token, status) VALUES ($1, $2, $3, 'tok', $4)
		RETURNING id::text`, serviceID, o.userID, hostname, status).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func readRoutes(t *testing.T, dir string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "apps-test.yml"))
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

func TestSyncAppRoutesInclusionRules(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	dir := t.TempDir()
	w := New(Config{Env: "test", BaseDomain: appTestBase, RoutesDir: dir}, db, nil, nil, log.New(io.Discard, "", 0))

	good := appBox(t, db, "10.1.2.3")
	goodID, goodHost := appService(t, db, good, "web", new(8080))
	pendingID := appDomainRow(t, db, good, goodID, "pending.example.org", "pending")
	activeID := appDomainRow(t, db, good, goodID, "active.example.org", "active")
	noPortID, _ := appService(t, db, good, "noport", nil)

	stopped := appBox(t, db, "10.9.9.1")
	stoppedID, _ := appService(t, db, stopped, "web", new(3000))
	if _, err := db.Exec(ctx, `UPDATE server_requests SET status = 'stopped' WHERE id = $1`, stopped.requestID); err != nil {
		t.Fatal(err)
	}

	noIP := appBox(t, db, "10.9.9.4")
	noIPID, _ := appService(t, db, noIP, "web", new(3000))
	if _, err := db.Exec(ctx, `UPDATE server_requests SET ipv4 = NULL WHERE id = $1`, noIP.requestID); err != nil {
		t.Fatal(err)
	}

	suspended := appBox(t, db, "10.9.9.2")
	suspendedID, _ := appService(t, db, suspended, "web", new(3000))
	if _, err := db.Exec(ctx, `UPDATE users SET account_status = 'suspended' WHERE id = $1`, suspended.userID); err != nil {
		t.Fatal(err)
	}

	operator := appBox(t, db, "10.8.8.8")
	operatorID, _ := appService(t, db, operator, "web", new(4000))
	if _, err := db.Exec(ctx, `UPDATE users SET account_status = 'suspended', role = 'operator' WHERE id = $1`, operator.userID); err != nil {
		t.Fatal(err)
	}

	other := appBox(t, db, "10.9.9.3")
	if _, err := db.Exec(ctx, `UPDATE server_requests SET subdomain = $2 WHERE id = $1`,
		other.requestID, "ip-"+other.requestID+".other.example.test"); err != nil {
		t.Fatal(err)
	}
	otherID, _ := appService(t, db, other, "web", new(3000))

	if err := w.syncAppRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	got, ok := readRoutes(t, dir)
	if !ok {
		t.Fatal("routes file not written")
	}
	for _, want := range []string{
		"app-" + goodID + ":", "app-" + goodID + "-http:",
		"Host(`" + goodHost + "`)",
		"http://10.1.2.3:8080",
		"certResolver: letsencrypt\n",
		"appdomain-" + activeID + ":", "appdomain-" + activeID + "-http:",
		"Host(`active.example.org`)",
		"certResolver: letsencrypt-http",
		"app-test-https-redirect",
		"app-" + operatorID + ":", "http://10.8.8.8:4000",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("routes missing %q:\n%s", want, got)
		}
	}
	for _, absent := range []string{
		pendingID, "pending.example.org", noPortID, stoppedID, noIPID, suspendedID, otherID,
		"10.9.9.1", "10.9.9.2", "10.9.9.3", "10.9.9.4",
	} {
		if strings.Contains(got, absent) {
			t.Errorf("routes must not contain %q:\n%s", absent, got)
		}
	}
}

func TestSyncAppRoutesRemovesFileWhenEmptyAndSkipsUnchangedWrites(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	dir := t.TempDir()
	w := New(Config{Env: "test", BaseDomain: appTestBase, RoutesDir: dir}, db, nil, nil, log.New(io.Discard, "", 0))

	if err := w.syncAppRoutes(ctx); err != nil {
		t.Fatalf("empty sync with no file: %v", err)
	}
	if _, ok := readRoutes(t, dir); ok {
		t.Fatal("file written with no routes")
	}

	o := appBox(t, db, "10.1.2.3")
	id, _ := appService(t, db, o, "web", new(8080))
	if err := w.syncAppRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "apps-test.yml")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", before.Mode().Perm())
	}
	// Make a rewrite detectable even on coarse mtime clocks.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	before, _ = os.Stat(file)
	if err := w.syncAppRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Error("unchanged sync rewrote the file")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("routes dir has %d entries, want only the route file", len(entries))
	}

	if _, err := db.Exec(ctx, `UPDATE services SET port = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := w.syncAppRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := readRoutes(t, dir); ok {
		t.Error("file kept after the last route went away")
	}
	if err := w.syncAppRoutes(ctx); err != nil {
		t.Fatalf("second empty sync: %v", err)
	}
}

func appWebBox(t *testing.T, db *pgxpool.Pool, o owner, hostname string, port int) {
	t.Helper()
	if _, err := db.Exec(context.Background(),
		`UPDATE server_requests SET web_hostname = $2, web_port = $3 WHERE id = $1`,
		o.requestID, hostname, port); err != nil {
		t.Fatal(err)
	}
}

func TestSyncAppRoutesBoxWebRoutes(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	dir := t.TempDir()
	w := New(Config{Env: "test", BaseDomain: appTestBase, RoutesDir: dir}, db, nil, nil, log.New(io.Discard, "", 0))

	good := appBox(t, db, "10.1.2.3")
	appWebBox(t, db, good, "potluk-staging.lab.example.test", 8080)

	stopped := appBox(t, db, "10.9.9.1")
	appWebBox(t, db, stopped, "stopped.lab.example.test", 8080)
	if _, err := db.Exec(ctx, `UPDATE server_requests SET status = 'stopped' WHERE id = $1`, stopped.requestID); err != nil {
		t.Fatal(err)
	}

	noIP := appBox(t, db, "10.9.9.4")
	appWebBox(t, db, noIP, "noip.lab.example.test", 8080)
	if _, err := db.Exec(ctx, `UPDATE server_requests SET ipv4 = NULL WHERE id = $1`, noIP.requestID); err != nil {
		t.Fatal(err)
	}

	suspended := appBox(t, db, "10.9.9.2")
	appWebBox(t, db, suspended, "suspended.lab.example.test", 8080)
	if _, err := db.Exec(ctx, `UPDATE users SET account_status = 'suspended' WHERE id = $1`, suspended.userID); err != nil {
		t.Fatal(err)
	}

	operator := appBox(t, db, "10.8.8.8")
	appWebBox(t, db, operator, "operator.lab.example.test", 4000)
	if _, err := db.Exec(ctx, `UPDATE users SET account_status = 'suspended', role = 'operator' WHERE id = $1`, operator.userID); err != nil {
		t.Fatal(err)
	}

	other := appBox(t, db, "10.9.9.3")
	appWebBox(t, db, other, "other.other.example.test", 8080)
	if _, err := db.Exec(ctx, `UPDATE server_requests SET subdomain = $2 WHERE id = $1`,
		other.requestID, "ip-"+other.requestID+".other.example.test"); err != nil {
		t.Fatal(err)
	}

	noPort := appBox(t, db, "10.9.9.5")
	appWebBox(t, db, noPort, "noport.lab.example.test", 8080)
	if _, err := db.Exec(ctx, `UPDATE server_requests SET web_port = NULL, web_hostname = NULL WHERE id = $1`, noPort.requestID); err != nil {
		t.Fatal(err)
	}

	if err := w.syncAppRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	got, ok := readRoutes(t, dir)
	if !ok {
		t.Fatal("routes file not written")
	}
	for _, want := range []string{
		"box-" + good.requestID + ":",
		"box-" + good.requestID + "-http:",
		"Host(`potluk-staging.lab.example.test`)",
		"http://10.1.2.3:8080",
		"certResolver: letsencrypt\n",
		"app-test-https-redirect",
		"box-" + operator.requestID + ":",
		"http://10.8.8.8:4000",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("routes missing %q:\n%s", want, got)
		}
	}
	for _, absent := range []string{
		stopped.requestID, noIP.requestID, suspended.requestID, other.requestID, noPort.requestID,
		"stopped.lab.example.test", "noip.lab.example.test", "suspended.lab.example.test",
		"other.other.example.test", "noport.lab.example.test",
		"10.9.9.1", "10.9.9.2", "10.9.9.3", "10.9.9.4", "10.9.9.5",
	} {
		if strings.Contains(got, absent) {
			t.Errorf("routes must not contain %q:\n%s", absent, got)
		}
	}
}

func TestSyncAppRoutesEnforcesTenantCIDRAndExcludesGateway(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	dir := t.TempDir()
	w := New(Config{
		Env:             "test",
		BaseDomain:      appTestBase,
		RoutesDir:       dir,
		TenantCIDR:      netip.MustParsePrefix("10.20.0.0/24"),
		GatewaySourceIP: netip.MustParseAddr("10.20.0.1"),
	}, db, nil, nil, log.New(io.Discard, "", 0))

	okBox := appBox(t, db, "10.20.0.42")
	okID, _ := appService(t, db, okBox, "web", new(8080))
	gwID, _ := appService(t, db, appBox(t, db, "10.20.0.1"), "gw", new(8080))
	outID, _ := appService(t, db, appBox(t, db, "10.99.0.5"), "out", new(8080))
	loID, _ := appService(t, db, appBox(t, db, "127.0.0.1"), "lo", new(8080))
	llID, _ := appService(t, db, appBox(t, db, "169.254.169.254"), "ll", new(8080))

	if err := w.syncAppRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	got, ok := readRoutes(t, dir)
	if !ok {
		t.Fatal("routes file not written")
	}
	if !strings.Contains(got, "app-"+okID+":") || !strings.Contains(got, "http://10.20.0.42:8080") {
		t.Fatalf("expected in-CIDR service missing:\n%s", got)
	}
	for _, absent := range []string{gwID, outID, loID, llID, "10.20.0.1", "10.99.0.5", "127.0.0.1", "169.254.169.254"} {
		if strings.Contains(got, absent) {
			t.Errorf("routes must not contain %q:\n%s", absent, got)
		}
	}
}
