package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// imageMissingIncus fails every launch the way internal/incus does when the
// plan's baked image was never built.
type imageMissingIncus struct {
	Incus
}

func (imageMissingIncus) EnsureProject(context.Context, string) error { return nil }

func (imageMissingIncus) Delete(context.Context, string, string) error { return ErrNotFound }

func (imageMissingIncus) Launch(_ context.Context, _, name string, spec LaunchSpec) error {
	return fmt.Errorf("incus launch %s: image %s missing: %w", name, spec.Image, ErrImageMissing)
}

func TestProvisionFailsAtOnceWhenBakedImageMissing(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	o := fixture(t, db, "approved", nil)
	w := New(Config{ProvisionAttempts: 5, RoutesDir: os.TempDir()}, db, imageMissingIncus{}, nil, log.New(io.Discard, "", 0))
	j := &job{requestID: o.requestID, action: "provision", attempts: 1}
	if err := db.QueryRow(ctx, `INSERT INTO provision_jobs (request_id, action, status, attempts)
		VALUES ($1, 'provision', 'leased', 1) RETURNING id::text`, o.requestID).Scan(&j.id); err != nil {
		t.Fatal(err)
	}
	if err := w.handleProvision(ctx, j); err != nil {
		t.Fatal(err)
	}
	var status, lastError, requestStatus string
	if err := db.QueryRow(ctx, `SELECT status, last_error FROM provision_jobs WHERE id = $1`, j.id).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !strings.Contains(lastError, "homehost/ubuntu-24.04/container missing") {
		t.Fatalf("job = %s %q, want failed on the first attempt naming the image", status, lastError)
	}
	if err := db.QueryRow(ctx, `SELECT status FROM server_requests WHERE id = $1`, o.requestID).Scan(&requestStatus); err != nil {
		t.Fatal(err)
	}
	if requestStatus != "approved" {
		t.Fatalf("request status = %s, want approved", requestStatus)
	}
}

// bootingIncus launches every box straight to Running at a private IPv4
// and answers each guest script like a box would: baseline runs print
// hostKeyOutput after the marker.
type bootingIncus struct {
	Incus
	hostKeyOutput string

	mu      sync.Mutex
	spec    LaunchSpec
	scripts []string
}

func (*bootingIncus) EnsureProject(context.Context, string) error { return nil }

func (*bootingIncus) Delete(context.Context, string, string) error { return ErrNotFound }

func (f *bootingIncus) Launch(_ context.Context, _, _ string, spec LaunchSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spec = spec
	return nil
}

func (*bootingIncus) State(context.Context, string, string) (InstanceState, error) {
	return InstanceState{Status: "Running", IPv4: "10.0.0.9"}, nil
}

func (f *bootingIncus) Exec(_ context.Context, _, _ string, argv []string, _ time.Duration) ExecResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts = append(f.scripts, argv[len(argv)-1])
	code := 0
	return ExecResult{ExitCode: &code, Output: "Generating keys\n" + hostKeysMarker + "\n" + f.hostKeyOutput}
}

func TestProvisionStoresSSHAccess(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	gw, _ := testGatewayKey(t)
	ed, ec := ed25519Key(t), ecdsaKey(t)
	wantKeys := keyLine(ec) + "\n" + keyLine(ed)
	if keyLine(ed) < keyLine(ec) {
		wantKeys = keyLine(ed) + "\n" + keyLine(ec)
	}
	for _, tc := range []struct {
		name    string
		plan    string
		gateway GatewayKey
	}{
		{name: "container", plan: "container-small", gateway: gw},
		{name: "vm", plan: "vm-medium", gateway: gw},
		{name: "vm without gateway", plan: "vm-medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := fixture(t, db, "approved", nil)
			if _, err := db.Exec(ctx, `UPDATE server_requests SET plan_id = $2 WHERE id = $1`, o.requestID, tc.plan); err != nil {
				t.Fatal(err)
			}
			fake := &bootingIncus{hostKeyOutput: keyLine(ed) + " root@box\n" + keyLine(ec) + " root@box\n" + keyLine(ed) + " root@box\n"}
			w := New(Config{
				ProvisionAttempts: 5, RoutesDir: t.TempDir(), BootTimeout: 5 * time.Second, ReadyTimeout: time.Second,
				GatewayKey: tc.gateway, GatewaySourceIP: netip.MustParseAddr("10.0.0.1"),
			}, db, fake, nil, log.New(io.Discard, "", 0))
			var probed []string
			w.probeTCP = func(_ context.Context, host string, port int) bool {
				probed = append(probed, net.JoinHostPort(host, strconv.Itoa(port)))
				return true
			}
			j := &job{requestID: o.requestID, action: "provision", attempts: 1, timer: newPhaseTimer(0)}
			if err := db.QueryRow(ctx, `INSERT INTO provision_jobs (request_id, action, status, attempts)
				VALUES ($1, 'provision', 'leased', 1) RETURNING id::text`, o.requestID).Scan(&j.id); err != nil {
				t.Fatal(err)
			}
			if err := w.handleProvision(ctx, j); err != nil {
				t.Fatal(err)
			}

			var jobStatus, status string
			var lastError, password, hash, hostKeys, gatewayKey *string
			if err := db.QueryRow(ctx, `SELECT j.status, j.last_error, r.status, r.instance_password,
					r.ssh_password_hash, r.ssh_host_keys, r.ssh_gateway_key
				FROM provision_jobs j JOIN server_requests r ON r.id = j.request_id WHERE j.id = $1`, j.id).
				Scan(&jobStatus, &lastError, &status, &password, &hash, &hostKeys, &gatewayKey); err != nil {
				t.Fatal(err)
			}
			if jobStatus != "done" || status != "running" {
				t.Fatalf("job %s (%v), request %s; want done, running", jobStatus, deref(lastError), status)
			}
			if password == nil || len(*password) != 24 {
				t.Fatalf("instance_password = %v, want a fresh one-read password", password)
			}
			sum := sha256.Sum256([]byte(*password))
			if hash == nil || *hash != hex.EncodeToString(sum[:]) {
				t.Fatalf("ssh_password_hash = %v, want sha256 of the password", hash)
			}
			if hostKeys == nil || *hostKeys != wantKeys {
				t.Fatalf("ssh_host_keys = %v, want %q", hostKeys, wantKeys)
			}
			if (gatewayKey == nil) != (tc.gateway.Fingerprint == "") || (gatewayKey != nil && *gatewayKey != tc.gateway.Fingerprint) {
				t.Fatalf("ssh_gateway_key = %v, want %q", gatewayKey, tc.gateway.Fingerprint)
			}
			// v4-only host: sshd on the private address gates the baseline.
			if len(probed) == 0 || probed[0] != "10.0.0.9:22" {
				t.Fatalf("probed %v, want the private IPv4 port 22", probed)
			}

			// The box never sees the password, and the baseline runs last.
			guestInput := strings.Join(fake.scripts, "\n") + fake.spec.Config["user.user-data"]
			if strings.Contains(guestInput, *password) || strings.Contains(guestInput, "chpasswd") {
				t.Fatal("password reached the guest")
			}
			if len(fake.scripts) == 0 || fake.scripts[len(fake.scripts)-1] != w.sshBaseline {
				t.Fatalf("last guest script is not the baseline (%d scripts)", len(fake.scripts))
			}
			if tc.plan == "container-small" {
				if len(fake.scripts) != 2 || !strings.HasSuffix(fake.scripts[0], w.sshBaseline) {
					t.Fatal("container sshd setup must apply the baseline before the readiness gate")
				}
			} else if userData := fake.spec.Config["user.user-data"]; !strings.Contains(userData, "\nssh_pwauth: false\n") {
				t.Fatalf("vm user-data must disable password SSH:\n%s", userData)
			}
		})
	}
}

func TestProvisionFailsAttemptWithoutHostKeys(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	o := fixture(t, db, "approved", nil)
	fake := &bootingIncus{hostKeyOutput: "cat: '/etc/ssh/ssh_host_*_key.pub': No such file or directory\n"}
	w := New(Config{ProvisionAttempts: 5, RoutesDir: t.TempDir(), BootTimeout: 5 * time.Second, ReadyTimeout: time.Second},
		db, fake, nil, log.New(io.Discard, "", 0))
	w.probeTCP = func(context.Context, string, int) bool { return true }
	j := &job{requestID: o.requestID, action: "provision", attempts: 1, timer: newPhaseTimer(0)}
	if err := db.QueryRow(ctx, `INSERT INTO provision_jobs (request_id, action, status, attempts)
		VALUES ($1, 'provision', 'leased', 1) RETURNING id::text`, o.requestID).Scan(&j.id); err != nil {
		t.Fatal(err)
	}
	if err := w.handleProvision(ctx, j); err != nil {
		t.Fatal(err)
	}
	var jobStatus, status string
	var hostKeys *string
	if err := db.QueryRow(ctx, `SELECT j.status, r.status, r.ssh_host_keys
		FROM provision_jobs j JOIN server_requests r ON r.id = j.request_id WHERE j.id = $1`, j.id).
		Scan(&jobStatus, &status, &hostKeys); err != nil {
		t.Fatal(err)
	}
	if jobStatus != "queued" || status != "provisioning" || hostKeys != nil {
		t.Fatalf("job %s, request %s, keys %v; want the attempt requeued before running", jobStatus, status, hostKeys)
	}
}
