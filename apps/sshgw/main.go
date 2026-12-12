// Command homehost-sshgw is the public SSH gateway: `ssh <box>@ssh.<base>`
// reaches every box from IPv4 or IPv6. It runs under systemd on the host
// (unit homehost-sshgw) with the repo checkout as its working directory.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/sshgw/internal/audit"
	"github.com/MjxOro/homehost/apps/sshgw/internal/gateway"
	"github.com/MjxOro/homehost/apps/sshgw/internal/policy"
	"github.com/MjxOro/homehost/apps/sshgw/internal/routes"
)

const (
	routeRefreshEvery = 5 * time.Second
	banSyncEvery      = 5 * time.Second
	sweepEvery        = 30 * time.Second
)

func main() {
	logger := log.New(os.Stderr, "", 0)
	if err := run(logger); err != nil {
		logger.Fatal(err)
	}
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// loadKey reads an unencrypted OpenSSH private key (ed25519 or RSA).
func loadKey(env, path string) (ssh.Signer, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: key file %s does not exist (create it with: ssh-keygen -t ed25519 -N '' -f %s)", env, path, path)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", env, err)
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %s: %w", env, path, err)
	}
	switch t := signer.PublicKey().Type(); t {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoRSA:
	default:
		return nil, fmt.Errorf("%s: %s: unsupported key type %s (use ed25519 or rsa)", env, path, t)
	}
	return signer, nil
}

func run(logger *log.Logger) error {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	listenAddrs := splitList(envOr("SSHGW_LISTEN", ":2222"))
	if len(listenAddrs) == 0 {
		return errors.New("SSHGW_LISTEN: no addresses")
	}
	var hostKeys []ssh.Signer
	for _, path := range splitList(envOr("SSHGW_HOST_KEYS", "infra/private/sshgw/host_ed25519")) {
		k, err := loadKey("SSHGW_HOST_KEYS", path)
		if err != nil {
			return err
		}
		hostKeys = append(hostKeys, k)
	}
	if len(hostKeys) == 0 {
		return errors.New("SSHGW_HOST_KEYS: no key files")
	}
	clientKey, err := loadKey("SSHGW_CLIENT_KEY", envOr("SSHGW_CLIENT_KEY", "infra/private/sshgw/upstream_ed25519"))
	if err != nil {
		return err
	}
	var sourceIP netip.Addr
	if raw := os.Getenv("SSHGW_SOURCE_IP"); raw != "" {
		addr, err := netip.ParseAddr(raw)
		if err != nil || addr.Zone() != "" {
			return fmt.Errorf("SSHGW_SOURCE_IP: %q is not an IP address", raw)
		}
		sourceIP = addr.Unmap()
	}

	poolCfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return fmt.Errorf("DATABASE_URL: %w", err)
	}
	poolCfg.MaxConns = 4
	startCtx, startCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer startCancel()
	db, err := pgxpool.NewWithConfig(startCtx, poolCfg)
	if err != nil {
		return err
	}
	defer db.Close()

	rec := audit.New(db, logger)
	if err := rec.Recover(startCtx); err != nil {
		return fmt.Errorf("recover open sessions: %w", err)
	}
	limits := policy.DefaultConfig()
	limiter := policy.New(limits, rec, time.Now)
	rec.OnBansPersisted(limiter.MarkPersisted)

	recCtx, recCancel := context.WithCancel(context.Background())
	recDone := make(chan struct{})
	go func() {
		defer close(recDone)
		rec.Run(recCtx)
	}()
	// Whatever happens below, queued events get their final flush.
	defer func() {
		recCancel()
		<-recDone
	}()

	strikes, err := rec.StrikeCounts(startCtx, time.Now().Add(-limits.StrikeMemory))
	if err != nil {
		return fmt.Errorf("load strikes: %w", err)
	}
	limiter.LoadStrikes(strikes)
	bans, err := rec.ActiveBans(startCtx)
	if err != nil {
		return fmt.Errorf("load bans: %w", err)
	}
	limiter.SyncBans(bans, 0)

	table := routes.NewTable()
	loader := routes.NewLoader(db, os.Getenv("SSHGW_BASE_DOMAIN"), ssh.FingerprintSHA256(clientKey.PublicKey()),
		os.Getenv("SSHGW_STATIC_ROUTES"), table, logger)
	if err := loader.Refresh(startCtx); err != nil {
		return fmt.Errorf("load routes: %w", err)
	}

	loopCtx, loopCancel := context.WithCancel(context.Background())
	var loops sync.WaitGroup
	defer func() {
		loopCancel()
		loops.Wait()
	}()
	loops.Go(func() { loader.Run(loopCtx, routeRefreshEvery) })
	loops.Go(func() { every(loopCtx, banSyncEvery, func() { syncBans(loopCtx, rec, limiter, logger) }) })
	loops.Go(func() { every(loopCtx, sweepEvery, limiter.Sweep) })

	gw, err := gateway.New(gateway.Config{
		HostKeys:  hostKeys,
		ClientKey: clientKey,
		SourceIP:  sourceIP,
		NewID:     audit.NewID,
		Logger:    logger,
	}, table, limiter, rec)
	if err != nil {
		return err
	}
	var listeners []net.Listener
	for _, addr := range listenAddrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			for _, l := range listeners {
				l.Close()
			}
			gw.Shutdown()
			return fmt.Errorf("SSHGW_LISTEN %s: %w", addr, err)
		}
		listeners = append(listeners, ln)
	}
	serveErr := make(chan error, len(listeners))
	var bound []string
	for _, ln := range listeners {
		bound = append(bound, ln.Addr().String())
		go func() { serveErr <- gw.Serve(ln) }()
	}
	logger.Printf("sshgw up (%d routes, listening %s)", table.Len(), strings.Join(bound, ", "))

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	var runErr error
	select {
	case sig := <-signals:
		logger.Printf("sshgw: %s, shutting down", sig)
	case err := <-serveErr:
		runErr = fmt.Errorf("serve: %w", err)
	}
	signal.Stop(signals)
	// Stop accepting and end live sessions (each records Closed); the
	// deferred loop cancel and recorder flush run after this, in that order.
	gw.Shutdown()
	logger.Print("sshgw down")
	return runErr
}

func every(ctx context.Context, d time.Duration, f func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f()
		}
	}
}

func syncBans(ctx context.Context, rec *audit.Recorder, limiter *policy.Limiter, logger *log.Logger) {
	bctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	snapGen := rec.FlushGen()
	bans, err := rec.ActiveBans(bctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Printf("sshgw: sync bans: %v", err)
		}
		return
	}
	limiter.SyncBans(bans, snapGen)
}
