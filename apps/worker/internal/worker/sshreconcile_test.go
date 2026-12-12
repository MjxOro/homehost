package worker

import (
	"context"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// sshBoxFixture is a request in the given status with instance name, host
// keys and gateway key set as given (nil leaves the column NULL).
func sshBoxFixture(t *testing.T, db *pgxpool.Pool, status string, instance, hostKeys, gatewayKey *string) owner {
	t.Helper()
	o := fixture(t, db, status, nil)
	if _, err := db.Exec(context.Background(), `
		UPDATE server_requests SET instance_name = $2, ssh_host_keys = $3, ssh_gateway_key = $4 WHERE id = $1`,
		o.requestID, instance, hostKeys, gatewayKey); err != nil {
		t.Fatal(err)
	}
	return o
}

func staleIDs(t *testing.T, w *Worker) []string {
	t.Helper()
	boxes, err := w.loadStaleSSHBoxes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(boxes))
	for i, b := range boxes {
		ids[i] = b.req.id
	}
	slices.Sort(ids)
	return ids
}

func sortedIDs(owners ...owner) []string {
	ids := make([]string, len(owners))
	for i, o := range owners {
		ids[i] = o.requestID
	}
	slices.Sort(ids)
	return ids
}

func TestLoadStaleSSHBoxes(t *testing.T) {
	db := testDB(t)
	const fp = "SHA256:current"
	keys := new("ssh-ed25519 AAAA")
	noKeys := sshBoxFixture(t, db, "running", new("req-a"), nil, nil)
	oldKey := sshBoxFixture(t, db, "running", new("req-b"), keys, new("SHA256:old"))
	noGatewayKey := sshBoxFixture(t, db, "running", new("req-c"), keys, nil)
	// Never selected: current gateway key, not running, no instance.
	sshBoxFixture(t, db, "running", new("req-d"), keys, new(fp))
	sshBoxFixture(t, db, "stopped", new("req-e"), nil, nil)
	sshBoxFixture(t, db, "running", nil, nil, nil)
	otherEnv := sshBoxFixture(t, db, "running", new("req-f"), nil, nil)
	if _, err := db.Exec(context.Background(), `UPDATE server_requests SET subdomain = $2 WHERE id = $1`,
		otherEnv.requestID, "ip-"+otherEnv.requestID+".other.example.test"); err != nil {
		t.Fatal(err)
	}

	newWorker := func(fp string) *Worker {
		return New(Config{BaseDomain: "lab.example.test", GatewayKey: GatewayKey{Line: "x\n", Fingerprint: fp}},
			db, nil, nil, log.New(io.Discard, "", 0))
	}
	if got, want := staleIDs(t, newWorker(fp)), sortedIDs(noKeys, oldKey, noGatewayKey); !slices.Equal(got, want) {
		t.Fatalf("with a gateway key: stale = %v, want %v", got, want)
	}
	// Without a gateway key only missing host keys count.
	if got, want := staleIDs(t, newWorker("")), sortedIDs(noKeys); !slices.Equal(got, want) {
		t.Fatalf("without a gateway key: stale = %v, want %v", got, want)
	}
	all := New(Config{}, db, nil, nil, log.New(io.Discard, "", 0))
	if got, want := staleIDs(t, all), sortedIDs(noKeys, otherEnv); !slices.Equal(got, want) {
		t.Fatalf("unscoped: stale = %v, want %v", got, want)
	}
}

// baselineIncus answers baseline runs per instance: a scripted output, or
// a nonzero exit for instances in fail.
type baselineIncus struct {
	Incus
	output string
	fail   map[string]bool

	mu      sync.Mutex
	targets []string
	scripts []string
}

func (f *baselineIncus) Exec(_ context.Context, project, name string, argv []string, _ time.Duration) ExecResult {
	f.mu.Lock()
	f.targets = append(f.targets, project+"/"+name)
	f.scripts = append(f.scripts, argv[len(argv)-1])
	f.mu.Unlock()
	code := 0
	if f.fail[name] {
		code = 1
		return ExecResult{ExitCode: &code, Output: "sshd: bad config\n"}
	}
	return ExecResult{ExitCode: &code, Output: f.output}
}

func (f *baselineIncus) runs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.targets)
	slices.Sort(out)
	return out
}

func (f *baselineIncus) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.targets, f.scripts = nil, nil
}

func sshColumns(t *testing.T, db *pgxpool.Pool, requestID string) (hostKeys, gatewayKey *string) {
	t.Helper()
	if err := db.QueryRow(context.Background(),
		`SELECT ssh_host_keys, ssh_gateway_key FROM server_requests WHERE id = $1`, requestID).
		Scan(&hostKeys, &gatewayKey); err != nil {
		t.Fatal(err)
	}
	return hostKeys, gatewayKey
}

func TestReconcileSSHConvertsAndBacksOff(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	gw, _ := testGatewayKey(t)
	host := ed25519Key(t)
	ok := sshBoxFixture(t, db, "running", new("req-ok"), nil, nil)
	broken := sshBoxFixture(t, db, "running", new("req-broken"), nil, nil)
	fake := &baselineIncus{
		output: "Reloading\n" + hostKeysMarker + "\n" + keyLine(host) + " root@box\n",
		fail:   map[string]bool{"req-broken": true},
	}
	var logs strings.Builder
	w := New(Config{GatewayKey: gw}, db, fake, nil, log.New(&logs, "", 0))
	backoff := map[string]time.Time{}

	if err := w.reconcileSSH(ctx, backoff); err != nil {
		t.Fatal(err)
	}
	want := []string{"tenant-" + broken.userID + "/req-broken", "tenant-" + ok.userID + "/req-ok"}
	slices.Sort(want)
	if got := fake.runs(); !slices.Equal(got, want) {
		t.Fatalf("baseline runs = %v, want %v", got, want)
	}
	for _, script := range fake.scripts {
		if script != w.sshBaseline {
			t.Fatal("reconcile must run the configured baseline script")
		}
	}
	hostKeys, gatewayKey := sshColumns(t, db, ok.requestID)
	if hostKeys == nil || *hostKeys != keyLine(host) || gatewayKey == nil || *gatewayKey != gw.Fingerprint {
		t.Fatalf("converted box stored keys %v / gateway %v", hostKeys, gatewayKey)
	}
	if hostKeys, gatewayKey := sshColumns(t, db, broken.requestID); hostKeys != nil || gatewayKey != nil {
		t.Fatalf("failed box stored keys %v / gateway %v", hostKeys, gatewayKey)
	}
	if until, waiting := backoff[broken.requestID]; !waiting || time.Until(until) < sshReconcileBackoff-time.Minute {
		t.Fatalf("failed box backoff = %v (%v)", until, waiting)
	}
	if _, waiting := backoff[ok.requestID]; waiting {
		t.Fatal("converted box must not back off")
	}
	out := logs.String()
	if !strings.Contains(out, "converted "+ok.requestID+" (1 host keys)") || strings.Contains(out, keyLine(host)) ||
		strings.Contains(out, strings.Fields(gw.Line)[2]) {
		t.Fatalf("log = %q", out)
	}
	if strings.Count(out, "\n") != 2 {
		t.Fatalf("want one log line per box, got %q", out)
	}

	// Converted boxes drop out; the failed one waits out its backoff.
	fake.reset()
	if err := w.reconcileSSH(ctx, backoff); err != nil {
		t.Fatal(err)
	}
	if got := fake.runs(); len(got) != 0 {
		t.Fatalf("second round ran %v, want nothing", got)
	}
	backoff[broken.requestID] = time.Now().Add(-time.Second)
	if err := w.reconcileSSH(ctx, backoff); err != nil {
		t.Fatal(err)
	}
	if got := fake.runs(); !slices.Equal(got, []string{"tenant-" + broken.userID + "/req-broken"}) {
		t.Fatalf("after the backoff ran %v, want the failed box again", got)
	}
}

func TestStoreReconciledSSHSkipsMovedRows(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	w := New(Config{GatewayKey: GatewayKey{Line: "x\n", Fingerprint: "SHA256:new"}}, db, nil, nil, log.New(io.Discard, "", 0))
	for _, tc := range []struct {
		name  string
		move  string
		store bool
	}{
		{name: "unchanged", store: true},
		{name: "keys captured meanwhile", move: `ssh_host_keys = 'ssh-ed25519 FRESH'`},
		{name: "stopped meanwhile", move: `status = 'stopped'`},
		{name: "rebuilt meanwhile", move: `instance_name = 'req-other'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := sshBoxFixture(t, db, "running", new("req-"+uuid()[:8]), nil, nil)
			boxes, err := w.loadStaleSSHBoxes(ctx)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(boxes, func(b sshBox) bool { return b.req.id == o.requestID })
			if i < 0 {
				t.Fatal("box not selected")
			}
			if tc.move != "" {
				if _, err := db.Exec(ctx, fmt.Sprintf(`UPDATE server_requests SET %s WHERE id = $1`, tc.move), o.requestID); err != nil {
					t.Fatal(err)
				}
			}
			stored, err := w.storeReconciledSSH(ctx, boxes[i], "ssh-ed25519 STALE")
			if err != nil {
				t.Fatal(err)
			}
			if stored != tc.store {
				t.Fatalf("stored = %v, want %v", stored, tc.store)
			}
			hostKeys, _ := sshColumns(t, db, o.requestID)
			if tc.store != (hostKeys != nil && *hostKeys == "ssh-ed25519 STALE") {
				t.Fatalf("host keys = %v after store %v", hostKeys, stored)
			}
		})
	}
}
