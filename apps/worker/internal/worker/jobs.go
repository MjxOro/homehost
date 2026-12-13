package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MjxOro/homehost/apps/worker/internal/contract"
)

const workerActor = "Homehost worker"

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// tail is the last n bytes of s, starting on a rune boundary.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func (w *Worker) handle(ctx context.Context, j *job) error {
	switch j.action {
	case "provision":
		return w.handleProvision(ctx, j)
	case "teardown":
		return w.handleTeardown(ctx, j)
	case "stop":
		return w.handlePower(ctx, j, "stop", "stopped")
	case "start":
		return w.handlePower(ctx, j, "start", "running")
	case "setup":
		return w.handleSetup(ctx, j)
	}
	return w.finishJob(ctx, j, "failed", new("unknown action "+j.action))
}

// retryOrFail requeues a failed attempt, or records the terminal failure via
// fail once the job used its attempts.
func (w *Worker) retryOrFail(ctx context.Context, j *job, cause error, limit int, fail func(string) error) error {
	if j.attempts >= limit {
		return fail(cause.Error())
	}
	return w.requeue(ctx, j.id, cause.Error())
}

func (w *Worker) handleProvision(ctx context.Context, j *job) error {
	req, err := w.loadRequest(ctx, j.requestID)
	if err != nil {
		return err
	}
	if req == nil || req.status == "deleted" {
		// Cancelled while queued: nothing to build.
		return w.finishJob(ctx, j, "done", new("skipped: deleted"))
	}
	if req.status != "approved" && req.status != "provisioning" {
		return w.finishJob(ctx, j, "failed", new("unexpected status "+req.status))
	}
	plan := contract.PlanByID(req.planID)
	if plan == nil {
		return w.failProvision(ctx, req, j, "unknown plan "+req.planID)
	}
	// Desktop plans are VM-only: containers ignore cloud-init, so a desktop
	// bake could never boot there. Omarchy has no non-interactive installer,
	// so both refuse the job closed with an actionable message.
	if plan.Desktop != nil && plan.Kind != "vm" {
		return w.failProvision(ctx, req, j, fmt.Sprintf("desktop plan %s requires a vm", plan.ID))
	}
	if plan.Desktop != nil && plan.Desktop.Env == "omarchy" {
		return w.failProvision(ctx, req, j, omarchyUnavailable(plan.ID, plan.Image))
	}
	if err := w.provision(ctx, req, plan, j); err != nil {
		if errors.Is(err, ErrImageMissing) {
			return w.failProvision(ctx, req, j, err.Error())
		}
		return w.retryOrFail(ctx, j, err, w.cfg.ProvisionAttempts, func(msg string) error {
			return w.failProvision(ctx, req, j, msg)
		})
	}
	return nil
}

func (w *Worker) provision(ctx context.Context, req *request, plan *contract.Plan, j *job) error {
	project := projectForReq(req)
	name := deref(req.instanceName)
	if name == "" {
		name = instanceNameOf(req.id, req.subdomain)
	}
	if err := w.runtime.EnsureProject(ctx, project); err != nil {
		return err
	}
	if req.status == "approved" {
		if err := w.setRequest(ctx, req.id, "provisioning", &name, nil); err != nil {
			return err
		}
		if err := w.emit(ctx, req.id, workerActor, "provisioning", req.name, nil); err != nil {
			return err
		}
	}
	// Idempotent launch: a crashed earlier attempt may have left a partial instance.
	_ = w.runtime.Delete(ctx, project, name)
	if err := w.clearSSHHostKeys(ctx, req.id); err != nil {
		return err
	}

	caps := w.runtime.Capabilities()
	isVM := plan.Kind == "vm"
	ipv6 := contract.Ipv6ForInstance(w.cfg.IPv6Prefix, req.id)
	ipv6Gw := ""
	if ipv6 != "" {
		ipv6Gw = gatewayOf(w.cfg.IPv6Prefix)
	}
	spec := LaunchSpec{
		Image:       plan.Image,
		VM:          isVM,
		CPU:         plan.CPU,
		MemoryMiB:   plan.MemoryMb,
		RootSizeGiB: plan.DiskGb,
		Nesting:     !isVM,
		GPU:         plan.GPU,
		SSHPubkey:   deref(req.sshPubkey),
		IPv6:        ipv6,
		IPv6Gateway: ipv6Gw,
	}

	// The API stores desktop_env/hostname/port on the row (migration 0010);
	// when the row lacks them (pre-migration), derive from the plan the same
	// way the API does.
	desktop := plan.Desktop
	var desktopEnv, desktopHostname string
	var desktopPort int
	if desktop != nil {
		desktopEnv, desktopHostname, desktopPort = desktop.Env, contract.ToDesktopHostname(req.subdomain), desktop.KasmPort
		if stored := w.loadDesktopFields(ctx, req.id); stored != nil {
			if stored.env != nil {
				desktopEnv = *stored.env
			}
			if stored.hostname != nil {
				desktopHostname = *stored.hostname
			}
			if stored.port != nil {
				desktopPort = int(*stored.port)
			}
		}
	}
	bakeDesktop := desktop != nil && desktopEnv == "ubuntu-xfce"

	// SSH access for every plan: VMs via cloud-init user-data at launch (or
	// provider-native cloud-init), containers via in-guest sshd setup after
	// boot, both re-checked by the keys-only baseline once reachable. Access is
	// decided at launch: deleted-while-queued requests never mint secrets.
	// The box never gets the password: only the gateway checks its hash, and
	// the plaintext persists for its one dashboard read.
	if err := w.setSSHPassword(ctx, req.id, newPassword()); err != nil {
		return err
	}
	var desktopPassword *string
	if isVM {
		// The desktop gets its own persistent secret (desktop_password),
		// independent of the one-read root OTP. The panel proxy injects it as
		// Basic auth; the browser never sees it.
		if bakeDesktop {
			desktopPassword = new(newPassword())
		}
		if caps.CloudInitUserData {
			userData := buildUserData(deref(req.sshPubkey), w.cfg.GatewayKey)
			if bakeDesktop {
				var err error
				if userData, err = appendDesktopToUserData(userData, *desktop, desktop.User, *desktopPassword); err != nil {
					return err
				}
			}
			spec.UserData = userData
			// Static v6 from the routed prefix; skipped entirely on v4-only hosts.
			if ipv6 != "" {
				spec.NetworkConfig = buildNetConfig(ipv6, ipv6Gw)
			}
		}
		if err := w.setDesktopPassword(ctx, req.id, desktopPassword); err != nil {
			return err
		}
	}
	j.timer.mark("prepare")
	if err := w.runtime.Launch(ctx, project, name, spec); err != nil {
		return err
	}
	j.timer.mark("launch")
	ipv4 := w.waitForAddress(ctx, project, name)
	if ipv4 == "" {
		return errors.New("timed out waiting for instance address")
	}
	j.timer.mark("boot")
	if !isVM {
		// A nonzero guest exit fails the attempt so the attempts-capped
		// requeue covers apt flakes. When the hypervisor manages container
		// networking (e.g. Proxmox LXC over SSH), wait for sshd on the guest
		// IPv4 before dialing so first-boot host-key generation finishes
		// binding :22 first.
		scriptIPv6 := ipv6
		if caps.ContainerNetworkManaged {
			scriptIPv6 = ""
			err := pollChecks(ctx, []readinessCheck{{
				failure: fmt.Sprintf("container sshd not reachable at %s:22", ipv4),
				run: func(ctx context.Context) (bool, error) {
					return w.probeTCP(ctx, ipv4, 22), nil
				},
			}}, w.cfg.ReadyTimeout, 2*time.Second)
			if err != nil {
				return err
			}
		}
		script := containerSSHScript(deref(req.sshPubkey), scriptIPv6, w.cfg.IPv6Prefix, w.sshBaseline)
		if _, err := w.runGuestScript(ctx, project, name, "sshd setup", script, 5*time.Minute); err != nil {
			return err
		}
		j.timer.mark("container_ssh")
	} else if bakeDesktop && !caps.CloudInitUserData {
		script, err := desktopBootstrapScript(*desktop, desktop.User, desktopPasswordFile)
		if err != nil {
			return err
		}
		pwCtx, pwCancel := context.WithTimeout(ctx, time.Minute)
		pwErr := w.runtime.WriteFile(pwCtx, project, name, desktopPasswordFile, []byte(*desktopPassword+"\n"+*desktopPassword+"\n"), 0o600)
		pwCancel()
		if pwErr != nil {
			return fmt.Errorf("write desktop password file: %w", pwErr)
		}
		if _, err := w.runGuestScript(ctx, project, name, "desktop bootstrap", script, 5*time.Minute); err != nil {
			return err
		}
		j.timer.mark("desktop_bootstrap")
	}
	// Direct IPv6 access for every plan: no leased ports, no NAT rules.
	if ipv6 != "" {
		if err := w.setIpv6(ctx, req.id, ipv6); err != nil {
			return err
		}
		if w.dns != nil {
			if err := w.dns.EnsureAAAA(ctx, req.subdomain, ipv6); err != nil {
				return err
			}
		} else {
			w.log.Print("CF_DNS_API_TOKEN unset: skipping AAAA")
		}
		j.timer.mark("dns_publish")
		if err := w.waitForReachable(ctx, req, ipv6, j.timer); err != nil {
			return err
		}
		j.timer.mark("ready_gate")
	} else {
		// v4-only host: sshd answering on the private address gates the
		// baseline (on VMs, cloud-init's first-boot host keys exist by then).
		err := pollChecks(ctx, []readinessCheck{{
			failure: fmt.Sprintf("box not reachable at %s:22", ipv4),
			run: func(ctx context.Context) (bool, error) {
				return w.probeTCP(ctx, ipv4, 22), nil
			},
		}}, w.cfg.ReadyTimeout, 2*time.Second)
		if err != nil {
			return err
		}
		j.timer.mark("ready_gate")
	}
	// Keys-only sshd plus the gateway key, and the host keys the gateway pins.
	hostKeys, err := w.applySSHBaseline(ctx, project, name)
	if err != nil {
		return err
	}
	if err := w.setSSHHostKeys(ctx, req.id, hostKeys, w.cfg.GatewayKey.Fingerprint); err != nil {
		return err
	}
	j.timer.mark("ssh_baseline")
	if bakeDesktop && desktopHostname != "" {
		// Backend is the guest IPv4 (the edge net has no v6). Desktop DNS is
		// wildcard-only, so no per-VM desktop record is written here.
		if err := w.writeDesktopRoute(desktopRoute{
			instanceName:    name,
			desktopHostname: desktopHostname,
			backendHost:     ipv4,
			kasmPort:        desktopPort,
		}); err != nil {
			return err
		}
	}
	if err := w.setRequest(ctx, req.id, "running", &name, &ipv4); err != nil {
		return err
	}
	if err := w.emit(ctx, req.id, workerActor, "running", req.name, &ipv4); err != nil {
		return err
	}
	// The readiness gate passed: now install the recipe, if any.
	if err := w.enqueueSetupIfPending(ctx, req.id); err != nil {
		return err
	}
	j.timer.mark("finalize")
	if err := w.markBuilt(ctx, req.id); err != nil {
		return err
	}
	return w.finishJob(ctx, j, "done", nil)
}

// failProvision parks the request at approved: the reservation and the
// retry path survive.
func (w *Worker) failProvision(ctx context.Context, req *request, j *job, message string) error {
	if err := w.setRequest(ctx, req.id, "approved", req.instanceName, nil); err != nil {
		return err
	}
	if err := w.clearSSHHostKeys(ctx, req.id); err != nil {
		return err
	}
	if err := w.emit(ctx, req.id, workerActor, "provision_failed", req.name, &message); err != nil {
		return err
	}
	return w.finishJob(ctx, j, "failed", &message)
}

// sshBaselineTimeout bounds one baseline run, in provisioning and reconcile.
const sshBaselineTimeout = 60 * time.Second

// applySSHBaseline runs the box SSH baseline and returns the box's host keys
// as stored in ssh_host_keys.
func (w *Worker) applySSHBaseline(ctx context.Context, project, name string) (string, error) {
	output, err := w.runGuestScript(ctx, project, name, "ssh baseline", w.sshBaseline, sshBaselineTimeout)
	if err != nil {
		return "", err
	}
	return parseHostKeys(output)
}

// runGuestScript runs script with `sh -euc` and returns its output. Any
// outcome but exit 0 fails, quoting the output up to the host key marker
// (the script itself never reaches the error).
func (w *Worker) runGuestScript(ctx context.Context, project, name, what, script string, timeout time.Duration) (string, error) {
	run := w.runtime.Exec(ctx, project, name, []string{"sh", "-euc", script}, timeout)
	if run.ExitCode != nil && *run.ExitCode == 0 && !run.TimedOut {
		return run.Output, nil
	}
	reason := "timed out"
	if !run.TimedOut {
		reason = "no exit code"
		if run.ExitCode != nil {
			reason = fmt.Sprintf("exit %d", *run.ExitCode)
		}
	}
	output, _, _ := strings.Cut(run.Output, hostKeysMarker)
	return "", fmt.Errorf("exec %s: %s failed (%s)\n%s", name, what, reason, strings.TrimSpace(output))
}

func (w *Worker) waitForAddress(ctx context.Context, project, name string) string {
	deadline := time.Now().Add(w.cfg.BootTimeout)
	for time.Now().Before(deadline) {
		if w.shuttingDown() {
			return ""
		}
		state, err := w.runtime.State(ctx, project, name)
		if err == nil && state.Status == "Running" && state.IPv4 != "" {
			return state.IPv4
		}
		w.sleep(time.Second)
	}
	return ""
}

// waitForReachable gates "running" on the box answering at its public v6
// address: catches a lost bridge gateway/route or a dead sshd, and a
// record resolvers can't see yet.
func (w *Worker) waitForReachable(ctx context.Context, req *request, ipv6 string, timer *phaseTimer) error {
	if err := w.emit(ctx, req.id, workerActor, "provisioning", req.name, new("Checking network reachability")); err != nil {
		return err
	}
	// Each check runs on its own goroutine and is never re-run once passed,
	// so each writes only its own variable; pollChecks has returned before
	// they are read.
	gateStart := time.Now()
	var sshAfter, dnsAfter time.Duration
	checks := []readinessCheck{{
		failure: fmt.Sprintf("box not reachable at [%s]:22 (check the tenant IPv6 gateway)", ipv6),
		run: func(ctx context.Context) (bool, error) {
			ok := w.probeTCP(ctx, ipv6, 22)
			if ok {
				sshAfter = time.Since(gateStart)
			}
			return ok, nil
		},
	}}
	if w.dns != nil {
		checks = append(checks, readinessCheck{
			failure: "hostname not visible on public DNS yet",
			run: func(ctx context.Context) (bool, error) {
				ok, err := w.dns.Visible(ctx, req.subdomain, ipv6)
				if err == nil && ok {
					dnsAfter = time.Since(gateStart)
				}
				return ok, err
			},
		})
	}
	if err := pollChecks(ctx, checks, w.cfg.ReadyTimeout, 2*time.Second); err != nil {
		return err
	}
	timer.add("ready_gate.ssh", sshAfter)
	if w.dns != nil {
		timer.add("ready_gate.dns", dnsAfter)
	}
	return nil
}

func (w *Worker) handleTeardown(ctx context.Context, j *job) error {
	req, err := w.loadRequest(ctx, j.requestID)
	if err != nil {
		return err
	}
	if req == nil {
		// Purged request: nothing else to clean, but never leave its history open.
		if err := w.releaseIpv6(ctx, j.requestID); err != nil {
			return err
		}
		return w.finishJob(ctx, j, "done", new("nothing to tear down"))
	}
	if err := w.teardown(ctx, req, j); err != nil {
		return w.retryOrFail(ctx, j, err, w.cfg.TeardownAttempts, func(msg string) error {
			return w.finishJob(ctx, j, "failed", &msg)
		})
	}
	return nil
}

func (w *Worker) teardown(ctx context.Context, req *request, j *job) error {
	// A terminal provision failure can clear instance_name after allocation:
	// use the same deterministic name as launch before closing its history.
	name := deref(req.instanceName)
	if name == "" {
		name = instanceNameOf(req.id, req.subdomain)
	}
	project := projectForReq(req)
	if err := w.runtime.Delete(ctx, project, name); err != nil && !errors.Is(err, ErrNotFound) {
		// Already gone is the desired end state; any other failure (daemon
		// down) retries unless the instance is verifiably absent.
		exists, existsErr := w.runtime.Exists(ctx, project, name)
		if existsErr != nil {
			return existsErr
		}
		if exists {
			return err
		}
	}
	// The instance is confirmed gone: close its history before DNS and route
	// cleanup so a failing cleanup cannot leave the address assigned.
	if err := w.releaseIpv6(ctx, req.id); err != nil {
		return err
	}
	if w.dns != nil {
		if err := w.dns.DeleteAAAA(ctx, req.subdomain); err != nil {
			return err
		}
	}
	// Desktop VMs only: best-effort route-file cleanup (desktop DNS is
	// wildcard-only). Omarchy rows never write one; removing is harmless.
	if plan := contract.PlanByID(req.planID); plan != nil && plan.Desktop != nil {
		if err := w.removeDesktopRoute(name); err != nil {
			w.log.Printf("desktop route remove failed: %v", err)
		}
	}
	return w.finishJob(ctx, j, "done", nil)
}

func (w *Worker) handlePower(ctx context.Context, j *job, verb, to string) error {
	req, err := w.loadRequest(ctx, j.requestID)
	if err != nil {
		return err
	}
	if req == nil || req.instanceName == nil {
		return w.finishJob(ctx, j, "failed", new("request or instance missing"))
	}
	if err := w.power(ctx, req, j, verb, to); err != nil {
		return w.retryOrFail(ctx, j, err, w.cfg.PowerAttempts, func(msg string) error {
			return w.finishJob(ctx, j, "failed", &msg)
		})
	}
	return nil
}

func (w *Worker) power(ctx context.Context, req *request, j *job, verb, to string) error {
	project := projectForReq(req)
	name := *req.instanceName
	// Idempotent verb: a retried job finds the instance already flipped and
	// proceeds to the row update instead of failing on a redundant command.
	state, err := w.runtime.State(ctx, project, name)
	if err != nil || strings.ToLower(state.Status) != to {
		if err := w.runtime.SetPower(ctx, project, name, verb); err != nil {
			return err
		}
	}
	var ipv4 *string
	if verb == "start" {
		// A slow boot requeues like provision: a running row must never point
		// at a stale or missing address.
		address := w.waitForAddress(ctx, project, name)
		if address == "" {
			return errors.New("timed out waiting for instance address")
		}
		ipv4 = &address
	}
	if err := w.setRequest(ctx, req.id, to, req.instanceName, ipv4); err != nil {
		return err
	}
	if err := w.emit(ctx, req.id, req.ownerName, to, req.name, nil); err != nil {
		return err
	}
	// A setup skipped while the box was stopped resumes on start.
	if to == "running" {
		if err := w.enqueueSetupIfPending(ctx, req.id); err != nil {
			return err
		}
	}
	return w.finishJob(ctx, j, "done", nil)
}

func (w *Worker) handleSetup(ctx context.Context, j *job) error {
	req, err := w.loadRequest(ctx, j.requestID)
	if err != nil {
		return err
	}
	if req == nil || req.status == "deleted" {
		return w.finishJob(ctx, j, "done", new("skipped: deleted"))
	}
	state, err := w.loadSetupState(ctx, req.id)
	if err != nil {
		return err
	}
	if state == nil || state.recipeID == nil || (state.setupStatus != "pending" && state.setupStatus != "running") {
		status := "missing"
		if state != nil {
			status = state.setupStatus
		}
		return w.finishJob(ctx, j, "done", new("skipped: setup "+status))
	}
	if req.status != "running" || req.instanceName == nil {
		// Stopped before setup ran: stays pending, the next start re-enqueues it.
		if err := w.setSetup(ctx, req.id, "pending", nil, nil); err != nil {
			return err
		}
		return w.finishJob(ctx, j, "done", new("skipped: status "+req.status))
	}
	recipeID := *state.recipeID
	var setup *contract.SetupPlan
	if plan := contract.PlanByID(req.planID); plan != nil {
		setup = contract.PlanSetup(recipeID, plan.ID)
	}
	if setup == nil {
		return w.failSetup(ctx, req, j, nil, "unknown", "no setup for "+recipeID)
	}
	if recipe := contract.RecipeByID(recipeID); recipe.Eula != nil && !state.eulaAccepted {
		return w.failSetup(ctx, req, j, nil, "unknown", "license acceptance missing")
	}
	if j.attempts > w.cfg.SetupAttempts {
		return w.failSetup(ctx, req, j, nil, "unknown", "setup interrupted too often")
	}
	project := projectForReq(req)
	instance := *req.instanceName
	if err := w.setSetup(ctx, req.id, "running", nil, nil); err != nil {
		return err
	}
	if err := w.emit(ctx, req.id, workerActor, "setup_started", req.name, &recipeID); err != nil {
		return err
	}
	j.timer.mark("prepare")
	for _, step := range setup.Steps {
		if w.shuttingDown() {
			// Re-leased on the next start; the scripts are safe to re-run.
			return w.requeue(ctx, j.id, "worker shutting down")
		}
		if err := w.setSetup(ctx, req.id, "running", &step.ID, nil); err != nil {
			return err
		}
		script, err := setupScript(step.ID, setup.HeapMb)
		if err != nil {
			return err
		}
		timeout := time.Duration(step.TimeoutMs) * time.Millisecond
		for attempt := 1; ; attempt++ {
			run := w.runtime.Exec(ctx, project, instance, []string{"bash", "-euo", "pipefail", "-c", script}, timeout)
			if run.ExitCode != nil && *run.ExitCode == 0 && !run.TimedOut {
				break
			}
			code := contract.SetupErrorOf(step.ID, run.ExitCode, run.TimedOut)
			if attempt < contract.SetupStepAttempts && !w.shuttingDown() && contract.IsTransientSetupFailure(code, run.Output) {
				w.sleep(time.Duration(15*attempt) * time.Second)
				if w.shuttingDown() {
					return w.requeue(ctx, j.id, "worker shutting down")
				}
				continue
			}
			return w.failSetup(ctx, req, j, &step.ID, code, run.Output)
		}
		if step.ID == "wait_ready" && state.ipv6 != nil {
			// Listening in the box is not enough: players come in over IPv6.
			ipv6 := *state.ipv6
			port := contract.MinecraftPort
			err := pollChecks(ctx, []readinessCheck{{
				failure: fmt.Sprintf("not reachable at [%s]:%d", ipv6, port),
				run: func(ctx context.Context) (bool, error) {
					return w.probeTCP(ctx, ipv6, port), nil
				},
			}}, w.cfg.ReadyTimeout, 3*time.Second)
			if err != nil {
				return w.failSetup(ctx, req, j, &step.ID, "not_ready", err.Error())
			}
		}
		j.timer.mark("setup." + step.ID)
	}
	last := setup.Steps[len(setup.Steps)-1].ID
	if err := w.setSetup(ctx, req.id, "done", &last, nil); err != nil {
		return err
	}
	detail := recipeID
	if address := contract.GameAddressOf(&recipeID, "done", req.subdomain); address != nil {
		detail = *address
	}
	if err := w.emit(ctx, req.id, workerActor, "setup_done", req.name, &detail); err != nil {
		return err
	}
	if err := w.markBuilt(ctx, req.id); err != nil {
		return err
	}
	return w.finishJob(ctx, j, "done", nil)
}

// failSetup leaves the box as it is: setup failures never reimage or relaunch.
func (w *Worker) failSetup(ctx context.Context, req *request, j *job, step *string, code, detail string) error {
	if err := w.setSetup(ctx, req.id, "failed", step, &code); err != nil {
		return err
	}
	if err := w.emit(ctx, req.id, workerActor, "setup_failed", req.name, &code); err != nil {
		return err
	}
	msg := code
	if step != nil {
		msg += " at " + *step
	}
	msg += ": " + tail(detail, 2000)
	return w.finishJob(ctx, j, "failed", &msg)
}
