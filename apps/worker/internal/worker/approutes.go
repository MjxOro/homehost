package worker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// appRoutesEvery is how often the app route file is re-derived from the
// database; the API only writes rows, so this bounds route latency.
const appRoutesEvery = 5 * time.Second

// appHostnameRe is the strict lowercase DNS name a route rule may embed
// (same shape as the CHECK on service_domains.hostname).
var appHostnameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

func validAppHostname(h string) bool { return len(h) <= 253 && appHostnameRe.MatchString(h) }

// appDomain is one active custom domain of a routed service.
type appDomain struct {
	id       string
	hostname string
}

// appRoute is one routable service: its box's private IPv4 and port plus
// the active custom domains (docs/services.md, "Web addresses").
type appRoute struct {
	serviceID string
	hostname  string
	ipv4      string
	port      int
	domains   []appDomain
}

// boxRoute is an explicit box-level HTTP exposure: one hostname under the
// panel base domain proxied to the box IPv4 and port.
type boxRoute struct {
	requestID string
	hostname  string
	ipv4      string
	port      int
}

// appRoutesFileName is env-scoped so prod and dev workers sharing one routes
// dir never overwrite each other.
func appRoutesFileName(env string) string { return "apps-" + env + ".yml" }

// loadAppRoutes lists this env's routable services in a deterministic order
// (service id, domain hostname). Rows that fail validation are skipped and
// logged, never rendered.
func (w *Worker) loadAppRoutes(ctx context.Context) ([]appRoute, error) {
	rows, err := w.db.Query(ctx, `
		SELECT s.id::text, s.hostname, s.port, r.ipv4,
			array_agg(d.id::text ORDER BY d.hostname, d.id) FILTER (WHERE d.id IS NOT NULL),
			array_agg(d.hostname ORDER BY d.hostname, d.id) FILTER (WHERE d.id IS NOT NULL)
		FROM services s
		JOIN server_requests r ON r.id = s.request_id
		JOIN users u ON u.id = s.user_id
		LEFT JOIN service_domains d ON d.service_id = s.id AND d.status = 'active'
		WHERE s.port IS NOT NULL AND r.status = 'running' AND r.ipv4 IS NOT NULL
			AND (u.account_status = 'approved' OR u.role = 'operator')
			AND `+envScope+`
		GROUP BY s.id, s.hostname, s.port, r.ipv4
		ORDER BY s.id
	`, w.cfg.BaseDomain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []appRoute
	for rows.Next() {
		var (
			rt        appRoute
			ip        string
			domainIDs []string
			domainHs  []string
		)
		if err := rows.Scan(&rt.serviceID, &rt.hostname, &rt.port, &ip, &domainIDs, &domainHs); err != nil {
			return nil, err
		}
		cleanIP, ipOK := w.checkTenantIPv4(ip)
		switch {
		case !validAppHostname(rt.hostname):
			w.log.Printf("app routes: skip service %s: invalid hostname", rt.serviceID)
			continue
		case !ipOK:
			w.log.Printf("app routes: skip service %s: invalid ipv4", rt.serviceID)
			continue
		case rt.port < 1 || rt.port > 65535:
			w.log.Printf("app routes: skip service %s: invalid port", rt.serviceID)
			continue
		}
		rt.ipv4 = cleanIP
		for i, h := range domainHs {
			if !validAppHostname(h) {
				w.log.Printf("app routes: skip domain %s: invalid hostname", domainIDs[i])
				continue
			}
			rt.domains = append(rt.domains, appDomain{id: domainIDs[i], hostname: h})
		}
		out = append(out, rt)
	}
	return out, rows.Err()
}

// loadBoxRoutes lists this env's explicitly exposed boxes in request id order.
func (w *Worker) loadBoxRoutes(ctx context.Context) ([]boxRoute, error) {
	rows, err := w.db.Query(ctx, `
		SELECT r.id::text, r.web_hostname, r.web_port, r.ipv4
		FROM server_requests r
		JOIN users u ON u.id = r.owner_id
		WHERE r.web_hostname IS NOT NULL AND r.web_port IS NOT NULL
			AND r.status = 'running' AND r.ipv4 IS NOT NULL
			AND (u.account_status = 'approved' OR u.role = 'operator')
			AND `+envScope+`
		ORDER BY r.id
	`, w.cfg.BaseDomain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []boxRoute
	for rows.Next() {
		var (
			rt boxRoute
			ip string
		)
		if err := rows.Scan(&rt.requestID, &rt.hostname, &rt.port, &ip); err != nil {
			return nil, err
		}
		cleanIP, ipOK := w.checkTenantIPv4(ip)
		switch {
		case !validAppHostname(rt.hostname):
			w.log.Printf("app routes: skip box %s: invalid hostname", rt.requestID)
			continue
		case !ipOK:
			w.log.Printf("app routes: skip box %s: invalid ipv4", rt.requestID)
			continue
		case rt.port < 1 || rt.port > 65535:
			w.log.Printf("app routes: skip box %s: invalid port", rt.requestID)
			continue
		}
		rt.ipv4 = cleanIP
		out = append(out, rt)
	}
	return out, rows.Err()
}

// buildAppRoutesYaml renders every route into one file, like
// buildDesktopRouteYaml: websecure routers with a certificate resolver
// (`letsencrypt` wildcard for the service hostname, `letsencrypt-http` for
// custom domains), web routers redirecting to https, and plain-HTTP
// backends on the box's IPv4 (the edge network has IPv6 disabled).
func buildAppRoutesYaml(env string, routes []appRoute, boxRoutes []boxRoute) string {
	redirect := "app-" + env + "-https-redirect"
	var routers, services strings.Builder
	router := func(name, host, resolver, service string) {
		rule := "\"Host(`" + host + "`)\""
		routers.WriteString("    " + name + ":\n      rule: " + rule + "\n      entryPoints:\n        - websecure\n      service: " + service + "\n      tls:\n        certResolver: " + resolver + "\n")
		routers.WriteString("    " + name + "-http:\n      rule: " + rule + "\n      entryPoints:\n        - web\n      middlewares:\n        - " + redirect + "\n      service: " + service + "\n")
	}
	backend := func(name, ipv4 string, port int) {
		services.WriteString("    " + name + ":\n      loadBalancer:\n        servers:\n          - url: \"http://" + ipv4 + ":" + strconv.Itoa(port) + "\"\n")
	}
	for _, rt := range routes {
		svc := "app-" + rt.serviceID
		router(svc, rt.hostname, "letsencrypt", svc)
		for _, d := range rt.domains {
			router("appdomain-"+d.id, d.hostname, "letsencrypt-http", svc)
		}
		backend(svc, rt.ipv4, rt.port)
	}
	for _, rt := range boxRoutes {
		svc := "box-" + rt.requestID
		router(svc, rt.hostname, "letsencrypt", svc)
		backend(svc, rt.ipv4, rt.port)
	}
	return "http:\n  routers:\n" + routers.String() +
		"  middlewares:\n    " + redirect + ":\n      redirectScheme:\n        scheme: https\n        permanent: true\n" +
		"  services:\n" + services.String()
}

// syncAppRoutes makes RoutesDir/apps-<env>.yml match the database: written
// only when the bytes differ (Traefik reloads on every write), removed when
// no service is routable.
func (w *Worker) syncAppRoutes(ctx context.Context) error {
	routes, err := w.loadAppRoutes(ctx)
	if err != nil {
		return err
	}
	boxRoutes, err := w.loadBoxRoutes(ctx)
	if err != nil {
		return err
	}
	file := filepath.Join(w.cfg.RoutesDir, appRoutesFileName(w.cfg.Env))
	current, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	exists := err == nil
	domains := 0
	for _, rt := range routes {
		domains += len(rt.domains)
	}
	if len(routes) == 0 && len(boxRoutes) == 0 {
		if !exists {
			return nil
		}
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		w.log.Printf("app routes: 0 service(s), 0 domain(s), 0 box(es)")
		return nil
	}
	next := []byte(buildAppRoutesYaml(w.cfg.Env, routes, boxRoutes))
	if exists && bytes.Equal(current, next) {
		return nil
	}
	if err := writeFileAtomic(file, next); err != nil {
		return err
	}
	w.log.Printf("app routes: %d service(s), %d domain(s), %d box(es)", len(routes), domains, len(boxRoutes))
	return nil
}

// writeFileAtomic renames a temp file over path. The temp name ends in
// neither .yml/.yaml/.toml, so Traefik's file provider never reads a
// half-written file.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}

// runAppRoutes syncs immediately and then every appRoutesEvery until
// Shutdown. Errors are logged; the next round retries.
func (w *Worker) runAppRoutes(ctx context.Context) {
	for !w.shuttingDown() {
		if err := w.syncAppRoutes(ctx); err != nil {
			w.log.Printf("app routes: sync failed: %v", err)
		}
		w.sleep(appRoutesEvery)
	}
}
