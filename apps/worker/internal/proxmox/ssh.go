package proxmox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

const sshWriteScript = `set -eu; if [ -d "$1" ]; then exit 21; fi; dir=$(dirname -- "$1"); tmp=$(mktemp "$dir/.homehost.XXXXXX"); trap 'rm -f -- "$tmp"' EXIT; cat > "$tmp"; chmod "$2" -- "$tmp"; mv -fT -- "$tmp" "$1"; trap - EXIT`

func tofuMapKey(project, name string) string {
	return project + "\x00" + name
}

func (c *Client) clearTOFUKey(project, name string) {
	c.tofuMu.Lock()
	delete(c.tofuKeys, tofuMapKey(project, name))
	c.tofuMu.Unlock()
}

func (c *Client) getTOFUKey(project, name string) []byte {
	c.tofuMu.Lock()
	defer c.tofuMu.Unlock()
	return slices.Clone(c.tofuKeys[tofuMapKey(project, name)])
}

func hostKeyAlgosForType(keyType string) []string {
	switch keyType {
	case ssh.KeyAlgoED25519:
		return []string{ssh.KeyAlgoED25519}
	case ssh.KeyAlgoECDSA256:
		return []string{ssh.KeyAlgoECDSA256}
	case ssh.KeyAlgoECDSA384:
		return []string{ssh.KeyAlgoECDSA384}
	case ssh.KeyAlgoECDSA521:
		return []string{ssh.KeyAlgoECDSA521}
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
	case ssh.KeyAlgoSKECDSA256:
		return []string{ssh.KeyAlgoSKECDSA256}
	case ssh.KeyAlgoSKED25519:
		return []string{ssh.KeyAlgoSKED25519}
	default:
		return []string{keyType}
	}
}

func parsePinnedHostKeys(stored string) ([][]byte, []string, error) {
	var keys [][]byte
	var algos []string
	for _, rawLine := range strings.Split(stored, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		pub, _, opts, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil || len(opts) > 0 {
			return nil, nil, errors.New("invalid pinned host key entry")
		}
		keys = append(keys, pub.Marshal())
		for _, algo := range hostKeyAlgosForType(pub.Type()) {
			if !slices.Contains(algos, algo) {
				algos = append(algos, algo)
			}
		}
	}
	if len(keys) == 0 {
		return nil, nil, errors.New("no valid pinned host keys")
	}
	return keys, algos, nil
}

func (c *Client) pinnedHostKeyCallback(project, name string, pinnedKeys [][]byte) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, remote ssh.PublicKey) error {
		remoteWire := remote.Marshal()
		for _, pinned := range pinnedKeys {
			if bytes.Equal(remoteWire, pinned) {
				c.clearTOFUKey(project, name)
				return nil
			}
		}
		return fmt.Errorf("proxmox ssh host key mismatch for %s", name)
	}
}

// tofuHostKeyCallback records and verifies the first-boot SSH host key in
// memory (scoped by project and instance name) during provisioning before
// applySSHBaseline persists ssh_host_keys.
func (c *Client) tofuHostKeyCallback(project, name string) ssh.HostKeyCallback {
	key := tofuMapKey(project, name)
	return func(_ string, _ net.Addr, remote ssh.PublicKey) error {
		remoteWire := remote.Marshal()
		c.tofuMu.Lock()
		defer c.tofuMu.Unlock()
		if prev, ok := c.tofuKeys[key]; ok {
			if !bytes.Equal(prev, remoteWire) {
				return fmt.Errorf("proxmox ssh host key mismatch for %s (changed during TOFU window)", name)
			}
			return nil
		}
		c.tofuKeys[key] = slices.Clone(remoteWire)
		return nil
	}
}

// verifyTOFUHostKeys cross-checks any in-memory TOFU handshake key against the
// host keys reported by the guest's SSH baseline script after hostKeysMarker,
// closing first-boot MitM before keys are persisted.
func (c *Client) verifyTOFUHostKeys(project, name, output string) error {
	idx := strings.LastIndex(output, hostKeysMarker+"\n")
	if idx < 0 {
		return nil
	}
	tofuKey := c.getTOFUKey(project, name)
	if len(tofuKey) == 0 {
		return nil
	}
	for _, rawLine := range strings.Split(output[idx+len(hostKeysMarker)+1:], "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		pub, _, opts, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil || len(opts) > 0 {
			continue
		}
		if bytes.Equal(pub.Marshal(), tofuKey) {
			return nil
		}
	}
	c.clearTOFUKey(project, name)
	return errors.New("ssh host key mismatch between handshake and guest baseline")
}

// shellQuote wraps s in strict POSIX single quotes so no shell expansion or
// injection is possible.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// sshShellCommand formats an exec command line for OpenSSH using strict POSIX
// single-quoting for cwd and every element of argv.
func sshShellCommand(argv []string, cwd string) string {
	var b strings.Builder
	if cwd != "" {
		b.WriteString("cd -- ")
		b.WriteString(shellQuote(cwd))
		b.WriteString(" && ")
	}
	b.WriteString("exec env --")
	for _, arg := range argv {
		b.WriteByte(' ')
		b.WriteString(shellQuote(arg))
	}
	return b.String()
}

func (c *Client) dialSSH(ctx context.Context, project, name string, allowTOFU bool) (*ssh.Client, error) {
	if c.cfg.WorkerSSHKey == nil {
		return nil, errors.New("proxmox lxc exec: PROXMOX_WORKER_SSH_KEY_FILE not configured")
	}
	if c.cfg.HostKeys == nil {
		return nil, errors.New("proxmox: HostKeys lookup is required when WorkerSSHKey is set")
	}

	stored, err := c.cfg.HostKeys(ctx, project, name)
	if err != nil {
		return nil, fmt.Errorf("proxmox ssh host key lookup %s: %w", name, err)
	}
	var pinnedKeys [][]byte
	var hostKeyAlgos []string
	if strings.TrimSpace(stored) != "" {
		pinnedKeys, hostKeyAlgos, err = parsePinnedHostKeys(stored)
		if err != nil {
			return nil, fmt.Errorf("proxmox ssh host keys %s: %w", name, err)
		}
	} else if !allowTOFU {
		return nil, fmt.Errorf("proxmox ssh: host keys not pinned for %s", name)
	}

	state, err := c.State(ctx, project, name)
	if err != nil {
		return nil, err
	}
	addr, err := netip.ParseAddr(state.IPv4)
	if err != nil || !addr.Is4() || addr.Zone() != "" {
		return nil, fmt.Errorf("proxmox lxc exec %s: container has no valid IPv4 address (%q)", name, state.IPv4)
	}

	const dialTimeout = 10 * time.Second
	target := net.JoinHostPort(addr.String(), strconv.Itoa(c.cfg.SSHPort))
	dialer := net.Dialer{Timeout: dialTimeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return nil, fmt.Errorf("proxmox ssh dial %s (%s): %w", name, target, err)
	}

	handshakeDeadline := time.Now().Add(dialTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(handshakeDeadline) {
		handshakeDeadline = d
	}
	_ = rawConn.SetDeadline(handshakeDeadline)

	stopCancel := context.AfterFunc(ctx, func() {
		_ = rawConn.Close()
	})
	sshCfg := &ssh.ClientConfig{
		User:    "root",
		Auth:    []ssh.AuthMethod{ssh.PublicKeys(c.cfg.WorkerSSHKey)},
		Timeout: dialTimeout,
	}
	if len(pinnedKeys) > 0 {
		sshCfg.HostKeyAlgorithms = hostKeyAlgos
		sshCfg.HostKeyCallback = c.pinnedHostKeyCallback(project, name, pinnedKeys)
	} else {
		sshCfg.HostKeyCallback = c.tofuHostKeyCallback(project, name)
	}

	cc, chans, reqs, err := ssh.NewClientConn(rawConn, target, sshCfg)
	if !stopCancel() {
		if cc != nil {
			_ = cc.Close()
		}
		_ = rawConn.Close()
		return nil, fmt.Errorf("proxmox ssh handshake %s (%s): %w", name, target, ctx.Err())
	}
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("proxmox ssh handshake %s (%s): %w", name, target, err)
	}
	_ = rawConn.SetDeadline(time.Time{})
	return ssh.NewClient(cc, chans, reqs), nil
}

func (c *Client) sshExec(ctx context.Context, project, name string, argv []string, timeout time.Duration) worker.ExecResult {
	if len(argv) == 0 {
		return worker.ExecResult{Output: fmt.Sprintf("proxmox ssh exec %s: empty command", name)}
	}
	if timeout <= 0 {
		timeout = callTimeout
	}

	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client, err := c.dialSSH(opCtx, project, name, true)
	if err != nil {
		if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
			return worker.ExecResult{TimedOut: true, Output: fmt.Sprintf("proxmox ssh exec %s: %v", name, err)}
		}
		return worker.ExecResult{Output: fmt.Sprintf("proxmox ssh exec %s: %v", name, err)}
	}
	stopClose := context.AfterFunc(opCtx, func() {
		_ = client.Close()
	})
	defer func() {
		stopClose()
		_ = client.Close()
	}()

	session, err := client.NewSession()
	if err != nil {
		if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
			return worker.ExecResult{TimedOut: true}
		}
		return worker.ExecResult{Output: fmt.Sprintf("proxmox ssh exec %s: open session: %v", name, err)}
	}
	defer session.Close()

	output := &tailBuffer{limit: outputTail}
	session.Stdin = nil
	session.Stdout = output
	session.Stderr = output

	if err := session.Start(sshShellCommand(argv, "")); err != nil {
		if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
			return worker.ExecResult{TimedOut: true, Output: output.String()}
		}
		return worker.ExecResult{Output: fmt.Sprintf("proxmox ssh exec %s: start: %v", name, err)}
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- session.Wait()
	}()

	select {
	case err = <-waitDone:
	case <-opCtx.Done():
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		_ = client.Close()
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
		}
		if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
			return worker.ExecResult{TimedOut: true, Output: output.String()}
		}
		return worker.ExecResult{Output: fmt.Sprintf("%s\nproxmox ssh exec %s: %v", output.String(), name, opCtx.Err())}
	}

	out := output.String()
	var code int
	if err != nil {
		var exitErr *ssh.ExitError
		if !errors.As(err, &exitErr) {
			if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
				return worker.ExecResult{TimedOut: true, Output: out}
			}
			if opCtx.Err() != nil {
				return worker.ExecResult{Output: fmt.Sprintf("%s\nproxmox ssh exec %s: %v", out, name, opCtx.Err())}
			}
			return worker.ExecResult{Output: fmt.Sprintf("%s\nproxmox ssh exec %s: %v", out, name, err)}
		}
		code = exitErr.ExitStatus()
	}

	if err := c.verifyTOFUHostKeys(project, name, out); err != nil {
		return worker.ExecResult{Output: err.Error()}
	}
	return worker.ExecResult{ExitCode: &code, Output: out}
}

func (c *Client) sshRun(ctx context.Context, project, name string, spec worker.RunSpec) worker.RunResult {
	if len(spec.Argv) == 0 {
		return worker.RunResult{Err: fmt.Errorf("proxmox ssh exec %s: empty command", name)}
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = callTimeout
	}

	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client, err := c.dialSSH(opCtx, project, name, false)
	if err != nil {
		if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
			return worker.RunResult{TimedOut: true}
		}
		return worker.RunResult{Err: err}
	}
	stopClose := context.AfterFunc(opCtx, func() {
		_ = client.Close()
	})
	defer func() {
		stopClose()
		_ = client.Close()
	}()

	session, err := client.NewSession()
	if err != nil {
		if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
			return worker.RunResult{TimedOut: true}
		}
		return worker.RunResult{Err: fmt.Errorf("proxmox ssh exec %s: open session: %w", name, err)}
	}
	defer session.Close()

	stdout := &tailBuffer{limit: spec.MaxBytes}
	stderr := &tailBuffer{limit: spec.MaxBytes}
	session.Stdin = nil
	session.Stdout = stdout
	session.Stderr = stderr

	snapshot := func() worker.RunResult {
		out, outTrunc := stdout.snapshot()
		errOut, errTrunc := stderr.snapshot()
		return worker.RunResult{
			Stdout:          out,
			Stderr:          errOut,
			StdoutTruncated: outTrunc,
			StderrTruncated: errTrunc,
		}
	}

	if err := session.Start(sshShellCommand(spec.Argv, spec.Cwd)); err != nil {
		res := snapshot()
		if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
			res.TimedOut = true
			return res
		}
		res.Err = fmt.Errorf("proxmox ssh exec %s: start: %w", name, err)
		return res
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- session.Wait()
	}()

	select {
	case err = <-waitDone:
	case <-opCtx.Done():
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		_ = client.Close()
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
		}
		res := snapshot()
		if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
			res.TimedOut = true
			return res
		}
		res.Err = fmt.Errorf("proxmox ssh exec %s: %w", name, opCtx.Err())
		return res
	}

	res := snapshot()
	if err == nil {
		code := 0
		res.ExitCode = &code
		return res
	}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitStatus()
		res.ExitCode = &code
		return res
	}
	if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		return res
	}
	if opCtx.Err() != nil {
		res.Err = fmt.Errorf("proxmox ssh exec %s: %w", name, opCtx.Err())
		return res
	}
	res.Err = fmt.Errorf("proxmox ssh exec %s: %w", name, err)
	return res
}

func (c *Client) sshReadFile(ctx context.Context, project, name, path string, maxBytes int) ([]byte, bool, error) {
	if err := validateGuestPath(path); err != nil {
		return nil, false, fmt.Errorf("proxmox read %s: %w", name, err)
	}
	if maxBytes < 0 {
		return nil, false, fmt.Errorf("proxmox read %s %s: negative maxBytes %d", name, path, maxBytes)
	}

	timeout := callTimeout
	if d, ok := ctx.Deadline(); ok {
		if rem := time.Until(d); rem > 0 && rem < timeout {
			timeout = rem
		}
	}

	argv := []string{"/bin/bash", "-euo", "pipefail", "-c", readFileScript, "homehost-read", path, strconv.Itoa(maxBytes + 1)}
	b64Limit := (maxBytes+1)*4/3 + 64
	res := c.sshRun(ctx, project, name, worker.RunSpec{
		Argv:     argv,
		Timeout:  timeout,
		MaxBytes: b64Limit,
	})
	return decodeReadFileResult("proxmox read", name, path, maxBytes, res)
}

func (c *Client) sshWriteFile(ctx context.Context, project, name, path string, content []byte, mode int) error {
	if err := validateGuestPath(path); err != nil {
		return fmt.Errorf("proxmox write %s: %w", name, err)
	}
	modeStr, err := normalizeFileMode(mode)
	if err != nil {
		return fmt.Errorf("proxmox write %s %s: %w", name, path, err)
	}

	opCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	client, err := c.dialSSH(opCtx, project, name, false)
	if err != nil {
		return fmt.Errorf("proxmox write %s %s: %w", name, path, err)
	}
	stopClose := context.AfterFunc(opCtx, func() {
		_ = client.Close()
	})
	defer func() {
		stopClose()
		_ = client.Close()
	}()

	session, err := client.NewSession()
	if err != nil {
		if opCtx.Err() != nil {
			return fmt.Errorf("proxmox write %s %s: %w", name, path, opCtx.Err())
		}
		return fmt.Errorf("proxmox write %s %s: open session: %w", name, path, err)
	}
	defer session.Close()

	stderr := &tailBuffer{limit: 4096}
	session.Stdin = bytes.NewReader(content)
	session.Stdout = io.Discard
	session.Stderr = stderr

	cmd := sshShellCommand([]string{"/bin/sh", "-c", sshWriteScript, "homehost-write", path, modeStr}, "")
	if err := session.Start(cmd); err != nil {
		if opCtx.Err() != nil {
			return fmt.Errorf("proxmox write %s %s: %w", name, path, opCtx.Err())
		}
		return fmt.Errorf("proxmox write %s %s: start: %w", name, path, err)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- session.Wait()
	}()

	select {
	case err = <-waitDone:
	case <-opCtx.Done():
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		_ = client.Close()
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
		}
		return fmt.Errorf("proxmox write %s %s: %w", name, path, opCtx.Err())
	}

	if err != nil {
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitStatus() == 21 {
			return fmt.Errorf("proxmox write %s %s: %w", name, path, worker.ErrIsDirectory)
		}
		if opCtx.Err() != nil {
			return fmt.Errorf("proxmox write %s %s: %w", name, path, opCtx.Err())
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("proxmox write %s %s: %w: %s", name, path, err, msg)
		}
		return fmt.Errorf("proxmox write %s %s: %w", name, path, err)
	}
	return nil
}
