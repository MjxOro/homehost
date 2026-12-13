// Command homehost-worker is the host-side provisioning loop. It runs under
// systemd on the Incus host (infra/worker/homehost-worker.service) with the
// repo checkout as its working directory.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MjxOro/homehost/apps/worker/internal/incus"
	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

func main() {
	logger := log.New(os.Stderr, "", 0)
	if err := run(logger); err != nil {
		logger.Fatal(err)
	}
}

func envInt(name string, fallback int) (int, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return n, nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// gatewayEnv reads the optional SSH gateway settings: SSH_GATEWAY_SOURCE_IP
// (the gateway's upstream source address, pinned with from= on boxes) and
// SSH_GATEWAY_PUBKEY_FILE (the gateway's client public key, installed on
// every box). Either one set but unusable fails startup, and so does a key
// without a source IP: the gateway key is only ever installed pinned.
func gatewayEnv() (worker.GatewayKey, netip.Addr, error) {
	var sourceIP netip.Addr
	if raw := os.Getenv("SSH_GATEWAY_SOURCE_IP"); raw != "" {
		addr, err := netip.ParseAddr(raw)
		if err != nil || addr.Zone() != "" {
			return worker.GatewayKey{}, netip.Addr{}, fmt.Errorf("SSH_GATEWAY_SOURCE_IP: %q is not an IP address", raw)
		}
		sourceIP = addr.Unmap()
	}
	path := os.Getenv("SSH_GATEWAY_PUBKEY_FILE")
	if path == "" {
		return worker.GatewayKey{}, sourceIP, nil
	}
	if !sourceIP.IsValid() {
		return worker.GatewayKey{}, netip.Addr{}, errors.New("SSH_GATEWAY_PUBKEY_FILE is set but SSH_GATEWAY_SOURCE_IP is not: the gateway key is only installed pinned to its source IP")
	}
	pub, err := os.ReadFile(path)
	if err != nil {
		return worker.GatewayKey{}, netip.Addr{}, fmt.Errorf("SSH_GATEWAY_PUBKEY_FILE: %w", err)
	}
	key, err := worker.ParseGatewayKey(pub, sourceIP)
	if err != nil {
		return worker.GatewayKey{}, netip.Addr{}, fmt.Errorf("SSH_GATEWAY_PUBKEY_FILE %s: %w", path, err)
	}
	return key, sourceIP, nil
}

func run(logger *log.Logger) error {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	ints := map[string]int{
		"WORKER_POLL_MS":            2000,
		"WORKER_PROVISION_ATTEMPTS": 5,
		"WORKER_TEARDOWN_ATTEMPTS":  25,
		"WORKER_POWER_ATTEMPTS":     5,
		"WORKER_BOOT_TIMEOUT_MS":    240000,
		"WORKER_READY_TIMEOUT_MS":   120000,
		"WORKER_SETUP_ATTEMPTS":     3,
		"WORKER_EXEC_CONCURRENCY":   8,
	}
	for name, fallback := range ints {
		n, err := envInt(name, fallback)
		if err != nil {
			return err
		}
		ints[name] = n
	}
	gatewayKey, gatewaySourceIP, err := gatewayEnv()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cfg := worker.Config{
		PollInterval:      time.Duration(ints["WORKER_POLL_MS"]) * time.Millisecond,
		ProvisionAttempts: ints["WORKER_PROVISION_ATTEMPTS"],
		TeardownAttempts:  ints["WORKER_TEARDOWN_ATTEMPTS"],
		PowerAttempts:     ints["WORKER_POWER_ATTEMPTS"],
		SetupAttempts:     ints["WORKER_SETUP_ATTEMPTS"],
		BootTimeout:       time.Duration(ints["WORKER_BOOT_TIMEOUT_MS"]) * time.Millisecond,
		ReadyTimeout:      time.Duration(ints["WORKER_READY_TIMEOUT_MS"]) * time.Millisecond,
		IPv6Prefix:        os.Getenv("IPV6_PREFIX"),
		Env:               envOr("WORKER_ENV", "prod"),
		BaseDomain:        os.Getenv("WORKER_BASE_DOMAIN"),
		// Route files live in the checkout: the worker's cwd is the repo root.
		RoutesDir:       filepath.Join(cwd, "infra", "traefik", "routes"),
		ExecConcurrency: ints["WORKER_EXEC_CONCURRENCY"],
		GatewayKey:      gatewayKey,
		GatewaySourceIP: gatewaySourceIP,
	}

	poolCfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return fmt.Errorf("DATABASE_URL: %w", err)
	}
	poolCfg.MaxConns = 4
	db, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		return err
	}
	defer db.Close()

	var runtime worker.Runtime
	runtime, err = incus.Connect()
	if err != nil {
		return err
	}
	var dns worker.DNS
	if token := os.Getenv("CF_DNS_API_TOKEN"); token != "" {
		dns = worker.NewCloudflare(token)
	}

	w := worker.New(cfg, db, runtime, dns, logger)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signals
		w.Shutdown()
	}()
	return w.Run()
}
