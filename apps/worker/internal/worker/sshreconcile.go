package worker

import (
	"context"
	"strings"
	"sync"
	"time"
)

const (
	// sshReconcileEvery is how often running boxes are checked for a missing
	// or stale SSH baseline.
	sshReconcileEvery = 30 * time.Second
	// sshReconcileConcurrency bounds baseline runs at once.
	sshReconcileConcurrency = 4
	// sshReconcileBackoff skips a box whose baseline failed (agent down,
	// broken sshd) for a while instead of retrying it every round.
	sshReconcileBackoff = 5 * time.Minute
)

// sshBox is one running box whose SSH baseline is missing or stale.
type sshBox struct {
	req request
	// hostKeys is ssh_host_keys as selected: the store is skipped if it
	// changed meanwhile.
	hostKeys *string
}

// loadStaleSSHBoxes lists this env's running boxes without captured host
// keys or, with a gateway key configured, without that key installed (boxes
// from before the gateway, or after a key rotation).
func (w *Worker) loadStaleSSHBoxes(ctx context.Context) ([]sshBox, error) {
	rows, err := w.db.Query(ctx, `
		SELECT r.id::text, r.owner_id, r.subdomain, r.instance_name, r.ssh_host_keys
		FROM server_requests r
		WHERE r.status = 'running' AND r.instance_name IS NOT NULL
			AND (r.ssh_host_keys IS NULL
				OR ($2::text <> '' AND r.ssh_gateway_key IS DISTINCT FROM $2::text))
			AND `+envScope+`
		ORDER BY r.id
	`, w.cfg.BaseDomain, w.cfg.GatewayKey.Fingerprint)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sshBox
	for rows.Next() {
		var b sshBox
		if err := rows.Scan(&b.req.id, &b.req.ownerID, &b.req.subdomain, &b.req.instanceName, &b.hostKeys); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// storeReconciledSSH stores a reconcile run's host keys and gateway key
// unless the row moved on meanwhile (stopped, rebuilt, or re-captured by
// provisioning), so a stale run never overwrites fresher keys. Reports
// whether the row was updated.
func (w *Worker) storeReconciledSSH(ctx context.Context, b sshBox, hostKeys string) (bool, error) {
	tag, err := w.db.Exec(ctx, `
		UPDATE server_requests
		SET ssh_host_keys = $3, ssh_gateway_key = NULLIF($4::text, ''), updated_at = now()
		WHERE id = $1 AND status = 'running' AND instance_name = $2
			AND ssh_host_keys IS NOT DISTINCT FROM $5::text
	`, b.req.id, *b.req.instanceName, hostKeys, w.cfg.GatewayKey.Fingerprint, b.hostKeys)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// runSSHReconcile converts running boxes to the current SSH baseline right
// away and then every sshReconcileEvery until Shutdown. A box that fails is
// skipped for sshReconcileBackoff; the backoff lives in memory only.
func (w *Worker) runSSHReconcile(ctx context.Context) {
	backoff := map[string]time.Time{}
	for !w.shuttingDown() {
		if err := w.reconcileSSH(ctx, backoff); err != nil {
			w.log.Printf("ssh reconcile: %v", err)
		}
		w.sleep(sshReconcileEvery)
	}
}

// reconcileSSH runs one round. backoff maps request ids to the time their
// next attempt is allowed; it is only touched by the calling goroutine.
func (w *Worker) reconcileSSH(ctx context.Context, backoff map[string]time.Time) error {
	boxes, err := w.loadStaleSSHBoxes(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	for id, until := range backoff {
		if !now.Before(until) {
			delete(backoff, id)
		}
	}
	failed := make([]bool, len(boxes))
	sem := make(chan struct{}, sshReconcileConcurrency)
	var wg sync.WaitGroup
	for i, b := range boxes {
		if _, waiting := backoff[b.req.id]; waiting {
			continue
		}
		if w.shuttingDown() {
			break
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			failed[i] = !w.reconcileSSHBox(ctx, b)
		})
	}
	wg.Wait()
	until := time.Now().Add(sshReconcileBackoff)
	for i, b := range boxes {
		if failed[i] {
			backoff[b.req.id] = until
		}
	}
	return nil
}

// reconcileSSHBox applies the baseline to one box within sshBaselineTimeout
// and stores its keys. Logs one line per converted or failed box, never key
// material (errors quote guest output only up to the host key marker).
func (w *Worker) reconcileSSHBox(ctx context.Context, b sshBox) bool {
	ctx, cancel := context.WithTimeout(ctx, sshBaselineTimeout)
	defer cancel()
	hostKeys, err := w.applySSHBaseline(ctx, projectForReq(&b.req), *b.req.instanceName)
	if err == nil {
		var stored bool
		stored, err = w.storeReconciledSSH(ctx, b, hostKeys)
		if err == nil && stored {
			w.log.Printf("ssh reconcile: converted %s (%d host keys)", b.req.id, strings.Count(hostKeys, "\n")+1)
		}
	}
	if err != nil {
		msg := strings.Join(strings.Fields(err.Error()), " ")
		w.log.Printf("ssh reconcile: %s failed, retrying in %s: %s", b.req.id, sshReconcileBackoff, tail(msg, 500))
		return false
	}
	return true
}
