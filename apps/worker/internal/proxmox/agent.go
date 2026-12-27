package proxmox

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

// qgaChunkSize caps each base64 input-data payload sent through the QEMU Guest
// Agent to stay safely under QGA's ~48-60 KiB JSON request limit. Must be a
// multiple of 4 so every chunk is a self-contained base64 quantum.
const qgaChunkSize = 40960

// readFileScript reads up to $2 bytes of $1 as base64 with positional
// arguments only (zero path interpolation). Exit 44 signals missing path,
// exit 21 signals a directory.
const readFileScript = `p=$1; n=$2; if [ ! -e "$p" ]; then exit 44; fi; if [ -d "$p" ]; then exit 21; fi; head -c "$n" -- "$p" | base64 | tr -d '\n'`

const agentWriteSingleScript = `set -eu
p=$1
m=$2
if [ -d "$p" ]; then exit 21; fi
dir=$(dirname -- "$p")
tmp=$(mktemp "$dir/.homehost.XXXXXX")
trap 'rm -f -- "$tmp"' EXIT
base64 -d > "$tmp"
chmod "$m" -- "$tmp"
mv -fT -- "$tmp" "$p"
trap - EXIT`

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu        sync.Mutex
	limit     int
	buf       []byte
	truncated bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.limit <= 0 {
		if len(p) > 0 {
			t.truncated = true
		}
		return len(p), nil
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = slices.Clone(t.buf[over:])
		t.truncated = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func (t *tailBuffer) snapshot() ([]byte, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.buf), t.truncated
}

func tailBytes(b []byte, limit int, alreadyTruncated bool) ([]byte, bool) {
	if limit <= 0 {
		return nil, alreadyTruncated || len(b) > 0
	}
	if len(b) > limit {
		return slices.Clone(b[len(b)-limit:]), true
	}
	if len(b) == 0 {
		return nil, alreadyTruncated
	}
	return slices.Clone(b), alreadyTruncated
}

// flexBool unmarshals JSON booleans (true/false) as well as PVE integer
// booleans (1/0).
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	switch s {
	case "true", "1":
		*b = true
		return nil
	case "false", "0", "null":
		*b = false
		return nil
	default:
		return fmt.Errorf("invalid boolean value %s", s)
	}
}

type qgaExecReq struct {
	Command   []string `json:"command"`
	InputData string   `json:"input-data,omitempty"`
}

type qgaExecResp struct {
	PID int `json:"pid"`
}

type qgaExecStatus struct {
	Exited       flexBool `json:"exited"`
	ExitCode     *int     `json:"exitcode"`
	Signal       *int     `json:"signal"`
	OutData      string   `json:"out-data"`
	ErrData      string   `json:"err-data"`
	OutTruncated flexBool `json:"out-truncated"`
	ErrTruncated flexBool `json:"err-truncated"`
}

func (c *Client) agentKill(vmid, pid int) {
	killCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := fmt.Sprintf("/nodes/%s/qemu/%d/agent/exec", url.PathEscape(c.cfg.Node), vmid)
	_ = c.doJSON(killCtx, http.MethodPost, path, qgaExecReq{
		Command: []string{"/bin/kill", "-9", strconv.Itoa(pid)},
	}, nil)
}

func (c *Client) agentExec(ctx context.Context, vmid int, name string, argv []string, cwd, stdinData string, timeout time.Duration, maxBytes int) worker.RunResult {
	if len(argv) == 0 {
		return worker.RunResult{Err: fmt.Errorf("proxmox agent exec %s: empty command", name)}
	}
	if timeout <= 0 {
		timeout = callTimeout
	}

	cmd := argv
	if cwd != "" {
		cmd = append([]string{"/bin/sh", "-c", `cd -- "$1" && shift && exec env -- "$@"`, "homehost-cwd", cwd}, argv...)
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	node := url.PathEscape(c.cfg.Node)
	execPath := fmt.Sprintf("/nodes/%s/qemu/%d/agent/exec", node, vmid)
	var started qgaExecResp
	if err := c.doJSON(waitCtx, http.MethodPost, execPath, qgaExecReq{
		Command:   cmd,
		InputData: stdinData,
	}, &started); err != nil {
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return worker.RunResult{TimedOut: true}
		}
		return worker.RunResult{Err: fmt.Errorf("proxmox agent exec %s: %w", name, err)}
	}
	if started.PID <= 0 {
		return worker.RunResult{Err: fmt.Errorf("proxmox agent exec %s: missing pid in response", name)}
	}

	statusPath := fmt.Sprintf("/nodes/%s/qemu/%d/agent/exec-status?pid=%d", node, vmid, started.PID)
	maxStep := min(c.cfg.PollInterval, 500*time.Millisecond)
	step := min(maxStep, 100*time.Millisecond)
	if step <= 0 {
		step = 10 * time.Millisecond
	}

	for {
		var st qgaExecStatus
		if err := c.doJSON(waitCtx, http.MethodGet, statusPath, nil, &st); err != nil {
			if waitCtx.Err() != nil {
				c.agentKill(vmid, started.PID)
				if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
					return worker.RunResult{TimedOut: true}
				}
				return worker.RunResult{Err: fmt.Errorf("proxmox agent exec %s: %w", name, waitCtx.Err())}
			}
			return worker.RunResult{Err: fmt.Errorf("proxmox agent exec %s: %w", name, err)}
		}
		if bool(st.Exited) {
			// PVE's Qemu/Agent.pm already base64-decodes out-data and err-data to strings.
			stdout, outTrunc := tailBytes([]byte(st.OutData), maxBytes, bool(st.OutTruncated))
			stderr, errTrunc := tailBytes([]byte(st.ErrData), maxBytes, bool(st.ErrTruncated))
			res := worker.RunResult{
				Stdout:          stdout,
				Stderr:          stderr,
				StdoutTruncated: outTrunc,
				StderrTruncated: errTrunc,
			}
			switch {
			case st.ExitCode != nil:
				code := *st.ExitCode
				res.ExitCode = &code
			case st.Signal != nil:
				code := 128 + *st.Signal
				res.ExitCode = &code
			default:
				res.Err = fmt.Errorf("proxmox agent exec %s: no exit code", name)
			}
			return res
		}

		timer := time.NewTimer(step)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			c.agentKill(vmid, started.PID)
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
				return worker.RunResult{TimedOut: true}
			}
			return worker.RunResult{Err: fmt.Errorf("proxmox agent exec %s: %w", name, waitCtx.Err())}
		case <-timer.C:
		}
		if step < maxStep {
			step = min(step*2, maxStep)
		}
	}
}

func (c *Client) agentExecResult(ctx context.Context, vmid int, name string, argv []string, timeout time.Duration) worker.ExecResult {
	res := c.agentExec(ctx, vmid, name, argv, "", "", timeout, outputTail)
	combined := make([]byte, 0, len(res.Stdout)+len(res.Stderr))
	combined = append(combined, res.Stdout...)
	combined = append(combined, res.Stderr...)
	trimmed, _ := tailBytes(combined, outputTail, false)
	out := string(trimmed)

	if res.TimedOut {
		return worker.ExecResult{TimedOut: true, Output: out}
	}
	if res.Err != nil {
		if out != "" {
			return worker.ExecResult{Output: fmt.Sprintf("%s\n%v", out, res.Err)}
		}
		return worker.ExecResult{Output: res.Err.Error()}
	}
	return worker.ExecResult{ExitCode: res.ExitCode, Output: out}
}

func (c *Client) agentRun(ctx context.Context, vmid int, name string, spec worker.RunSpec) worker.RunResult {
	return c.agentExec(ctx, vmid, name, spec.Argv, spec.Cwd, "", spec.Timeout, spec.MaxBytes)
}

func (c *Client) agentReadFile(ctx context.Context, vmid int, name, path string, maxBytes int) ([]byte, bool, error) {
	if err := validateGuestPath(path); err != nil {
		return nil, false, fmt.Errorf("proxmox read %s: %w", name, err)
	}
	if maxBytes < 0 {
		return nil, false, fmt.Errorf("proxmox read %s %s: negative maxBytes %d", name, path, maxBytes)
	}

	argv := []string{"/bin/bash", "-euo", "pipefail", "-c", readFileScript, "homehost-read", path, strconv.Itoa(maxBytes + 1)}
	b64Limit := (maxBytes+1)*4/3 + 64
	res := c.agentExec(ctx, vmid, name, argv, "", "", callTimeout, b64Limit)
	return decodeReadFileResult("proxmox read", name, path, maxBytes, res)
}

func decodeReadFileResult(op, name, path string, maxBytes int, res worker.RunResult) ([]byte, bool, error) {
	if res.TimedOut {
		return nil, false, fmt.Errorf("%s %s %s: timed out", op, name, path)
	}
	if res.Err != nil {
		return nil, false, fmt.Errorf("%s %s %s: %w", op, name, path, res.Err)
	}
	if res.ExitCode == nil {
		return nil, false, fmt.Errorf("%s %s %s: no exit code", op, name, path)
	}
	switch *res.ExitCode {
	case 0:
	case 44:
		return nil, false, fmt.Errorf("%s %s %s: %w", op, name, path, worker.ErrNotFound)
	case 21:
		return nil, false, fmt.Errorf("%s %s %s: %w", op, name, path, worker.ErrIsDirectory)
	default:
		msg := strings.TrimSpace(string(res.Stderr))
		if msg != "" {
			return nil, false, fmt.Errorf("%s %s %s: exit %d: %s", op, name, path, *res.ExitCode, msg)
		}
		return nil, false, fmt.Errorf("%s %s %s: exit %d", op, name, path, *res.ExitCode)
	}
	if res.StdoutTruncated {
		return nil, false, fmt.Errorf("%s %s %s: guest output truncated before decode", op, name, path)
	}

	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(res.Stdout)))
	if err != nil {
		return nil, false, fmt.Errorf("%s %s %s: decode base64: %w", op, name, path, err)
	}
	if len(data) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}

func checkWriteResult(name, path, step string, res worker.RunResult) error {
	if res.TimedOut {
		return fmt.Errorf("proxmox write %s %s (%s): timed out", name, path, step)
	}
	if res.Err != nil {
		return fmt.Errorf("proxmox write %s %s (%s): %w", name, path, step, res.Err)
	}
	if res.ExitCode == nil {
		return fmt.Errorf("proxmox write %s %s (%s): no exit code", name, path, step)
	}
	if *res.ExitCode == 21 {
		return fmt.Errorf("proxmox write %s %s (%s): %w", name, path, step, worker.ErrIsDirectory)
	}
	if *res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg != "" {
			return fmt.Errorf("proxmox write %s %s (%s): exit %d: %s", name, path, step, *res.ExitCode, msg)
		}
		return fmt.Errorf("proxmox write %s %s (%s): exit %d", name, path, step, *res.ExitCode)
	}
	return nil
}

func (c *Client) agentWriteFile(ctx context.Context, vmid int, name, path string, content []byte, mode int) error {
	if err := validateGuestPath(path); err != nil {
		return fmt.Errorf("proxmox write %s: %w", name, err)
	}
	modeStr, err := normalizeFileMode(mode)
	if err != nil {
		return fmt.Errorf("proxmox write %s %s: %w", name, path, err)
	}

	b64 := base64.StdEncoding.EncodeToString(content)
	if len(b64) <= qgaChunkSize {
		argv := []string{"/bin/sh", "-c", agentWriteSingleScript, "homehost-write", path, modeStr}
		res := c.agentExec(ctx, vmid, name, argv, "", b64, callTimeout, 4096)
		return checkWriteResult(name, path, "atomic write", res)
	}

	// Chunked write for payloads exceeding QGA's per-call input-data cap.
	mktempArgv := []string{"/bin/sh", "-c", `set -eu; if [ -d "$1" ]; then exit 21; fi; dir=$(dirname -- "$1"); mktemp "$dir/.homehost.XXXXXX"`, "homehost-mktemp", path}
	mkRes := c.agentExec(ctx, vmid, name, mktempArgv, "", "", callTimeout, 4096)
	if err := checkWriteResult(name, path, "mktemp", mkRes); err != nil {
		return err
	}
	tmpPath := strings.TrimSpace(string(mkRes.Stdout))
	if err := validateGuestPath(tmpPath); err != nil {
		return fmt.Errorf("proxmox write %s %s: unexpected temp path %q", name, path, tmpPath)
	}

	committed := false
	defer func() {
		if committed {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = c.agentExec(cleanCtx, vmid, name, []string{"/bin/rm", "-f", "--", tmpPath}, "", "", 10*time.Second, 1024)
	}()

	for off := 0; off < len(b64); off += qgaChunkSize {
		end := min(off+qgaChunkSize, len(b64))
		appendArgv := []string{"/bin/sh", "-c", `set -eu; base64 -d >> "$1"`, "homehost-append", tmpPath}
		res := c.agentExec(ctx, vmid, name, appendArgv, "", b64[off:end], callTimeout, 4096)
		if err := checkWriteResult(name, path, "append chunk", res); err != nil {
			return err
		}
	}

	commitArgv := []string{"/bin/sh", "-c", `set -eu; if [ -d "$3" ]; then exit 21; fi; chmod "$1" -- "$2"; mv -fT -- "$2" "$3"`, "homehost-commit", modeStr, tmpPath, path}
	commitRes := c.agentExec(ctx, vmid, name, commitArgv, "", "", callTimeout, 4096)
	if err := checkWriteResult(name, path, "commit", commitRes); err != nil {
		return err
	}
	committed = true
	return nil
}
