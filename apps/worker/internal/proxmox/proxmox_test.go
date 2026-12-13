package proxmox

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/worker/internal/worker"
)

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return hex.EncodeToString(b)
}

func generateSSHKey(t *testing.T) (ssh.Signer, ssh.PublicKey, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh.NewSignerFromKey: %v", err)
	}
	pub := signer.PublicKey()
	return signer, pub, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func generateECDSASSHKey(t *testing.T) (ssh.Signer, ssh.PublicKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh.NewSignerFromKey(ecdsa): %v", err)
	}
	pub := signer.PublicKey()
	return signer, pub, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func writeServerCAPEM(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	cert := ts.Certificate()
	if cert == nil {
		t.Fatal("httptest.Server has no TLS certificate")
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Raw,
	})
	path := filepath.Join(t.TempDir(), "pve-ca.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write CA PEM: %v", err)
	}
	return path
}

func cloneValues(v url.Values) url.Values {
	if v == nil {
		return nil
	}
	out := make(url.Values, len(v))
	for k, vals := range v {
		out[k] = slices.Clone(vals)
	}
	return out
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type recordedReq struct {
	Method   string
	Path     string
	RawQuery string
	Form     url.Values
	Body     []byte
}

type mockGuest struct {
	res         resource
	config      url.Values
	cloneForm   url.Values
	resizes     []url.Values
	shutdowns   []url.Values
	stops       int
	starts      int
	deleted     bool
	deleteQuery url.Values

	qgaNetErrCount int
	qgaIfaces      []qgaInterface
	lxcNetErrCount int
	lxcIfaces      []lxcInterface
}

type mockTask struct {
	pollsRemaining int
	exitStatus     string
}

type mockExecProc struct {
	pollsRemaining int
	status         map[string]any
	hanging        bool
}

type mockQGAFile struct {
	isDir bool
	data  []byte
	mode  string
}

// mockPVE is a stateful mock Proxmox VE HTTPS API server for unit tests.
type mockPVE struct {
	server      *httptest.Server
	tokenID     string
	tokenSecret string

	mu         sync.Mutex
	pools      map[string]string
	guests     map[int]*mockGuest
	tasks      map[string]*mockTask
	nextTaskID int
	requests   []recordedReq

	overrideHandler func(w http.ResponseWriter, r *http.Request) bool
	cloneConflicts  map[int]string
	configErr       error
	shutdownFail    bool

	nextPID     int
	execProcs   map[int]*mockExecProc
	qgaCalls    []qgaExecReq
	qgaHandler  func(vmid int, req qgaExecReq) *mockExecProc
	qgaFiles    map[string]*mockQGAFile
	qgaTmpFiles map[string][]byte
	qgaTmpSeq   int
	qgaChunks   int
	failChunkAt int
}

func newMockPVE(t *testing.T) *mockPVE {
	t.Helper()
	m := &mockPVE{
		tokenID:        "homehost@pve!worker",
		tokenSecret:    "sec-" + randomHex(t, 16),
		pools:          make(map[string]string),
		guests:         make(map[int]*mockGuest),
		tasks:          make(map[string]*mockTask),
		cloneConflicts: make(map[int]string),
		execProcs:      make(map[int]*mockExecProc),
		qgaFiles:       make(map[string]*mockQGAFile),
		qgaTmpFiles:    make(map[string][]byte),
	}
	m.server = httptest.NewTLSServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockPVE) newClient(t *testing.T, mutate func(*Config)) *Client {
	t.Helper()
	cfg := Config{
		APIURL:       m.server.URL,
		Node:         "pve1",
		TokenID:      m.tokenID,
		TokenSecret:  m.tokenSecret,
		Storage:      "local-lvm",
		Bridge:       "vmbr1",
		VMIDMin:      10000,
		VMIDMax:      19999,
		CACertFile:   writeServerCAPEM(t, m.server),
		PollInterval: 5 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("proxmox.New: %v", err)
	}
	return c
}

func (m *mockPVE) seedGuest(r resource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.ID == "" {
		r.ID = fmt.Sprintf("%s/%d", r.Type, r.VMID)
	}
	m.guests[r.VMID] = &mockGuest{
		res:    r,
		config: url.Values{},
	}
}

func (m *mockPVE) qgaFileSnapshot(path string) (mockQGAFile, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.qgaFiles[path]
	if !ok || f == nil {
		return mockQGAFile{}, false
	}
	return mockQGAFile{
		isDir: f.isDir,
		data:  slices.Clone(f.data),
		mode:  f.mode,
	}, true
}

func (m *mockPVE) setGuestConfig(vmid int, cfg url.Values) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.guests[vmid].config = cloneValues(cfg)
}

func (m *mockPVE) setGuestQGANet(vmid, errCount int, ifaces []qgaInterface) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.guests[vmid]
	g.qgaNetErrCount = errCount
	g.qgaIfaces = slices.Clone(ifaces)
}

func (m *mockPVE) setGuestLXCNet(vmid, errCount int, ifaces []lxcInterface) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.guests[vmid]
	g.lxcNetErrCount = errCount
	g.lxcIfaces = slices.Clone(ifaces)
}

func (m *mockPVE) snapshotRequests() []recordedReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedReq, len(m.requests))
	for i, req := range m.requests {
		out[i] = recordedReq{
			Method:   req.Method,
			Path:     req.Path,
			RawQuery: req.RawQuery,
			Form:     cloneValues(req.Form),
			Body:     slices.Clone(req.Body),
		}
	}
	return out
}

func (m *mockPVE) resetRequests() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = nil
}

func (m *mockPVE) guestSnapshot(vmid int) (mockGuest, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.guests[vmid]
	if !ok {
		return mockGuest{}, false
	}
	cp := *g
	cp.config = cloneValues(g.config)
	cp.cloneForm = cloneValues(g.cloneForm)
	cp.deleteQuery = cloneValues(g.deleteQuery)
	cp.resizes = make([]url.Values, len(g.resizes))
	for i, r := range g.resizes {
		cp.resizes[i] = cloneValues(r)
	}
	cp.shutdowns = make([]url.Values, len(g.shutdowns))
	for i, s := range g.shutdowns {
		cp.shutdowns[i] = cloneValues(s)
	}
	return cp, true
}

func (m *mockPVE) newTaskLocked(node, action string, polls int, exitStatus string) string {
	m.nextTaskID++
	upid := fmt.Sprintf("UPID:%s:%08x:00000001:65000000:%s:homehost@pve!worker:", node, m.nextTaskID, action)
	m.tasks[upid] = &mockTask{
		pollsRemaining: polls,
		exitStatus:     exitStatus,
	}
	return upid
}

func writePVEData(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func writePVEError(w http.ResponseWriter, code int, msg string, errs map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	payload := map[string]any{
		"data":    nil,
		"message": msg,
	}
	if len(errs) > 0 {
		payload["errors"] = errs
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func (m *mockPVE) serveHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	override := m.overrideHandler
	m.mu.Unlock()
	if override != nil && override(w, r) {
		return
	}

	body, _ := io.ReadAll(r.Body)
	var form url.Values
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		form, _ = url.ParseQuery(string(body))
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.requests = append(m.requests, recordedReq{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Form:     cloneValues(form),
		Body:     slices.Clone(body),
	})

	wantAuth := "PVEAPIToken=" + m.tokenID + "=" + m.tokenSecret
	if r.Header.Get("Authorization") != wantAuth {
		writePVEError(w, http.StatusUnauthorized, "authentication failure", nil)
		return
	}

	path := r.URL.Path
	switch {
	case path == "/api2/json/cluster/resources" && r.Method == http.MethodGet:
		vmids := make([]int, 0, len(m.guests))
		for id, g := range m.guests {
			if !g.deleted {
				vmids = append(vmids, id)
			}
		}
		slices.Sort(vmids)
		list := make([]resource, 0, len(vmids))
		for _, id := range vmids {
			list = append(list, m.guests[id].res)
		}
		writePVEData(w, list)
		return

	case path == "/api2/json/pools" && r.Method == http.MethodPost:
		poolID := form.Get("poolid")
		if poolID == "" {
			writePVEError(w, http.StatusBadRequest, "missing poolid", nil)
			return
		}
		if _, exists := m.pools[poolID]; exists {
			writePVEError(w, http.StatusInternalServerError, fmt.Sprintf("pool '%s' already exists", poolID), nil)
			return
		}
		m.pools[poolID] = form.Get("comment")
		writePVEData(w, nil)
		return

	case strings.HasPrefix(path, "/api2/json/pools/") && r.Method == http.MethodGet:
		poolID := strings.TrimPrefix(path, "/api2/json/pools/")
		comment, exists := m.pools[poolID]
		if !exists {
			writePVEError(w, http.StatusNotFound, fmt.Sprintf("pool '%s' does not exist", poolID), nil)
			return
		}
		writePVEData(w, map[string]string{"poolid": poolID, "comment": comment})
		return

	case strings.HasPrefix(path, "/api2/json/nodes/"):
		m.serveNodeLocked(w, r, strings.TrimPrefix(path, "/api2/json/nodes/"), form, body)
		return

	default:
		writePVEError(w, http.StatusNotFound, "unknown endpoint "+path, nil)
	}
}

func (m *mockPVE) serveNodeLocked(w http.ResponseWriter, r *http.Request, rest string, form url.Values, body []byte) {
	node, afterNode, ok := strings.Cut(rest, "/")
	if !ok {
		writePVEError(w, http.StatusNotFound, "missing node subpath", nil)
		return
	}

	if afterTasks, isTask := strings.CutPrefix(afterNode, "tasks/"); isTask {
		if upid, isStatus := strings.CutSuffix(afterTasks, "/status"); isStatus && r.Method == http.MethodGet {
			task, exists := m.tasks[upid]
			if !exists {
				writePVEError(w, http.StatusNotFound, "task does not exist", nil)
				return
			}
			if task.pollsRemaining > 0 {
				task.pollsRemaining--
				writePVEData(w, taskStatus{Status: "running"})
				return
			}
			writePVEData(w, taskStatus{Status: "stopped", ExitStatus: task.exitStatus})
			return
		}
	}

	parts := strings.Split(afterNode, "/")
	if len(parts) < 2 {
		writePVEError(w, http.StatusNotFound, "invalid guest path", nil)
		return
	}
	kind := parts[0]
	if kind != "qemu" && kind != "lxc" {
		writePVEError(w, http.StatusNotFound, "invalid guest kind "+kind, nil)
		return
	}
	vmid, err := strconv.Atoi(parts[1])
	if err != nil {
		writePVEError(w, http.StatusBadRequest, "invalid vmid", nil)
		return
	}
	sub := strings.Join(parts[2:], "/")

	g, exists := m.guests[vmid]
	if !exists || g.deleted || g.res.Node != node || g.res.Type != kind {
		writePVEError(w, http.StatusNotFound, fmt.Sprintf("guest %s/%d does not exist", kind, vmid), nil)
		return
	}

	switch {
	case sub == "clone" && r.Method == http.MethodPost:
		if g.res.Template != 1 {
			writePVEError(w, http.StatusBadRequest, "source is not a template", nil)
			return
		}
		newID, err := strconv.Atoi(form.Get("newid"))
		if err != nil {
			writePVEError(w, http.StatusBadRequest, "invalid newid", nil)
			return
		}
		if msg, conflict := m.cloneConflicts[newID]; conflict {
			delete(m.cloneConflicts, newID)
			writePVEError(w, http.StatusInternalServerError, msg, nil)
			return
		}
		if existing, taken := m.guests[newID]; taken && !existing.deleted {
			writePVEError(w, http.StatusInternalServerError, fmt.Sprintf("VM %d already exists", newID), nil)
			return
		}
		guestName := form.Get("name")
		if kind == "lxc" {
			guestName = form.Get("hostname")
		}
		m.guests[newID] = &mockGuest{
			res: resource{
				ID:       fmt.Sprintf("%s/%d", kind, newID),
				Type:     kind,
				Node:     node,
				VMID:     newID,
				Name:     guestName,
				Pool:     form.Get("pool"),
				Status:   "stopped",
				Template: 0,
				MaxDisk:  g.res.MaxDisk,
			},
			cloneForm: cloneValues(form),
			config:    url.Values{},
		}
		upid := m.newTaskLocked(node, "clone", 1, "OK")
		writePVEData(w, upid)

	case sub == "config" && r.Method == http.MethodGet:
		out := make(map[string]string, len(g.config))
		for k, vals := range g.config {
			if len(vals) > 0 {
				out[k] = vals[0]
			}
		}
		writePVEData(w, out)

	case sub == "config" && r.Method == http.MethodPut:
		if m.configErr != nil {
			writePVEError(w, http.StatusInternalServerError, m.configErr.Error(), nil)
			return
		}
		g.config = cloneValues(form)
		if tags := form.Get("tags"); tags != "" {
			g.res.Tags = tags
		}
		writePVEData(w, nil)

	case sub == "resize" && r.Method == http.MethodPut:
		g.resizes = append(g.resizes, cloneValues(form))
		if sz := strings.TrimSuffix(form.Get("size"), "G"); sz != form.Get("size") {
			if gib, err := strconv.ParseInt(sz, 10, 64); err == nil && gib > 0 {
				g.res.MaxDisk = gib << 30
			}
		}
		upid := m.newTaskLocked(node, "resize", 0, "OK")
		writePVEData(w, upid)

	case sub == "status/start" && r.Method == http.MethodPost:
		g.starts++
		g.res.Status = "running"
		upid := m.newTaskLocked(node, "start", 0, "OK")
		writePVEData(w, upid)

	case sub == "status/shutdown" && r.Method == http.MethodPost:
		g.shutdowns = append(g.shutdowns, cloneValues(form))
		if m.shutdownFail {
			upid := m.newTaskLocked(node, "shutdown", 0, "VM quit/powerdown failed - got timeout")
			writePVEData(w, upid)
			return
		}
		g.res.Status = "stopped"
		upid := m.newTaskLocked(node, "shutdown", 0, "OK")
		writePVEData(w, upid)

	case sub == "status/stop" && r.Method == http.MethodPost:
		g.stops++
		g.res.Status = "stopped"
		upid := m.newTaskLocked(node, "stop", 0, "OK")
		writePVEData(w, upid)

	case sub == "status/current" && r.Method == http.MethodGet:
		writePVEData(w, currentStatusResp{Status: g.res.Status})

	case sub == "" && r.Method == http.MethodDelete:
		g.deleted = true
		g.deleteQuery = cloneValues(r.URL.Query())
		upid := m.newTaskLocked(node, "delete", 0, "OK")
		writePVEData(w, upid)

	case kind == "qemu" && sub == "agent/network-get-interfaces" && r.Method == http.MethodGet:
		if g.qgaNetErrCount > 0 {
			g.qgaNetErrCount--
			writePVEError(w, http.StatusInternalServerError, "QEMU guest agent is not running", nil)
			return
		}
		writePVEData(w, qgaNetResp{Result: slices.Clone(g.qgaIfaces)})

	case kind == "lxc" && sub == "interfaces" && r.Method == http.MethodGet:
		if g.lxcNetErrCount > 0 {
			g.lxcNetErrCount--
			writePVEError(w, http.StatusInternalServerError, "container network not ready", nil)
			return
		}
		writePVEData(w, slices.Clone(g.lxcIfaces))

	case kind == "qemu" && sub == "agent/exec" && r.Method == http.MethodPost:
		var req qgaExecReq
		if err := json.Unmarshal(body, &req); err != nil {
			writePVEError(w, http.StatusBadRequest, "invalid json: "+err.Error(), nil)
			return
		}
		m.qgaCalls = append(m.qgaCalls, req)
		m.nextPID++
		pid := m.nextPID
		m.execProcs[pid] = m.handleQGAExecLocked(vmid, req)
		writePVEData(w, qgaExecResp{PID: pid})

	case kind == "qemu" && sub == "agent/exec-status" && r.Method == http.MethodGet:
		pid, err := strconv.Atoi(r.URL.Query().Get("pid"))
		if err != nil {
			writePVEError(w, http.StatusBadRequest, "invalid pid", nil)
			return
		}
		proc, ok := m.execProcs[pid]
		if !ok {
			writePVEError(w, http.StatusNotFound, "unknown pid", nil)
			return
		}
		if proc.hanging {
			writePVEData(w, map[string]any{"exited": 0})
			return
		}
		if proc.pollsRemaining > 0 {
			proc.pollsRemaining--
			writePVEData(w, map[string]any{"exited": 0})
			return
		}
		writePVEData(w, proc.status)

	default:
		writePVEError(w, http.StatusNotFound, fmt.Sprintf("unknown guest endpoint %s %s", r.Method, sub), nil)
	}
}

func (m *mockPVE) handleQGAExecLocked(vmid int, req qgaExecReq) *mockExecProc {
	if m.qgaHandler != nil {
		if proc := m.qgaHandler(vmid, req); proc != nil {
			return proc
		}
	}
	if len(req.Command) >= 3 && req.Command[0] == "/bin/kill" {
		return &mockExecProc{status: map[string]any{"exited": true, "exitcode": 0}}
	}
	if len(req.Command) >= 4 && req.Command[0] == "/bin/rm" && req.Command[1] == "-f" && req.Command[2] == "--" {
		delete(m.qgaTmpFiles, req.Command[3])
		return &mockExecProc{status: map[string]any{"exited": true, "exitcode": 0}}
	}
	if len(req.Command) >= 8 && req.Command[0] == "/bin/bash" && req.Command[3] == "-c" && req.Command[5] == "homehost-read" {
		path := req.Command[6]
		limit, _ := strconv.Atoi(req.Command[7])
		f, ok := m.qgaFiles[path]
		if !ok {
			return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 44}}
		}
		if f.isDir {
			return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 21}}
		}
		head := f.data
		if limit < len(head) {
			head = head[:limit]
		}
		return &mockExecProc{
			status: map[string]any{
				"exited":   1,
				"exitcode": 0,
				"out-data": base64.StdEncoding.EncodeToString(head),
			},
		}
	}
	if len(req.Command) >= 4 && req.Command[0] == "/bin/sh" && req.Command[1] == "-c" {
		switch req.Command[3] {
		case "homehost-write":
			if len(req.Command) < 6 {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 2, "err-data": "missing args"}}
			}
			path := req.Command[4]
			modeStr := req.Command[5]
			if existing, ok := m.qgaFiles[path]; ok && existing.isDir {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 21}}
			}
			decoded, err := base64.StdEncoding.DecodeString(req.InputData)
			if err != nil {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 1, "err-data": err.Error()}}
			}
			m.qgaFiles[path] = &mockQGAFile{data: decoded, mode: modeStr}
			return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 0}}

		case "homehost-mktemp":
			if len(req.Command) < 5 {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 2, "err-data": "missing path"}}
			}
			if existing, ok := m.qgaFiles[req.Command[4]]; ok && existing.isDir {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 21}}
			}
			m.qgaTmpSeq++
			tmpPath := filepath.Join(filepath.Dir(req.Command[4]), fmt.Sprintf(".homehost.mock%d", m.qgaTmpSeq))
			m.qgaTmpFiles[tmpPath] = nil
			return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 0, "out-data": tmpPath + "\n"}}

		case "homehost-append":
			if len(req.Command) < 5 {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 2, "err-data": "missing tmpPath"}}
			}
			tmpPath := req.Command[4]
			m.qgaChunks++
			if m.failChunkAt > 0 && m.qgaChunks == m.failChunkAt {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 1, "err-data": "simulated chunk failure"}}
			}
			if _, ok := m.qgaTmpFiles[tmpPath]; !ok {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 1, "err-data": "missing tmp file"}}
			}
			decoded, err := base64.StdEncoding.DecodeString(req.InputData)
			if err != nil {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 1, "err-data": err.Error()}}
			}
			m.qgaTmpFiles[tmpPath] = append(m.qgaTmpFiles[tmpPath], decoded...)
			return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 0}}

		case "homehost-commit":
			if len(req.Command) < 7 {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 2, "err-data": "missing commit args"}}
			}
			modeStr := req.Command[4]
			tmpPath := req.Command[5]
			destPath := req.Command[6]
			if existing, ok := m.qgaFiles[destPath]; ok && existing.isDir {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 21}}
			}
			data, ok := m.qgaTmpFiles[tmpPath]
			if !ok {
				return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 1, "err-data": "missing tmp file"}}
			}
			m.qgaFiles[destPath] = &mockQGAFile{data: slices.Clone(data), mode: modeStr}
			delete(m.qgaTmpFiles, tmpPath)
			return &mockExecProc{status: map[string]any{"exited": 1, "exitcode": 0}}
		}
	}
	return &mockExecProc{status: map[string]any{"exited": true, "exitcode": 0}}
}

// listenNonLoopbackIPv4 binds a TCP listener on a local non-loopback,
// non-link-local, non-unspecified IPv4 address so validGuestIPv4 accepts the
// reported container IP while dialing reaches our in-process SSH server.
func listenNonLoopbackIPv4(t *testing.T) (net.Listener, string) {
	t.Helper()
	tryIP := func(ip net.IP) (net.Listener, string, bool) {
		ip4 := ip.To4()
		if ip4 == nil {
			return nil, "", false
		}
		addr, ok := netip.AddrFromSlice(ip4)
		if !ok || !addr.Is4() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() || addr.IsMulticast() {
			return nil, "", false
		}
		ln, err := net.Listen("tcp4", net.JoinHostPort(addr.String(), "0"))
		if err != nil {
			return nil, "", false
		}
		return ln, addr.String(), true
	}

	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok || ipNet.IP == nil {
					continue
				}
				if ln, ipStr, ok := tryIP(ipNet.IP); ok {
					return ln, ipStr
				}
			}
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			if ln, ipStr, ok := tryIP(ipNet.IP); ok {
				return ln, ipStr
			}
		}
	}
	t.Fatal("no usable non-loopback IPv4 interface address for in-process LXC SSH test server")
	return nil, ""
}

// testSSHServer is a real in-process golang.org/x/crypto/ssh server executing
// session commands via /bin/sh for LXC SSH tests.
type testSSHServer struct {
	ln      net.Listener
	guestIP string
	port    int

	mu            sync.Mutex
	hostSigners   []ssh.Signer
	allowedPubKey []byte
	stallSessions bool
	commands      []string
	activeConns   map[net.Conn]struct{}
	closed        bool

	wg sync.WaitGroup
}

func startTestSSHServer(t *testing.T, hostSigner ssh.Signer, workerPub ssh.PublicKey) *testSSHServer {
	t.Helper()
	ln, guestIP := listenNonLoopbackIPv4(t)
	s := &testSSHServer{
		ln:            ln,
		guestIP:       guestIP,
		port:          ln.Addr().(*net.TCPAddr).Port,
		hostSigners:   []ssh.Signer{hostSigner},
		allowedPubKey: slices.Clone(workerPub.Marshal()),
		activeConns:   make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.close)
	return s
}

func (s *testSSHServer) setHostSigners(signers ...ssh.Signer) {
	s.mu.Lock()
	s.hostSigners = slices.Clone(signers)
	s.mu.Unlock()
}

func (s *testSSHServer) setStallSessions(stall bool) {
	s.mu.Lock()
	s.stallSessions = stall
	s.mu.Unlock()
}

func (s *testSSHServer) shouldStallSessions() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stallSessions
}

func (s *testSSHServer) execCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.commands)
}

func (s *testSSHServer) serverConfig() *ssh.ServerConfig {
	s.mu.Lock()
	hostSigners := slices.Clone(s.hostSigners)
	allowed := slices.Clone(s.allowedPubKey)
	s.mu.Unlock()

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() != "root" {
				return nil, fmt.Errorf("unexpected ssh user %q", conn.User())
			}
			if !bytes.Equal(key.Marshal(), allowed) {
				return nil, errors.New("unauthorized worker public key")
			}
			return &ssh.Permissions{}, nil
		},
	}
	for _, hs := range hostSigners {
		cfg.AddHostKey(hs)
	}
	return cfg
}

func (s *testSSHServer) acceptLoop() {
	defer s.wg.Done()
	for {
		rawConn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = rawConn.Close()
			return
		}
		s.activeConns[rawConn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()

		go s.handleConn(rawConn)
	}
}

func (s *testSSHServer) handleConn(rawConn net.Conn) {
	defer func() {
		_ = rawConn.Close()
		s.mu.Lock()
		delete(s.activeConns, rawConn)
		s.mu.Unlock()
		s.wg.Done()
	}()

	sshConn, chans, reqs, err := ssh.NewServerConn(rawConn, s.serverConfig())
	if err != nil {
		return
	}
	defer sshConn.Close()

	var connWg sync.WaitGroup
	connWg.Add(1)
	go func() {
		defer connWg.Done()
		ssh.DiscardRequests(reqs)
	}()

	for newChan := range chans {
		if s.shouldStallSessions() {
			// Leave the channel open request unanswered until client closes on timeout.
			continue
		}
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "unsupported channel type")
			continue
		}
		ch, sessReqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		connWg.Add(1)
		go func(c ssh.Channel, r <-chan *ssh.Request) {
			defer connWg.Done()
			s.handleSession(c, r)
		}(ch, sessReqs)
	}
	connWg.Wait()
}

func (s *testSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()

	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()

	var execWg sync.WaitGroup
	for req := range reqs {
		switch req.Type {
		case "exec":
			var payload struct {
				Command string
			}
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			s.mu.Lock()
			s.commands = append(s.commands, payload.Command)
			s.mu.Unlock()

			if err := req.Reply(true, nil); err != nil {
				continue
			}
			execWg.Add(1)
			go func(command string) {
				defer execWg.Done()
				cmd := exec.CommandContext(execCtx, "/bin/sh", "-c", command)
				cmd.Stdin = ch
				cmd.Stdout = ch
				cmd.Stderr = ch.Stderr()
				cmd.WaitDelay = 500 * time.Millisecond

				err := cmd.Run()
				code := 0
				if err != nil {
					var exitErr *exec.ExitError
					if errors.As(err, &exitErr) {
						code = exitErr.ExitCode()
						if code < 0 {
							code = 1
						}
					} else {
						code = 1
					}
				}
				status := struct{ Status uint32 }{Status: uint32(code)}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&status))
				_ = ch.CloseWrite()
				_ = ch.Close()
			}(payload.Command)

		case "signal":
			cancelExec()
			if req.WantReply {
				_ = req.Reply(true, nil)
			}

		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
	cancelExec()
	execWg.Wait()
}

func (s *testSSHServer) close() {
	s.mu.Lock()
	s.closed = true
	conns := make([]net.Conn, 0, len(s.activeConns))
	for c := range s.activeConns {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
	_ = s.ln.Close()
	s.wg.Wait()
}

// -----------------------------------------------------------------------------
// 1. Config & TLS Security
// -----------------------------------------------------------------------------

func TestConfigValidationAndTLS(t *testing.T) {
	t.Parallel()

	secret := "tok-" + randomHex(t, 16)
	workerSigner, _, _ := generateSSHKey(t)
	badPEMFile := filepath.Join(t.TempDir(), "invalid.pem")
	if err := os.WriteFile(badPEMFile, []byte("not a valid certificate"), 0o600); err != nil {
		t.Fatalf("write invalid pem: %v", err)
	}
	missingPEMFile := filepath.Join(t.TempDir(), "missing.pem")

	baseCfg := func() Config {
		return Config{
			APIURL:      "https://pve.example.test:8006",
			Node:        "pve1",
			TokenID:     "homehost@pve!worker",
			TokenSecret: secret,
			Storage:     "local-lvm",
		}
	}

	invalidCases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:    "empty APIURL",
			mutate:  func(c *Config) { c.APIURL = "" },
			wantErr: "APIURL is required",
		},
		{
			name:    "http APIURL rejected",
			mutate:  func(c *Config) { c.APIURL = "http://pve.example.test:8006" },
			wantErr: "https",
		},
		{
			name:    "APIURL with userinfo rejected",
			mutate:  func(c *Config) { c.APIURL = "https://user@pve.example.test:8006" },
			wantErr: "userinfo",
		},
		{
			name:    "APIURL with query rejected",
			mutate:  func(c *Config) { c.APIURL = "https://pve.example.test:8006?a=1" },
			wantErr: "query",
		},
		{
			name:    "invalid Node",
			mutate:  func(c *Config) { c.Node = "pve/1" },
			wantErr: "invalid Node",
		},
		{
			name:    "empty TokenID",
			mutate:  func(c *Config) { c.TokenID = "" },
			wantErr: "TokenID is required",
		},
		{
			name:    "root@pam token refused",
			mutate:  func(c *Config) { c.TokenID = "root@pam!worker" },
			wantErr: "refusing root@pam",
		},
		{
			name:    "ROOT@PAM token refused case-insensitively",
			mutate:  func(c *Config) { c.TokenID = "ROOT@PAM!admin" },
			wantErr: "refusing root@pam",
		},
		{
			name:    "malformed TokenID",
			mutate:  func(c *Config) { c.TokenID = "homehost@pve" },
			wantErr: "invalid TokenID",
		},
		{
			name:    "empty TokenSecret",
			mutate:  func(c *Config) { c.TokenSecret = "" },
			wantErr: "TokenSecret is required",
		},
		{
			name:    "TokenSecret with newline",
			mutate:  func(c *Config) { c.TokenSecret = secret + "\n" },
			wantErr: "CR or LF",
		},
		{
			name:    "invalid Storage",
			mutate:  func(c *Config) { c.Storage = "../bad" },
			wantErr: "invalid Storage",
		},
		{
			name:    "invalid Bridge",
			mutate:  func(c *Config) { c.Bridge = "bad/bridge" },
			wantErr: "invalid Bridge",
		},
		{
			name:    "invalid EnvTag",
			mutate:  func(c *Config) { c.EnvTag = "Prod_Invalid" },
			wantErr: "invalid EnvTag",
		},
		{
			name:    "VLANTag negative",
			mutate:  func(c *Config) { c.VLANTag = -1 },
			wantErr: "VLANTag",
		},
		{
			name:    "VLANTag above 4094",
			mutate:  func(c *Config) { c.VLANTag = 4095 },
			wantErr: "VLANTag",
		},
		{
			name:    "VMIDMin below 100",
			mutate:  func(c *Config) { c.VMIDMin = 99 },
			wantErr: "VMIDMin",
		},
		{
			name:    "VMIDMax equal to VMIDMin",
			mutate:  func(c *Config) { c.VMIDMin, c.VMIDMax = 10000, 10000 },
			wantErr: "VMIDMax",
		},
		{
			name:    "VMIDMax below VMIDMin",
			mutate:  func(c *Config) { c.VMIDMin, c.VMIDMax = 15000, 10000 },
			wantErr: "VMIDMax",
		},
		{
			name:    "VMIDMax above ceiling",
			mutate:  func(c *Config) { c.VMIDMax = 1000000000 },
			wantErr: "VMIDMax",
		},
		{
			name:    "SSHPort out of range",
			mutate:  func(c *Config) { c.SSHPort = 70000 },
			wantErr: "SSHPort",
		},
		{
			name:    "negative PollInterval",
			mutate:  func(c *Config) { c.PollInterval = -time.Millisecond },
			wantErr: "PollInterval",
		},
		{
			name:    "unreadable CACertFile",
			mutate:  func(c *Config) { c.CACertFile = missingPEMFile },
			wantErr: "read CACertFile",
		},
		{
			name:    "invalid PEM CACertFile",
			mutate:  func(c *Config) { c.CACertFile = badPEMFile },
			wantErr: "no valid PEM certificates",
		},
		{
			name:    "WorkerSSHKey without HostKeys refused",
			mutate:  func(c *Config) { c.WorkerSSHKey = workerSigner; c.HostKeys = nil },
			wantErr: "HostKeys lookup is required when WorkerSSHKey is set",
		},
		{
			name:    "non-IPv4 TenantCIDR rejected",
			mutate:  func(c *Config) { c.TenantCIDR = netip.MustParsePrefix("2001:db8::/64") },
			wantErr: "TenantCIDR",
		},
		{
			name:    "non-IPv4 ExcludeIP rejected",
			mutate:  func(c *Config) { c.ExcludeIP = netip.MustParseAddr("2001:db8::1") },
			wantErr: "ExcludeIP",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseCfg()
			tc.mutate(&cfg)
			_, err := New(cfg)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}

	t.Run("defaults and capabilities", func(t *testing.T) {
		c, err := New(baseCfg())
		if err != nil {
			t.Fatalf("New valid config: %v", err)
		}
		caps := c.Capabilities()
		want := worker.Capabilities{
			Name:                    "proxmox",
			CloudInitUserData:       false,
			ContainerNetworkManaged: true,
		}
		if caps != want {
			t.Fatalf("Capabilities() = %+v, want %+v", caps, want)
		}
	})

	t.Run("TLS verification modes", func(t *testing.T) {
		pve := newMockPVE(t)
		ctx := context.Background()

		// Default TLS rejects self-signed httptest certificate.
		defaultClient, err := New(Config{
			APIURL:       pve.server.URL,
			Node:         "pve1",
			TokenID:      pve.tokenID,
			TokenSecret:  pve.tokenSecret,
			Storage:      "local-lvm",
			PollInterval: 5 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New default TLS client: %v", err)
		}
		if _, err := defaultClient.Exists(ctx, "tenant-a", "req-none"); err == nil {
			t.Fatal("expected default TLS to reject self-signed certificate")
		}

		// Custom PEM CACertFile written from ts.Certificate() succeeds.
		caClient := pve.newClient(t, nil)
		exists, err := caClient.Exists(ctx, "tenant-a", "req-none")
		if err != nil || exists {
			t.Fatalf("CACertFile client Exists() = (%v, %v), want (false, nil)", exists, err)
		}

		// InsecureSkipVerify: true succeeds without CACertFile.
		insecureClient, err := New(Config{
			APIURL:             pve.server.URL,
			Node:               "pve1",
			TokenID:            pve.tokenID,
			TokenSecret:        pve.tokenSecret,
			Storage:            "local-lvm",
			InsecureSkipVerify: true,
			PollInterval:       5 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New insecure TLS client: %v", err)
		}
		exists, err = insecureClient.Exists(ctx, "tenant-a", "req-none")
		if err != nil || exists {
			t.Fatalf("InsecureSkipVerify client Exists() = (%v, %v), want (false, nil)", exists, err)
		}
	})

	t.Run("TokenSecret never leaks in errors", func(t *testing.T) {
		pve := newMockPVE(t)
		ctx := context.Background()
		c := pve.newClient(t, nil)
		leaked := pve.tokenSecret

		// 1. JSON API error echoing TokenSecret in message and errors map.
		pve.mu.Lock()
		pve.overrideHandler = func(w http.ResponseWriter, r *http.Request) bool {
			writePVEError(w, http.StatusForbidden, "bad token "+leaked, map[string]string{
				"key-" + leaked: "val-" + leaked,
			})
			return true
		}
		pve.mu.Unlock()

		_, err := c.Exists(ctx, "tenant-a", "req-1")
		if err == nil {
			t.Fatal("expected JSON API error")
		}
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("TokenSecret leaked in JSON API error: %v", err)
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in JSON API error: %v", err)
		}

		// 2. Non-JSON plain-text HTTP error echoing TokenSecret.
		pve.mu.Lock()
		pve.overrideHandler = func(w http.ResponseWriter, r *http.Request) bool {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream failure with "+leaked)
			return true
		}
		pve.mu.Unlock()

		_, err = c.Exists(ctx, "tenant-a", "req-1")
		if err == nil {
			t.Fatal("expected plain-text HTTP error")
		}
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("TokenSecret leaked in plain-text error: %v", err)
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in plain-text error: %v", err)
		}

		// 3. Task failure echoing TokenSecret in exitstatus.
		pve.mu.Lock()
		pve.overrideHandler = nil
		upid := pve.newTaskLocked("pve1", "leak", 0, "task failed: "+leaked)
		pve.mu.Unlock()

		err = c.waitTask(ctx, upid)
		if err == nil {
			t.Fatal("expected task failure error")
		}
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("TokenSecret leaked in task error: %v", err)
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in task error: %v", err)
		}

		// 4. Transport error echoing TokenSecret.
		transportClient, err := New(Config{
			APIURL:       "https://pve.example.test:8006",
			Node:         "pve1",
			TokenID:      pve.tokenID,
			TokenSecret:  leaked,
			Storage:      "local-lvm",
			PollInterval: 5 * time.Millisecond,
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					return nil, errors.New("dial failed with header " + leaked)
				}),
			},
		})
		if err != nil {
			t.Fatalf("New transport client: %v", err)
		}
		_, err = transportClient.Exists(ctx, "tenant-a", "req-1")
		if err == nil {
			t.Fatal("expected transport error")
		}
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("TokenSecret leaked in transport error: %v", err)
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected [REDACTED] marker in transport error: %v", err)
		}
	})

	t.Run("HTTP redirect refused without forwarding PVEAPIToken", func(t *testing.T) {
		pve := newMockPVE(t)
		ctx := context.Background()

		var redirectMu sync.Mutex
		var redirectHits int
		var forwardedAuth string
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectMu.Lock()
			redirectHits++
			forwardedAuth = r.Header.Get("Authorization")
			redirectMu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(redirectTarget.Close)

		pve.mu.Lock()
		pve.overrideHandler = func(w http.ResponseWriter, r *http.Request) bool {
			http.Redirect(w, r, redirectTarget.URL+"/steal", http.StatusFound)
			return true
		}
		pve.mu.Unlock()

		// Default client refuses 302 redirect.
		c := pve.newClient(t, nil)
		_, err := c.Exists(ctx, "tenant-a", "req-1")
		if err == nil || !strings.Contains(err.Error(), "redirect refused") {
			t.Fatalf("expected redirect refusal error, got %v", err)
		}

		// Custom HTTPClient also has CheckRedirect overridden to refuse redirects.
		customClient := pve.newClient(t, func(cfg *Config) {
			cfg.HTTPClient = pve.server.Client()
		})
		_, err = customClient.Exists(ctx, "tenant-a", "req-1")
		if err == nil || !strings.Contains(err.Error(), "redirect refused") {
			t.Fatalf("expected custom HTTPClient redirect refusal, got %v", err)
		}

		redirectMu.Lock()
		hits := redirectHits
		auth := forwardedAuth
		redirectMu.Unlock()
		if hits != 0 || auth != "" {
			t.Fatalf("redirect target was contacted (hits=%d, auth=%q); PVEAPIToken must never follow redirects", hits, auth)
		}
	})
}

// -----------------------------------------------------------------------------
// 2. Blast-Radius Containment
// -----------------------------------------------------------------------------

func TestBlastRadiusGuard(t *testing.T) {
	t.Parallel()

	pve := newMockPVE(t)
	ctx := context.Background()

	// Seed five untouchable guests across all blast-radius boundaries.
	forbidden := []struct {
		label string
		res   resource
	}{
		{
			label: "outside VMIDMin range",
			res: resource{
				Type: "qemu", Node: "pve1", VMID: 100, Name: "req-11111111",
				Pool: "tenant-alice", Status: "running", Template: 0, Tags: "homehost;env-prod",
			},
		},
		{
			label: "outside VMIDMax range",
			res: resource{
				Type: "qemu", Node: "pve1", VMID: 20000, Name: "req-22222222",
				Pool: "tenant-alice", Status: "running", Template: 0, Tags: "homehost",
			},
		},
		{
			label: "missing exact homehost tag",
			res: resource{
				Type: "qemu", Node: "pve1", VMID: 10050, Name: "req-untagged",
				Pool: "tenant-alice", Status: "running", Template: 0, Tags: "env-prod;homehost-fake",
			},
		},
		{
			label: "on another node",
			res: resource{
				Type: "qemu", Node: "pve2", VMID: 10051, Name: "req-othernode",
				Pool: "tenant-alice", Status: "running", Template: 0, Tags: "homehost",
			},
		},
		{
			label: "marked as template",
			res: resource{
				Type: "qemu", Node: "pve1", VMID: 10052, Name: "req-istemplate",
				Pool: "tenant-alice", Status: "stopped", Template: 1, Tags: "homehost",
			},
		},
		{
			label: "in another tenant pool",
			res: resource{
				Type: "lxc", Node: "pve1", VMID: 10053, Name: "req-otherpool",
				Pool: "tenant-other", Status: "running", Template: 0, Tags: "homehost",
			},
		},
		{
			label: "empty pool rejected under strict pool isolation",
			res: resource{
				Type: "qemu", Node: "pve1", VMID: 10054, Name: "req-nopool",
				Pool: "", Status: "running", Template: 0, Tags: "homehost",
			},
		},
	}
	for _, f := range forbidden {
		pve.seedGuest(f.res)
	}

	c := pve.newClient(t, nil)

	for _, f := range forbidden {
		t.Run(f.label, func(t *testing.T) {
			name := f.res.Name

			exists, err := c.Exists(ctx, "tenant-alice", name)
			if err != nil || exists {
				t.Fatalf("Exists(%s) = (%v, %v), want (false, nil)", name, exists, err)
			}

			if _, err := c.State(ctx, "tenant-alice", name); !errors.Is(err, worker.ErrNotFound) {
				t.Fatalf("State(%s) err = %v, want worker.ErrNotFound", name, err)
			}
			if err := c.SetPower(ctx, "tenant-alice", name, "stop"); !errors.Is(err, worker.ErrNotFound) {
				t.Fatalf("SetPower(stop, %s) err = %v, want worker.ErrNotFound", name, err)
			}
			if err := c.SetPower(ctx, "tenant-alice", name, "start"); !errors.Is(err, worker.ErrNotFound) {
				t.Fatalf("SetPower(start, %s) err = %v, want worker.ErrNotFound", name, err)
			}
			if err := c.Delete(ctx, "tenant-alice", name); !errors.Is(err, worker.ErrNotFound) {
				t.Fatalf("Delete(%s) err = %v, want worker.ErrNotFound", name, err)
			}

			execRes := c.Exec(ctx, "tenant-alice", name, []string{"/bin/id"}, time.Second)
			if execRes.ExitCode != nil || !strings.Contains(execRes.Output, worker.ErrNotFound.Error()) {
				t.Fatalf("Exec(%s) = %+v, want nil ExitCode with ErrNotFound output", name, execRes)
			}

			runRes := c.Run(ctx, "tenant-alice", name, worker.RunSpec{
				Argv:     []string{"/bin/id"},
				Timeout:  time.Second,
				MaxBytes: 1024,
			})
			if !errors.Is(runRes.Err, worker.ErrNotFound) {
				t.Fatalf("Run(%s) err = %v, want worker.ErrNotFound", name, runRes.Err)
			}

			if _, _, err := c.ReadFile(ctx, "tenant-alice", name, "/etc/hostname", 1024); !errors.Is(err, worker.ErrNotFound) {
				t.Fatalf("ReadFile(%s) err = %v, want worker.ErrNotFound", name, err)
			}
			if err := c.WriteFile(ctx, "tenant-alice", name, "/tmp/out", []byte("data"), 0o600); !errors.Is(err, worker.ErrNotFound) {
				t.Fatalf("WriteFile(%s) err = %v, want worker.ErrNotFound", name, err)
			}
		})
	}

	// Verify ZERO node/guest calls (stop/shutdown/delete/exec/etc.) were ever issued.
	for _, req := range pve.snapshotRequests() {
		if req.Path != "/api2/json/cluster/resources" {
			t.Fatalf("blast-radius violation: unexpected API request %s %s", req.Method, req.Path)
		}
	}

	// Verify Launch fails closed if a matched template's VMID overlaps [VMIDMin, VMIDMax].
	t.Run("template VMID overlapping tenant range rejected", func(t *testing.T) {
		pve.resetRequests()
		pve.seedGuest(resource{
			Type:     "qemu",
			Node:     "pve1",
			VMID:     10500,
			Name:     "homehost-ubuntu-2404-vm",
			Status:   "stopped",
			Template: 1,
		})

		err := c.Launch(ctx, "tenant-alice", "req-overlap", worker.LaunchSpec{
			Image:     "homehost/ubuntu-24.04/vm",
			VM:        true,
			CPU:       2,
			MemoryMiB: 2048,
		})
		if err == nil {
			t.Fatal("expected Launch to refuse template inside tenant VMID range")
		}
		if !strings.Contains(err.Error(), "inside managed tenant range") {
			t.Fatalf("unexpected error: %v", err)
		}
		if errors.Is(err, worker.ErrImageMissing) {
			t.Fatalf("overlapping template should not wrap ErrImageMissing: %v", err)
		}
		for _, req := range pve.snapshotRequests() {
			if strings.Contains(req.Path, "/clone") {
				t.Fatalf("unexpected clone request on overlapping template: %s %s", req.Method, req.Path)
			}
		}
	})

	t.Run("invalid project path traversal rejected", func(t *testing.T) {
		pve.resetRequests()
		for _, badProj := range []string{"..", ".", "-bad", "tenant/evil", ""} {
			if _, err := c.Exists(ctx, badProj, "req-11111111"); err == nil || !strings.Contains(err.Error(), "invalid project") {
				t.Fatalf("Exists(%q) err = %v, want invalid project error", badProj, err)
			}
			if err := c.EnsureProject(ctx, badProj); err == nil || !strings.Contains(err.Error(), "invalid project") {
				t.Fatalf("EnsureProject(%q) err = %v, want invalid project error", badProj, err)
			}
		}
		if reqs := pve.snapshotRequests(); len(reqs) != 0 {
			t.Fatalf("expected zero API requests for invalid project names, got %d", len(reqs))
		}
	})

	t.Run("duplicate instance names fail closed with ambiguity error", func(t *testing.T) {
		pve.resetRequests()
		pve.seedGuest(resource{
			Type: "qemu", Node: "pve1", VMID: 10060, Name: "req-dup",
			Pool: "tenant-alice", Status: "running", Template: 0, Tags: "homehost",
		})
		pve.seedGuest(resource{
			Type: "qemu", Node: "pve1", VMID: 10061, Name: "req-dup",
			Pool: "tenant-alice", Status: "running", Template: 0, Tags: "homehost",
		})

		if _, err := c.Exists(ctx, "tenant-alice", "req-dup"); err == nil || !strings.Contains(err.Error(), "multiple instances named") {
			t.Fatalf("Exists(req-dup) err = %v, want ambiguity error", err)
		}
		if _, err := c.State(ctx, "tenant-alice", "req-dup"); err == nil || !strings.Contains(err.Error(), "multiple instances named") || errors.Is(err, worker.ErrNotFound) {
			t.Fatalf("State(req-dup) err = %v, want non-ErrNotFound ambiguity error", err)
		}
		if err := c.SetPower(ctx, "tenant-alice", "req-dup", "stop"); err == nil || !strings.Contains(err.Error(), "multiple instances named") {
			t.Fatalf("SetPower(req-dup) err = %v, want ambiguity error", err)
		}
		if err := c.Delete(ctx, "tenant-alice", "req-dup"); err == nil || !strings.Contains(err.Error(), "multiple instances named") {
			t.Fatalf("Delete(req-dup) err = %v, want ambiguity error", err)
		}
		for _, req := range pve.snapshotRequests() {
			if req.Path != "/api2/json/cluster/resources" {
				t.Fatalf("ambiguity guard violation: unexpected API request %s %s", req.Method, req.Path)
			}
		}
	})

	t.Run("cleanupPartial refuses deleting unowned VMIDs", func(t *testing.T) {
		pve.resetRequests()

		// Out of tenant VMID range.
		c.cleanupPartial(ctx, "tenant-alice", "req-11111111", "qemu", 100)
		// Wrong tenant pool.
		c.cleanupPartial(ctx, "tenant-alice", "req-otherpool", "lxc", 10053)
		// Empty pool.
		c.cleanupPartial(ctx, "tenant-alice", "req-nopool", "qemu", 10054)
		// Wrong instance name.
		c.cleanupPartial(ctx, "tenant-alice", "req-wrongname", "qemu", 10060)
		// Template guest.
		c.cleanupPartial(ctx, "tenant-alice", "req-istemplate", "qemu", 10052)
		// Different node.
		c.cleanupPartial(ctx, "tenant-alice", "req-othernode", "qemu", 10051)

		for _, req := range pve.snapshotRequests() {
			if req.Method != http.MethodGet || req.Path != "/api2/json/cluster/resources" {
				t.Fatalf("cleanupPartial issued forbidden request %s %s", req.Method, req.Path)
			}
		}
		for _, vmid := range []int{100, 10051, 10052, 10053, 10054, 10060} {
			g, ok := pve.guestSnapshot(vmid)
			if !ok || g.deleted {
				t.Fatalf("unowned VMID %d was modified/deleted by cleanupPartial", vmid)
			}
		}
	})
}

// -----------------------------------------------------------------------------
// 3. VM Full Lifecycle
// -----------------------------------------------------------------------------

func TestVMLifecycle(t *testing.T) {
	t.Parallel()

	pve := newMockPVE(t)
	ctx := context.Background()

	// Seed VM template 9003 (10 GiB root disk).
	pve.seedGuest(resource{
		Type:     "qemu",
		Node:     "pve1",
		VMID:     9003,
		Name:     "homehost-ubuntu-2404-vm",
		Status:   "stopped",
		Template: 1,
		MaxDisk:  10 << 30,
	})

	c := pve.newClient(t, func(cfg *Config) {
		cfg.EnvTag = "prod"
		cfg.VLANTag = 42
	})

	// 1. EnsureProject creates pool and is idempotent on repeat.
	if err := c.EnsureProject(ctx, "tenant-alice"); err != nil {
		t.Fatalf("EnsureProject first call: %v", err)
	}
	if err := c.EnsureProject(ctx, "tenant-alice"); err != nil {
		t.Fatalf("EnsureProject repeat call: %v", err)
	}
	poolPosts := 0
	for _, req := range pve.snapshotRequests() {
		if req.Method == http.MethodPost && req.Path == "/api2/json/pools" {
			poolPosts++
		}
	}
	if poolPosts != 1 {
		t.Fatalf("expected 1 POST /pools across two EnsureProject calls, got %d", poolPosts)
	}

	// 2. Launch VM and verify clone, config, resize, and start parameters.
	_, _, normalizedPub := generateSSHKey(t)
	rawPubWithComment := normalizedPub + " alice@laptop"

	err := c.Launch(ctx, "tenant-alice", "req-vm01", worker.LaunchSpec{
		Image:       "homehost/ubuntu-24.04/vm",
		VM:          true,
		CPU:         4,
		MemoryMiB:   4096,
		RootSizeGiB: 25,
		SSHPubkey:   rawPubWithComment,
		IPv6:        "2001:db8:1::10",
		IPv6Gateway: "2001:db8:1::1",
	})
	if err != nil {
		t.Fatalf("Launch VM: %v", err)
	}

	clonedFrom9003 := false
	for _, req := range pve.snapshotRequests() {
		if req.Method == http.MethodPost && req.Path == "/api2/json/nodes/pve1/qemu/9003/clone" {
			clonedFrom9003 = true
		}
	}
	if !clonedFrom9003 {
		t.Fatal("expected VM launch to clone template 9003")
	}

	g, ok := pve.guestSnapshot(10000)
	if !ok {
		t.Fatal("expected VM to be allocated at VMID 10000")
	}
	if g.cloneForm.Get("newid") != "10000" || g.cloneForm.Get("name") != "req-vm01" || g.cloneForm.Get("pool") != "tenant-alice" || g.cloneForm.Get("full") != "0" {
		t.Fatalf("unexpected clone form: %v", g.cloneForm)
	}
	if g.config.Get("agent") != "enabled=1,fstrim_cloned_disks=1" {
		t.Fatalf("agent = %q, want enabled=1,fstrim_cloned_disks=1", g.config.Get("agent"))
	}
	if g.config.Get("cores") != "4" {
		t.Fatalf("cores = %q, want 4", g.config.Get("cores"))
	}
	if g.config.Get("memory") != "4096" {
		t.Fatalf("memory = %q, want 4096", g.config.Get("memory"))
	}
	if g.config.Get("tags") != "homehost;env-prod" {
		t.Fatalf("tags = %q, want homehost;env-prod", g.config.Get("tags"))
	}
	if g.config.Get("net0") != "virtio,bridge=vmbr1,tag=42,firewall=1" {
		t.Fatalf("net0 = %q, want virtio,bridge=vmbr1,tag=42,firewall=1", g.config.Get("net0"))
	}
	if g.config.Get("ciuser") != "root" {
		t.Fatalf("ciuser = %q, want root", g.config.Get("ciuser"))
	}
	if g.config.Get("ipconfig0") != "ip=dhcp,ip6=2001:db8:1::10/64,gw6=2001:db8:1::1" {
		t.Fatalf("ipconfig0 = %q", g.config.Get("ipconfig0"))
	}
	if g.config.Get("nameserver") != ipv6Nameservers {
		t.Fatalf("nameserver = %q, want %q", g.config.Get("nameserver"), ipv6Nameservers)
	}
	gotSSHKeys := g.config.Get("sshkeys")
	if !strings.Contains(gotSSHKeys, "%20") || strings.Contains(gotSSHKeys, "+") {
		t.Fatalf("sshkeys must use %%20 encoding without '+': %q", gotSSHKeys)
	}
	decodedKey, err := url.PathUnescape(gotSSHKeys)
	if err != nil || decodedKey != normalizedPub {
		t.Fatalf("decoded sshkeys = (%q, %v), want %q", decodedKey, err, normalizedPub)
	}
	if len(g.resizes) != 1 || g.resizes[0].Get("disk") != "scsi0" || g.resizes[0].Get("size") != "25G" {
		t.Fatalf("unexpected resizes: %v", g.resizes)
	}
	if g.starts != 1 || g.res.Status != "running" {
		t.Fatalf("expected VM started once and running, got starts=%d status=%q", g.starts, g.res.Status)
	}

	exists, err := c.Exists(ctx, "tenant-alice", "req-vm01")
	if err != nil || !exists {
		t.Fatalf("Exists(req-vm01) = (%v, %v), want (true, nil)", exists, err)
	}

	// 3. State tolerates HTTP 500 while QGA boots, then returns first valid non-loopback IPv4 sorted by iface name.
	pve.setGuestQGANet(10000, 1, []qgaInterface{
		{
			Name: "aa0",
			IPAddresses: []qgaIPAddress{
				{IPAddress: "0.0.0.0", IPAddressType: "ipv4"},
				{IPAddress: "169.254.1.5", IPAddressType: "ipv4"},
				{IPAddress: "224.0.0.1", IPAddressType: "ipv4"},
			},
		},
		{
			Name: "eth1",
			IPAddresses: []qgaIPAddress{
				{IPAddress: "10.0.0.20", IPAddressType: "ipv4"},
				{IPAddress: "2001:db8:1::10", IPAddressType: "ipv6"},
			},
		},
		{
			Name: "lo",
			IPAddresses: []qgaIPAddress{
				{IPAddress: "127.0.0.1", IPAddressType: "ipv4"},
			},
		},
		{
			Name: "eth0",
			IPAddresses: []qgaIPAddress{
				{IPAddress: "10.0.0.10", IPAddressType: "ipv4"},
			},
		},
		{
			Name: "zzz0",
			IPAddresses: []qgaIPAddress{
				{IPAddress: "127.0.0.9", IPAddressType: "ipv4"},
			},
		},
	})

	stBooting, err := c.State(ctx, "tenant-alice", "req-vm01")
	if err != nil {
		t.Fatalf("State while QGA booting: %v", err)
	}
	if stBooting.Status != "Running" || stBooting.IPv4 != "" {
		t.Fatalf("booting State = %+v, want {Running \"\"}", stBooting)
	}

	stReady, err := c.State(ctx, "tenant-alice", "req-vm01")
	if err != nil {
		t.Fatalf("State after QGA ready: %v", err)
	}
	if stReady.Status != "Running" || stReady.IPv4 != "10.0.0.10" {
		t.Fatalf("ready State = %+v, want {Running 10.0.0.10}", stReady)
	}

	// 4. SetPower: graceful stop, start, and fallback to hard stop when shutdown fails.
	if err := c.SetPower(ctx, "tenant-alice", "req-vm01", "stop"); err != nil {
		t.Fatalf("SetPower(stop): %v", err)
	}
	g, _ = pve.guestSnapshot(10000)
	if len(g.shutdowns) != 1 || g.stops != 0 || g.res.Status != "stopped" {
		t.Fatalf("expected graceful shutdown only, got shutdowns=%d stops=%d status=%q", len(g.shutdowns), g.stops, g.res.Status)
	}

	if err := c.SetPower(ctx, "tenant-alice", "req-vm01", "start"); err != nil {
		t.Fatalf("SetPower(start): %v", err)
	}
	g, _ = pve.guestSnapshot(10000)
	if g.starts != 2 || g.res.Status != "running" {
		t.Fatalf("expected start to resume VM, got starts=%d status=%q", g.starts, g.res.Status)
	}

	pve.mu.Lock()
	pve.shutdownFail = true
	pve.mu.Unlock()

	if err := c.SetPower(ctx, "tenant-alice", "req-vm01", "stop"); err != nil {
		t.Fatalf("SetPower(stop with shutdown failure fallback): %v", err)
	}
	pve.mu.Lock()
	pve.shutdownFail = false
	pve.mu.Unlock()

	g, _ = pve.guestSnapshot(10000)
	if len(g.shutdowns) != 2 || g.stops != 1 || g.res.Status != "stopped" {
		t.Fatalf("expected shutdown fallback to hard stop, got shutdowns=%d stops=%d status=%q", len(g.shutdowns), g.stops, g.res.Status)
	}

	// 5. Delete stops if running and purges with purge=1&destroy-unreferenced-disks=1.
	if err := c.SetPower(ctx, "tenant-alice", "req-vm01", "start"); err != nil {
		t.Fatalf("SetPower(start before delete): %v", err)
	}
	if err := c.Delete(ctx, "tenant-alice", "req-vm01"); err != nil {
		t.Fatalf("Delete(req-vm01): %v", err)
	}
	g, _ = pve.guestSnapshot(10000)
	if !g.deleted || g.stops != 2 {
		t.Fatalf("expected running VM to be force-stopped and deleted, got deleted=%v stops=%d", g.deleted, g.stops)
	}
	if g.deleteQuery.Get("purge") != "1" || g.deleteQuery.Get("destroy-unreferenced-disks") != "1" {
		t.Fatalf("unexpected delete query: %v", g.deleteQuery)
	}
	exists, err = c.Exists(ctx, "tenant-alice", "req-vm01")
	if err != nil || exists {
		t.Fatalf("Exists after Delete = (%v, %v), want (false, nil)", exists, err)
	}

	// 6. Post-clone failure (config PUT error) cleans up orphaned clone VMID.
	pve.mu.Lock()
	pve.configErr = errors.New("storage config rejected")
	pve.mu.Unlock()

	err = c.Launch(ctx, "tenant-alice", "req-orphan", worker.LaunchSpec{
		Image:     "homehost/ubuntu-24.04/vm",
		VM:        true,
		CPU:       2,
		MemoryMiB: 2048,
	})
	if err == nil {
		t.Fatal("expected Launch to fail when config PUT fails")
	}
	pve.mu.Lock()
	pve.configErr = nil
	pve.mu.Unlock()

	g, ok = pve.guestSnapshot(10000)
	if !ok || !g.deleted || g.res.Name != "req-orphan" {
		t.Fatalf("expected orphaned clone VMID 10000 to be cleaned up, ok=%v deleted=%v name=%q", ok, g.deleted, g.res.Name)
	}
	if g.deleteQuery.Get("purge") != "1" || g.deleteQuery.Get("destroy-unreferenced-disks") != "1" {
		t.Fatalf("orphan cleanup delete missing purge flags: %v", g.deleteQuery)
	}

	// 7. VMID conflict retry on clone succeeds on next free VMID (10001).
	pve.mu.Lock()
	pve.cloneConflicts[10000] = "VM 10000 already exists"
	pve.mu.Unlock()

	err = c.Launch(ctx, "tenant-alice", "req-retry", worker.LaunchSpec{
		Image:       "homehost/ubuntu-24.04/vm",
		VM:          true,
		CPU:         2,
		MemoryMiB:   2048,
		RootSizeGiB: 8, // <= template's 10 GiB -> resize skipped
	})
	if err != nil {
		t.Fatalf("Launch with VMID conflict retry: %v", err)
	}
	g, ok = pve.guestSnapshot(10001)
	if !ok || g.deleted || g.res.Name != "req-retry" {
		t.Fatalf("expected retry clone at VMID 10001, got ok=%v deleted=%v name=%q", ok, g.deleted, g.res.Name)
	}
	if len(g.resizes) != 0 {
		t.Fatalf("expected resize skipped when RootSizeGiB <= template MaxDisk, got %v", g.resizes)
	}
}

// -----------------------------------------------------------------------------
// 4. LXC Lifecycle & GPU Template Selection
// -----------------------------------------------------------------------------

func TestLXCLifecycleAndGPU(t *testing.T) {
	t.Parallel()

	pve := newMockPVE(t)
	ctx := context.Background()

	// Seed standard LXC template (9001) and VM template (9003); omit GPU template initially.
	pve.seedGuest(resource{
		Type:     "lxc",
		Node:     "pve1",
		VMID:     9001,
		Name:     "homehost-ubuntu-2404-container",
		Status:   "stopped",
		Template: 1,
		MaxDisk:  8 << 30,
	})
	pve.seedGuest(resource{
		Type:     "qemu",
		Node:     "pve1",
		VMID:     9003,
		Name:     "homehost-ubuntu-2404-vm",
		Status:   "stopped",
		Template: 1,
		MaxDisk:  10 << 30,
	})

	c := pve.newClient(t, nil)

	// 1. Regular LXC launch preserves template features/dev0, configures net0, resizes rootfs, reads IPv4.
	err := c.Launch(ctx, "tenant-bob", "req-ct01", worker.LaunchSpec{
		Image:       "homehost/ubuntu-24.04/container",
		VM:          false,
		CPU:         2,
		MemoryMiB:   2048,
		RootSizeGiB: 20,
		Nesting:     true,
		IPv6:        "2001:db8:2::10",
		IPv6Gateway: "2001:db8:2::1",
	})
	if err != nil {
		t.Fatalf("Launch LXC: %v", err)
	}

	g, ok := pve.guestSnapshot(10000)
	if !ok || g.res.Type != "lxc" {
		t.Fatalf("expected LXC guest at VMID 10000, ok=%v type=%q", ok, g.res.Type)
	}
	if g.cloneForm.Get("hostname") != "req-ct01" || g.cloneForm.Get("pool") != "tenant-bob" {
		t.Fatalf("unexpected LXC clone form: %v", g.cloneForm)
	}
	if g.config.Get("cores") != "2" || g.config.Get("memory") != "2048" || g.config.Get("tags") != "homehost" {
		t.Fatalf("unexpected LXC core config: %v", g.config)
	}
	wantNet0 := "name=eth0,bridge=vmbr1,ip=dhcp,ip6=2001:db8:2::10/64,gw6=2001:db8:2::1,firewall=1"
	if g.config.Get("net0") != wantNet0 {
		t.Fatalf("LXC net0 = %q, want %q", g.config.Get("net0"), wantNet0)
	}
	if g.config.Get("nameserver") != ipv6Nameservers {
		t.Fatalf("LXC nameserver = %q, want %q", g.config.Get("nameserver"), ipv6Nameservers)
	}
	if g.config.Has("features") {
		t.Fatalf("LXC config must not send features (preserving template nesting): %v", g.config)
	}
	for k := range g.config {
		if strings.HasPrefix(k, "dev") {
			t.Fatalf("LXC config must not send %q (preserving template device mounts): %v", k, g.config)
		}
	}
	if len(g.resizes) != 1 || g.resizes[0].Get("disk") != "rootfs" || g.resizes[0].Get("size") != "20G" {
		t.Fatalf("unexpected LXC resizes: %v", g.resizes)
	}
	if g.starts != 1 || g.res.Status != "running" {
		t.Fatalf("expected LXC started and running, got starts=%d status=%q", g.starts, g.res.Status)
	}

	pve.setGuestLXCNet(10000, 1, []lxcInterface{
		{Name: "lo", Inet: "127.0.0.1/8"},
		{Name: "eth0", Inet: "10.10.0.5/24"},
	})
	stBoot, err := c.State(ctx, "tenant-bob", "req-ct01")
	if err != nil || stBoot.Status != "Running" || stBoot.IPv4 != "" {
		t.Fatalf("LXC booting State = (%+v, %v), want ({Running \"\"}, nil)", stBoot, err)
	}
	stReady, err := c.State(ctx, "tenant-bob", "req-ct01")
	if err != nil || stReady.Status != "Running" || stReady.IPv4 != "10.10.0.5" {
		t.Fatalf("LXC ready State = (%+v, %v), want ({Running 10.10.0.5}, nil)", stReady, err)
	}

	// 2. GPU LXC fails closed with worker.ErrImageMissing when GPU template is absent.
	err = c.Launch(ctx, "tenant-bob", "req-gpu-miss", worker.LaunchSpec{
		Image:     "homehost/ubuntu-24.04/container",
		VM:        false,
		GPU:       true,
		CPU:       4,
		MemoryMiB: 8192,
	})
	if !errors.Is(err, worker.ErrImageMissing) {
		t.Fatalf("GPU LXC missing template err = %v, want worker.ErrImageMissing", err)
	}

	// 3. GPU LXC clones homehost-ubuntu-2404-container-gpu when present and preserves dev0/features.
	pve.seedGuest(resource{
		Type:     "lxc",
		Node:     "pve1",
		VMID:     9002,
		Name:     "homehost-ubuntu-2404-container-gpu",
		Status:   "stopped",
		Template: 1,
		MaxDisk:  12 << 30,
	})
	pve.resetRequests()

	err = c.Launch(ctx, "tenant-bob", "req-gpu01", worker.LaunchSpec{
		Image:       "homehost/ubuntu-24.04/container",
		VM:          false,
		GPU:         true,
		CPU:         4,
		MemoryMiB:   8192,
		RootSizeGiB: 30,
	})
	if err != nil {
		t.Fatalf("Launch GPU LXC: %v", err)
	}
	clonedFromGPU := false
	for _, req := range pve.snapshotRequests() {
		if req.Method == http.MethodPost && req.Path == "/api2/json/nodes/pve1/lxc/9002/clone" {
			clonedFromGPU = true
		}
	}
	if !clonedFromGPU {
		t.Fatal("expected GPU LXC to clone template 9002 (homehost-ubuntu-2404-container-gpu)")
	}
	gpuGuest, ok := pve.guestSnapshot(10001)
	if !ok || gpuGuest.res.Name != "req-gpu01" {
		t.Fatalf("expected GPU LXC at VMID 10001, ok=%v name=%q", ok, gpuGuest.res.Name)
	}
	if gpuGuest.config.Has("features") || gpuGuest.config.Has("dev0") {
		t.Fatalf("GPU LXC config must not overwrite features/dev0: %v", gpuGuest.config)
	}

	// 4. VM with GPU: true is refused outright.
	pve.resetRequests()
	err = c.Launch(ctx, "tenant-bob", "req-vm-gpu", worker.LaunchSpec{
		Image:     "homehost/ubuntu-24.04/vm",
		VM:        true,
		GPU:       true,
		CPU:       4,
		MemoryMiB: 8192,
	})
	if err == nil || !strings.Contains(err.Error(), "cannot share the GPU") {
		t.Fatalf("expected VM+GPU launch refusal, got err=%v", err)
	}
	if reqs := pve.snapshotRequests(); len(reqs) != 0 {
		t.Fatalf("expected zero API calls on refused VM+GPU launch, got %d", len(reqs))
	}
}

func TestStateGuestIPv4SSRFAndPVE81LXC(t *testing.T) {
	t.Parallel()

	pve := newMockPVE(t)
	ctx := context.Background()

	c := pve.newClient(t, func(cfg *Config) {
		cfg.TenantCIDR = netip.MustParsePrefix("10.10.0.0/24")
		cfg.ExcludeIP = netip.MustParseAddr("10.10.0.1")
	})

	t.Run("QEMU VM pins IPv4 to net0 MAC, TenantCIDR, and ExcludeIP", func(t *testing.T) {
		pve.seedGuest(resource{
			Type:   "qemu",
			Node:   "pve1",
			VMID:   10030,
			Name:   "req-vm-ssrf",
			Pool:   "tenant-sec",
			Status: "running",
			Tags:   "homehost",
		})
		pve.setGuestConfig(10030, url.Values{
			"net0": {"virtio=AA:BB:CC:DD:EE:01,bridge=vmbr1,firewall=1"},
		})
		pve.setGuestQGANet(10030, 0, []qgaInterface{
			{
				// Sorts before eth0, inside TenantCIDR, but wrong MAC -> must ignore.
				Name:            "a0",
				HardwareAddress: "11:22:33:44:55:66",
				IPAddresses:     []qgaIPAddress{{IPAddress: "10.10.0.99", IPAddressType: "ipv4"}},
			},
			{
				// Malicious dummy interface advertising control-plane/LAN IP -> must ignore.
				Name:            "z0",
				HardwareAddress: "11:22:33:44:55:77",
				IPAddresses:     []qgaIPAddress{{IPAddress: "192.168.1.16", IPAddressType: "ipv4"}},
			},
			{
				// Matching MAC (lowercase to test normalization) with invalid/excluded/out-of-CIDR IPs before real IP.
				Name:            "eth0",
				HardwareAddress: "aa:bb:cc:dd:ee:01",
				IPAddresses: []qgaIPAddress{
					{IPAddress: "0.0.0.0", IPAddressType: "ipv4"},
					{IPAddress: "127.0.0.2", IPAddressType: "ipv4"},
					{IPAddress: "169.254.10.20", IPAddressType: "ipv4"},
					{IPAddress: "224.0.0.251", IPAddressType: "ipv4"},
					{IPAddress: "10.10.0.1", IPAddressType: "ipv4"},    // ExcludeIP
					{IPAddress: "192.168.1.16", IPAddressType: "ipv4"}, // outside TenantCIDR
					{IPAddress: "10.10.0.42", IPAddressType: "ipv4"},   // valid
				},
			},
		})

		st, err := c.State(ctx, "tenant-sec", "req-vm-ssrf")
		if err != nil {
			t.Fatalf("State(req-vm-ssrf): %v", err)
		}
		if st.Status != "Running" || st.IPv4 != "10.10.0.42" {
			t.Fatalf("State = %+v, want {Running 10.10.0.42}", st)
		}

		// When the MAC-matched NIC carries only excluded / out-of-CIDR IPs, return empty IPv4.
		pve.setGuestQGANet(10030, 0, []qgaInterface{
			{
				Name:            "z0",
				HardwareAddress: "11:22:33:44:55:77",
				IPAddresses:     []qgaIPAddress{{IPAddress: "10.10.0.99", IPAddressType: "ipv4"}},
			},
			{
				Name:            "eth0",
				HardwareAddress: "aa:bb:cc:dd:ee:01",
				IPAddresses: []qgaIPAddress{
					{IPAddress: "10.10.0.1", IPAddressType: "ipv4"},
					{IPAddress: "192.168.1.16", IPAddressType: "ipv4"},
				},
			},
		})
		stBlocked, err := c.State(ctx, "tenant-sec", "req-vm-ssrf")
		if err != nil {
			t.Fatalf("State(req-vm-ssrf blocked): %v", err)
		}
		if stBlocked.Status != "Running" || stBlocked.IPv4 != "" {
			t.Fatalf("State with only disallowed IPs = %+v, want {Running \"\"}", stBlocked)
		}
	})

	t.Run("LXC PVE 8.1+ ip-addresses array with net0 MAC, TenantCIDR, and ExcludeIP", func(t *testing.T) {
		pve.seedGuest(resource{
			Type:   "lxc",
			Node:   "pve1",
			VMID:   10031,
			Name:   "req-lxc-pve81",
			Pool:   "tenant-sec",
			Status: "running",
			Tags:   "homehost",
		})
		pve.setGuestConfig(10031, url.Values{
			"net0": {"name=eth0,bridge=vmbr1,hwaddr=AA:BB:CC:DD:EE:02,ip=dhcp,firewall=1"},
		})
		pve.setGuestLXCNet(10031, 0, []lxcInterface{
			{
				Name:   "a0",
				HWAddr: "00:11:22:33:44:55",
				IPAddresses: []lxcIPAddress{
					{IPAddress: "10.10.0.88", IPAddressType: "inet"},
				},
			},
			{
				Name:   "z0",
				HWAddr: "00:11:22:33:44:99",
				Inet:   "192.168.1.16/24",
			},
			{
				Name:            "eth0",
				HardwareAddress: "aa:bb:cc:dd:ee:02",
				IPAddresses: []lxcIPAddress{
					{IPAddress: "fe80::1", IPAddressType: "inet6"},
					{IPAddress: "10.10.0.1", IPAddressType: "inet"},    // ExcludeIP
					{IPAddress: "192.168.1.16", IPAddressType: "inet"}, // outside TenantCIDR
					{IPAddress: "10.10.0.55", IPAddressType: "inet"},   // valid PVE 8.1+ entry
				},
			},
		})

		st, err := c.State(ctx, "tenant-sec", "req-lxc-pve81")
		if err != nil {
			t.Fatalf("State(req-lxc-pve81): %v", err)
		}
		if st.Status != "Running" || st.IPv4 != "10.10.0.55" {
			t.Fatalf("State = %+v, want {Running 10.10.0.55}", st)
		}
	})
}

// -----------------------------------------------------------------------------
// 5. QEMU Guest Agent Exec, Run, ReadFile, WriteFile
// -----------------------------------------------------------------------------

func TestQEMUGuestAgentOps(t *testing.T) {
	t.Parallel()

	pve := newMockPVE(t)
	ctx := context.Background()

	pve.seedGuest(resource{
		Type:   "qemu",
		Node:   "pve1",
		VMID:   10010,
		Name:   "req-qga",
		Pool:   "tenant-qga",
		Status: "running",
		Tags:   "homehost",
	})

	c := pve.newClient(t, nil)

	t.Run("Exec combines stdout+stderr and truncates tail to 8000 bytes", func(t *testing.T) {
		pve.mu.Lock()
		pve.qgaHandler = func(_ int, req qgaExecReq) *mockExecProc {
			if len(req.Command) > 0 && req.Command[0] == "/bin/noisy" {
				return &mockExecProc{
					pollsRemaining: 1,
					status: map[string]any{
						"exited":   1, // exercises PVE integer flexBool
						"exitcode": 0,
						"out-data": strings.Repeat("A", 5000),
						"err-data": strings.Repeat("B", 5000),
					},
				}
			}
			return nil
		}
		pve.mu.Unlock()
		defer func() {
			pve.mu.Lock()
			pve.qgaHandler = nil
			pve.mu.Unlock()
		}()

		res := c.Exec(ctx, "tenant-qga", "req-qga", []string{"/bin/noisy"}, 2*time.Second)
		if res.TimedOut {
			t.Fatal("unexpected timeout")
		}
		if res.ExitCode == nil || *res.ExitCode != 0 {
			t.Fatalf("ExitCode = %v, want 0 (output=%q)", res.ExitCode, res.Output)
		}
		want := strings.Repeat("A", 3000) + strings.Repeat("B", 5000)
		if len(res.Output) != outputTail || res.Output != want {
			t.Fatalf("Output len=%d (want %d), matches tail=%v", len(res.Output), outputTail, res.Output == want)
		}
	})

	t.Run("Exec timeout kills guest PID via /bin/kill -9", func(t *testing.T) {
		var hungPID int
		pve.mu.Lock()
		pve.qgaCalls = nil
		pve.qgaHandler = func(_ int, req qgaExecReq) *mockExecProc {
			if len(req.Command) > 0 && req.Command[0] == "/bin/hang" {
				hungPID = pve.nextPID
				return &mockExecProc{hanging: true}
			}
			return nil
		}
		pve.mu.Unlock()
		defer func() {
			pve.mu.Lock()
			pve.qgaHandler = nil
			pve.mu.Unlock()
		}()

		res := c.Exec(ctx, "tenant-qga", "req-qga", []string{"/bin/hang"}, 35*time.Millisecond)
		if !res.TimedOut || res.ExitCode != nil {
			t.Fatalf("Exec timeout = %+v, want TimedOut=true ExitCode=nil", res)
		}

		pve.mu.Lock()
		calls := slices.Clone(pve.qgaCalls)
		pid := hungPID
		pve.mu.Unlock()

		wantKill := []string{"/bin/kill", "-9", strconv.Itoa(pid)}
		foundKill := false
		for _, call := range calls {
			if slices.Equal(call.Command, wantKill) {
				foundKill = true
				break
			}
		}
		if !foundKill {
			t.Fatalf("expected agentKill command %v, got calls: %+v", wantKill, calls)
		}
	})

	t.Run("Run separates streams with independent MaxBytes and safe positional Cwd", func(t *testing.T) {
		var capturedCmd []string
		pve.mu.Lock()
		pve.qgaHandler = func(_ int, req qgaExecReq) *mockExecProc {
			capturedCmd = slices.Clone(req.Command)
			return &mockExecProc{
				status: map[string]any{
					"exited":   true,
					"exitcode": 7,
					"out-data": "0123456789ABCDEF",
					"err-data": "xyz",
				},
			}
		}
		pve.mu.Unlock()
		defer func() {
			pve.mu.Lock()
			pve.qgaHandler = nil
			pve.mu.Unlock()
		}()

		maliciousCwd := `/tmp/$(id);echo pwn'"`
		res := c.Run(ctx, "tenant-qga", "req-qga", worker.RunSpec{
			Argv:     []string{"/usr/bin/demo", "arg;1"},
			Cwd:      maliciousCwd,
			Timeout:  time.Second,
			MaxBytes: 6,
		})
		if res.Err != nil || res.TimedOut {
			t.Fatalf("Run unexpected err=%v timedOut=%v", res.Err, res.TimedOut)
		}
		if res.ExitCode == nil || *res.ExitCode != 7 {
			t.Fatalf("ExitCode = %v, want 7", res.ExitCode)
		}
		if string(res.Stdout) != "ABCDEF" || !res.StdoutTruncated {
			t.Fatalf("Stdout = (%q, trunc=%v), want (\"ABCDEF\", true)", res.Stdout, res.StdoutTruncated)
		}
		if string(res.Stderr) != "xyz" || res.StderrTruncated {
			t.Fatalf("Stderr = (%q, trunc=%v), want (\"xyz\", false)", res.Stderr, res.StderrTruncated)
		}

		pve.mu.Lock()
		gotCmd := slices.Clone(capturedCmd)
		pve.mu.Unlock()

		wantCmd := []string{"/bin/sh", "-c", `cd -- "$1" && shift && exec env -- "$@"`, "homehost-cwd", maliciousCwd, "/usr/bin/demo", "arg;1"}
		if !slices.Equal(gotCmd, wantCmd) {
			t.Fatalf("captured QGA command = %#v, want %#v", gotCmd, wantCmd)
		}
		if strings.Contains(gotCmd[2], maliciousCwd) {
			t.Fatalf("malicious Cwd was interpolated into shell script: %q", gotCmd[2])
		}
	})

	t.Run("ReadFile binary, truncation, errors, and path validation", func(t *testing.T) {
		binaryPayload := []byte{0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff, '\n', '\r', 0x00, 0x42}
		pve.mu.Lock()
		pve.qgaFiles["/var/data/bin.dat"] = &mockQGAFile{data: slices.Clone(binaryPayload), mode: "0600"}
		pve.qgaFiles["/var/data/long.txt"] = &mockQGAFile{data: []byte("0123456789abcdef"), mode: "0644"}
		pve.qgaFiles["/var/data/dir"] = &mockQGAFile{isDir: true}
		pve.mu.Unlock()

		// Exact binary read (not truncated).
		got, trunc, err := c.ReadFile(ctx, "tenant-qga", "req-qga", "/var/data/bin.dat", len(binaryPayload))
		if err != nil || trunc || !bytes.Equal(got, binaryPayload) {
			t.Fatalf("ReadFile binary = (%x, trunc=%v, err=%v), want (%x, false, nil)", got, trunc, err, binaryPayload)
		}

		// Truncation detection (maxBytes+1 probe).
		got, trunc, err = c.ReadFile(ctx, "tenant-qga", "req-qga", "/var/data/long.txt", 10)
		if err != nil || !trunc || string(got) != "0123456789" {
			t.Fatalf("ReadFile truncated = (%q, trunc=%v, err=%v), want (\"0123456789\", true, nil)", got, trunc, err)
		}

		// Exit 44 -> worker.ErrNotFound.
		if _, _, err := c.ReadFile(ctx, "tenant-qga", "req-qga", "/var/data/missing", 1024); !errors.Is(err, worker.ErrNotFound) {
			t.Fatalf("ReadFile missing err = %v, want worker.ErrNotFound", err)
		}

		// Exit 21 -> worker.ErrIsDirectory.
		if _, _, err := c.ReadFile(ctx, "tenant-qga", "req-qga", "/var/data/dir", 1024); !errors.Is(err, worker.ErrIsDirectory) {
			t.Fatalf("ReadFile dir err = %v, want worker.ErrIsDirectory", err)
		}

		// Relative and NUL paths rejected before QGA call.
		pve.mu.Lock()
		callsBefore := len(pve.qgaCalls)
		pve.mu.Unlock()

		for _, badPath := range []string{"", "relative/path", "/tmp/bad\x00path"} {
			if _, _, err := c.ReadFile(ctx, "tenant-qga", "req-qga", badPath, 1024); err == nil {
				t.Fatalf("ReadFile(%q) expected invalid path error", badPath)
			}
		}
		pve.mu.Lock()
		callsAfter := len(pve.qgaCalls)
		pve.mu.Unlock()
		if callsAfter != callsBefore {
			t.Fatalf("invalid paths should not invoke QGA: calls %d -> %d", callsBefore, callsAfter)
		}
	})

	t.Run("WriteFile small, default mode, >50KiB multi-chunk binary, and failure cleanup", func(t *testing.T) {
		// Small file with explicit mode 0600.
		small := []byte{0x00, 'h', 'i', 0xff}
		if err := c.WriteFile(ctx, "tenant-qga", "req-qga", "/etc/secret.bin", small, 0o600); err != nil {
			t.Fatalf("WriteFile small: %v", err)
		}
		f, ok := pve.qgaFileSnapshot("/etc/secret.bin")
		if !ok || !bytes.Equal(f.data, small) || f.mode != "0600" {
			t.Fatalf("small file mismatch: ok=%v file=%+v", ok, f)
		}

		// Default mode 0 -> 0644.
		if err := c.WriteFile(ctx, "tenant-qga", "req-qga", "/etc/default.txt", []byte("ok"), 0); err != nil {
			t.Fatalf("WriteFile default mode: %v", err)
		}
		defFile, ok := pve.qgaFileSnapshot("/etc/default.txt")
		if !ok || defFile.mode != "0644" {
			t.Fatalf("default mode file: ok=%v file=%+v, want mode 0644", ok, defFile)
		}

		// Multi-chunk (>50 KiB) binary file (64 KiB -> 3 base64 chunks).
		large := make([]byte, 64*1024)
		for i := range large {
			large[i] = byte((i*131 + 17) & 0xff)
		}
		large[0], large[1], large[2] = 0x00, 0xff, 0xfe

		pve.mu.Lock()
		pve.qgaChunks = 0
		pve.qgaCalls = nil
		pve.mu.Unlock()

		if err := c.WriteFile(ctx, "tenant-qga", "req-qga", "/var/data/large.bin", large, 0o600); err != nil {
			t.Fatalf("WriteFile multi-chunk: %v", err)
		}

		pve.mu.Lock()
		chunks := pve.qgaChunks
		chunkCalls := slices.Clone(pve.qgaCalls)
		tmpRemaining := len(pve.qgaTmpFiles)
		pve.mu.Unlock()
		stored, storedOK := pve.qgaFileSnapshot("/var/data/large.bin")

		if chunks < 2 {
			t.Fatalf("expected multi-chunk upload, got %d chunks", chunks)
		}
		for _, call := range chunkCalls {
			if len(call.Command) >= 4 && call.Command[3] == "homehost-append" {
				if len(call.InputData) > qgaChunkSize {
					t.Fatalf("chunk size %d exceeds qgaChunkSize %d", len(call.InputData), qgaChunkSize)
				}
			}
		}
		if !storedOK {
			t.Fatal("expected multi-chunk file to be committed at /var/data/large.bin")
		}
		if stored.mode != "0600" || !bytes.Equal(stored.data, large) {
			t.Fatalf("reassembled multi-chunk file mismatch (mode=%q, len=%d, want=%d)", stored.mode, len(stored.data), len(large))
		}
		if tmpRemaining != 0 {
			t.Fatalf("expected 0 leftover temp files after commit, got %d", tmpRemaining)
		}

		// Round-trip read back of the 64 KiB file.
		readBack, trunc, err := c.ReadFile(ctx, "tenant-qga", "req-qga", "/var/data/large.bin", len(large))
		if err != nil || trunc || !bytes.Equal(readBack, large) {
			t.Fatalf("ReadFile round-trip mismatch: err=%v trunc=%v equal=%v", err, trunc, bytes.Equal(readBack, large))
		}

		// Mid-upload chunk failure cleans up temp file via /bin/rm -f.
		pve.mu.Lock()
		pve.qgaChunks = 0
		pve.failChunkAt = 2
		pve.mu.Unlock()

		if err := c.WriteFile(ctx, "tenant-qga", "req-qga", "/var/data/fail.bin", large, 0o600); err == nil {
			t.Fatal("expected WriteFile to fail on chunk 2")
		}
		pve.mu.Lock()
		pve.failChunkAt = 0
		leftover := len(pve.qgaTmpFiles)
		pve.mu.Unlock()
		if leftover != 0 {
			t.Fatalf("expected failed multi-chunk write to remove temp file, leftover=%d", leftover)
		}

		// WriteFile onto an existing directory returns worker.ErrIsDirectory (both single and multi-chunk).
		if err := c.WriteFile(ctx, "tenant-qga", "req-qga", "/var/data/dir", []byte("x"), 0o600); !errors.Is(err, worker.ErrIsDirectory) {
			t.Fatalf("WriteFile(small) onto dir err = %v, want worker.ErrIsDirectory", err)
		}
		if err := c.WriteFile(ctx, "tenant-qga", "req-qga", "/var/data/dir", large, 0o600); !errors.Is(err, worker.ErrIsDirectory) {
			t.Fatalf("WriteFile(multi-chunk) onto dir err = %v, want worker.ErrIsDirectory", err)
		}

		// Negative and out-of-range file modes are rejected before invoking QGA.
		pve.mu.Lock()
		modeCallsBefore := len(pve.qgaCalls)
		pve.mu.Unlock()
		for _, badMode := range []int{-1, 0o10000} {
			if err := c.WriteFile(ctx, "tenant-qga", "req-qga", "/etc/badmode.txt", []byte("x"), badMode); err == nil || !strings.Contains(err.Error(), "invalid file mode") {
				t.Fatalf("WriteFile(mode=%o) err = %v, want invalid file mode", badMode, err)
			}
		}
		pve.mu.Lock()
		modeCallsAfter := len(pve.qgaCalls)
		pve.mu.Unlock()
		if modeCallsAfter != modeCallsBefore {
			t.Fatalf("invalid mode should not invoke QGA: calls %d -> %d", modeCallsBefore, modeCallsAfter)
		}
	})
}

// -----------------------------------------------------------------------------
// 6. LXC SSH Exec, Run, ReadFile, WriteFile & Strict Host-Key Pinning
// -----------------------------------------------------------------------------

func TestLXCSSHOpsAndHostKeyPinning(t *testing.T) {
	t.Parallel()

	realHostSigner, _, realHostPub := generateSSHKey(t)
	ecdsaHostSigner, _, ecdsaHostPub := generateECDSASSHKey(t)
	mitmHostSigner, _, mitmHostPub := generateSSHKey(t)
	workerSigner, workerPub, _ := generateSSHKey(t)
	wrongWorkerSigner, _, _ := generateSSHKey(t)

	sshSrv := startTestSSHServer(t, realHostSigner, workerPub)

	pve := newMockPVE(t)
	ctx := context.Background()
	pve.seedGuest(resource{
		Type:   "lxc",
		Node:   "pve1",
		VMID:   10020,
		Name:   "req-lxc-ssh",
		Pool:   "tenant-ssh",
		Status: "running",
		Tags:   "homehost",
	})
	pve.setGuestLXCNet(10020, 0, []lxcInterface{
		{Name: "lo", Inet: "127.0.0.1/8"},
		{Name: "eth0", Inet: sshSrv.guestIP + "/32"},
	})

	newSSHClient := func(t *testing.T, key ssh.Signer, lookup worker.HostKeyLookup) *Client {
		t.Helper()
		return pve.newClient(t, func(cfg *Config) {
			cfg.WorkerSSHKey = key
			cfg.HostKeys = lookup
			cfg.SSHPort = sshSrv.port
		})
	}

	t.Run("first-boot TOFU passes when guest baseline matches server host key", func(t *testing.T) {
		sshSrv.setHostSigners(realHostSigner)
		c := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return "", nil // no persisted keys yet
		})

		res := c.Exec(ctx, "tenant-ssh", "req-lxc-ssh", []string{
			"/bin/sh", "-c", `printf 'baseline-ok\n%s\n%s\n' "$1" "$2"`, "baseline", hostKeysMarker, realHostPub,
		}, 5*time.Second)
		if res.TimedOut || res.ExitCode == nil || *res.ExitCode != 0 {
			t.Fatalf("first-boot TOFU Exec failed: %+v", res)
		}
		if !strings.Contains(res.Output, realHostPub) {
			t.Fatalf("expected guest output to include host key, got %q", res.Output)
		}
		if len(c.getTOFUKey("tenant-ssh", "req-lxc-ssh")) == 0 {
			t.Fatal("expected TOFU key to be recorded under (project, name)")
		}
		if len(c.getTOFUKey("tenant-other", "req-lxc-ssh")) != 0 {
			t.Fatal("expected TOFU key cache to be isolated per project")
		}

		// Changing server host key during TOFU window fails closed before running command.
		sshSrv.setHostSigners(mitmHostSigner)
		before := sshSrv.execCount()
		changedRes := c.Exec(ctx, "tenant-ssh", "req-lxc-ssh", []string{"/bin/sh", "-c", "echo should-not-run"}, 5*time.Second)
		if changedRes.ExitCode != nil || !strings.Contains(changedRes.Output, "changed during TOFU window") {
			t.Fatalf("expected TOFU window change mismatch, got %+v", changedRes)
		}
		if sshSrv.execCount() != before {
			t.Fatal("command executed despite host key change during TOFU window")
		}
		sshSrv.setHostSigners(realHostSigner)
	})

	t.Run("first-boot TOFU fails closed on MitM baseline mismatch", func(t *testing.T) {
		// Attacker presents mitmHostSigner during handshake while guest prints its realHostPub.
		sshSrv.setHostSigners(mitmHostSigner)
		defer sshSrv.setHostSigners(realHostSigner)

		c := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return "", nil
		})

		res := c.Exec(ctx, "tenant-ssh", "req-lxc-ssh", []string{
			"/bin/sh", "-c", `printf 'baseline-ok\n%s\n%s\n' "$1" "$2"`, "baseline", hostKeysMarker, realHostPub,
		}, 5*time.Second)
		if res.ExitCode != nil {
			t.Fatalf("expected nil ExitCode on first-boot MitM mismatch, got %+v", res)
		}
		if !strings.Contains(res.Output, "ssh host key mismatch between handshake and guest baseline") {
			t.Fatalf("unexpected MitM error output: %q", res.Output)
		}
		if len(c.getTOFUKey("tenant-ssh", "req-lxc-ssh")) != 0 {
			t.Fatal("expected TOFU key cache to be cleared after baseline mismatch")
		}
	})

	t.Run("steady-state Run, ReadFile, WriteFile refuse empty HostKeys (no silent TOFU)", func(t *testing.T) {
		sshSrv.setHostSigners(realHostSigner)
		c := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return "", nil
		})

		before := sshSrv.execCount()
		tmpTarget := filepath.Join(t.TempDir(), "notofu")

		runRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{
			Argv:     []string{"/bin/echo", "hi"},
			Timeout:  5 * time.Second,
			MaxBytes: 1024,
		})
		if runRes.Err == nil || !strings.Contains(runRes.Err.Error(), "host keys not pinned") {
			t.Fatalf("Run with empty HostKeys = %+v, want host keys not pinned error", runRes)
		}
		if _, _, err := c.ReadFile(ctx, "tenant-ssh", "req-lxc-ssh", tmpTarget, 1024); err == nil || !strings.Contains(err.Error(), "host keys not pinned") {
			t.Fatalf("ReadFile with empty HostKeys err = %v, want host keys not pinned error", err)
		}
		if err := c.WriteFile(ctx, "tenant-ssh", "req-lxc-ssh", tmpTarget, []byte("x"), 0o600); err == nil || !strings.Contains(err.Error(), "host keys not pinned") {
			t.Fatalf("WriteFile with empty HostKeys err = %v, want host keys not pinned error", err)
		}
		if sshSrv.execCount() != before {
			t.Fatalf("steady-state operations executed %d commands with empty HostKeys", sshSrv.execCount()-before)
		}
	})

	t.Run("HostKeyAlgorithms pinning works for ECDSA and Ed25519 on multi-key server", func(t *testing.T) {
		// Server advertises both Ed25519 and ECDSA P-256 host keys simultaneously.
		sshSrv.setHostSigners(realHostSigner, ecdsaHostSigner)
		defer sshSrv.setHostSigners(realHostSigner)

		// Pinning ECDSA-only negotiates ecdsa-sha2-nistp256 and succeeds.
		ecdsaClient := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return ecdsaHostPub, nil
		})
		res := ecdsaClient.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{
			Argv:     []string{"/bin/sh", "-c", "printf ecdsa-ok"},
			Timeout:  5 * time.Second,
			MaxBytes: 1024,
		})
		if res.Err != nil || res.TimedOut || res.ExitCode == nil || *res.ExitCode != 0 || string(res.Stdout) != "ecdsa-ok" {
			t.Fatalf("ECDSA pinned Run failed: %+v", res)
		}

		// Pinning Ed25519-only negotiates ssh-ed25519 and succeeds.
		edClient := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return realHostPub, nil
		})
		res = edClient.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{
			Argv:     []string{"/bin/sh", "-c", "printf ed25519-ok"},
			Timeout:  5 * time.Second,
			MaxBytes: 1024,
		})
		if res.Err != nil || res.TimedOut || res.ExitCode == nil || *res.ExitCode != 0 || string(res.Stdout) != "ed25519-ok" {
			t.Fatalf("Ed25519 pinned Run failed: %+v", res)
		}
	})

	t.Run("steady-state pinned Exec, Run, ReadFile, WriteFile, and shell-quoting safety", func(t *testing.T) {
		sshSrv.setHostSigners(realHostSigner)
		storedKeys := "\n" + mitmHostPub + "\n" + realHostPub + "\n"
		c := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return storedKeys, nil
		})

		// Exec combines stdout + stderr.
		execRes := c.Exec(ctx, "tenant-ssh", "req-lxc-ssh", []string{
			"/bin/sh", "-c", `printf 'out-1 '; printf 'err-2' >&2`,
		}, 5*time.Second)
		if execRes.TimedOut || execRes.ExitCode == nil || *execRes.ExitCode != 0 {
			t.Fatalf("Exec failed: %+v", execRes)
		}
		if !strings.Contains(execRes.Output, "out-1 ") || !strings.Contains(execRes.Output, "err-2") {
			t.Fatalf("Exec output = %q, want both stdout and stderr", execRes.Output)
		}

		// Run separates stdout and stderr with independent MaxBytes tail truncation.
		runRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{
			Argv:     []string{"/bin/sh", "-c", `printf '0123456789ABCDEF'; printf 'ERR123456789' >&2; exit 3`},
			Timeout:  5 * time.Second,
			MaxBytes: 6,
		})
		if runRes.Err != nil || runRes.TimedOut || runRes.ExitCode == nil || *runRes.ExitCode != 3 {
			t.Fatalf("Run unexpected outcome: %+v", runRes)
		}
		if string(runRes.Stdout) != "ABCDEF" || !runRes.StdoutTruncated {
			t.Fatalf("Run Stdout = (%q, trunc=%v), want (\"ABCDEF\", true)", runRes.Stdout, runRes.StdoutTruncated)
		}
		if string(runRes.Stderr) != "456789" || !runRes.StderrTruncated {
			t.Fatalf("Run Stderr = (%q, trunc=%v), want (\"456789\", true)", runRes.Stderr, runRes.StderrTruncated)
		}

		// Run with shell metacharacters in both Cwd and Argv proves sshShellCommand prevents injection.
		baseDir := t.TempDir()
		weirdDirName := `dir $(printf INJECTED); 'sq' "dq"`
		weirdDir := filepath.Join(baseDir, weirdDirName)
		if err := os.MkdirAll(weirdDir, 0o755); err != nil {
			t.Fatalf("mkdir weirdDir: %v", err)
		}
		weirdArg1 := `$(printf INJECTED);'single'"double"`
		weirdArg2 := "`printf INJECTED` && echo pwn"

		// Direct check of sshShellCommand quoting as well as live execution through /bin/sh.
		quoted := sshShellCommand([]string{"/bin/echo", weirdArg1}, weirdDir)
		if !strings.HasPrefix(quoted, "cd -- '") || !strings.Contains(quoted, " && exec env -- ") {
			t.Fatalf("unexpected sshShellCommand format: %q", quoted)
		}

		injectRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{
			Argv:     []string{"/bin/sh", "-c", `printf '%s\n%s\n%s' "$(basename -- "$PWD")" "$1" "$2"`, "check", weirdArg1, weirdArg2},
			Cwd:      weirdDir,
			Timeout:  5 * time.Second,
			MaxBytes: 4096,
		})
		if injectRes.Err != nil || injectRes.TimedOut || injectRes.ExitCode == nil || *injectRes.ExitCode != 0 {
			t.Fatalf("metacharacter Run failed: %+v (stderr=%q)", injectRes, injectRes.Stderr)
		}
		wantOut := weirdDirName + "\n" + weirdArg1 + "\n" + weirdArg2
		if string(injectRes.Stdout) != wantOut {
			t.Fatalf("shell injection check failed:\ngot:  %q\nwant: %q", string(injectRes.Stdout), wantOut)
		}

		// WriteFile binary payload via stdin with explicit mode 0600 and metacharacters in path.
		binData := make([]byte, 16*1024)
		for i := range binData {
			binData[i] = byte((i*97 + 13) & 0xff)
		}
		binData[0], binData[1], binData[2], binData[3] = 0x00, 0xff, 0xfe, '\n'
		binPath := filepath.Join(baseDir, "payload 'bin' $(x).dat")

		if err := c.WriteFile(ctx, "tenant-ssh", "req-lxc-ssh", binPath, binData, 0o600); err != nil {
			t.Fatalf("SSH WriteFile binary: %v", err)
		}
		onDisk, err := os.ReadFile(binPath)
		if err != nil {
			t.Fatalf("os.ReadFile(%s): %v", binPath, err)
		}
		if !bytes.Equal(onDisk, binData) {
			t.Fatal("SSH WriteFile binary content mismatch on disk")
		}
		info, err := os.Stat(binPath)
		if err != nil {
			t.Fatalf("os.Stat(%s): %v", binPath, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("SSH WriteFile mode = %04o, want 0600", info.Mode().Perm())
		}

		// WriteFile default mode 0 -> 0644.
		defPath := filepath.Join(baseDir, "default.txt")
		if err := c.WriteFile(ctx, "tenant-ssh", "req-lxc-ssh", defPath, []byte("hello"), 0); err != nil {
			t.Fatalf("SSH WriteFile default mode: %v", err)
		}
		defInfo, err := os.Stat(defPath)
		if err != nil {
			t.Fatalf("os.Stat(%s): %v", defPath, err)
		}
		if defInfo.Mode().Perm() != 0o644 {
			t.Fatalf("SSH WriteFile default mode = %04o, want 0644", defInfo.Mode().Perm())
		}

		// WriteFile onto an existing directory returns worker.ErrIsDirectory.
		if err := c.WriteFile(ctx, "tenant-ssh", "req-lxc-ssh", baseDir, []byte("blocked"), 0o600); !errors.Is(err, worker.ErrIsDirectory) {
			t.Fatalf("SSH WriteFile onto dir err = %v, want worker.ErrIsDirectory", err)
		}

		// ReadFile: exact binary, truncation, ErrNotFound, ErrIsDirectory, invalid paths.
		gotBin, trunc, err := c.ReadFile(ctx, "tenant-ssh", "req-lxc-ssh", binPath, len(binData))
		if err != nil || trunc || !bytes.Equal(gotBin, binData) {
			t.Fatalf("SSH ReadFile exact binary: err=%v trunc=%v equal=%v", err, trunc, bytes.Equal(gotBin, binData))
		}

		gotHead, trunc, err := c.ReadFile(ctx, "tenant-ssh", "req-lxc-ssh", binPath, 128)
		if err != nil || !trunc || !bytes.Equal(gotHead, binData[:128]) {
			t.Fatalf("SSH ReadFile truncated: err=%v trunc=%v len=%d", err, trunc, len(gotHead))
		}

		if _, _, err := c.ReadFile(ctx, "tenant-ssh", "req-lxc-ssh", filepath.Join(baseDir, "missing"), 1024); !errors.Is(err, worker.ErrNotFound) {
			t.Fatalf("SSH ReadFile missing err = %v, want worker.ErrNotFound", err)
		}
		if _, _, err := c.ReadFile(ctx, "tenant-ssh", "req-lxc-ssh", baseDir, 1024); !errors.Is(err, worker.ErrIsDirectory) {
			t.Fatalf("SSH ReadFile dir err = %v, want worker.ErrIsDirectory", err)
		}

		beforeInvalid := sshSrv.execCount()
		if _, _, err := c.ReadFile(ctx, "tenant-ssh", "req-lxc-ssh", "relative/path", 1024); err == nil {
			t.Fatal("expected relative path ReadFile error")
		}
		if err := c.WriteFile(ctx, "tenant-ssh", "req-lxc-ssh", "/tmp/nul\x00byte", []byte("x"), 0o600); err == nil {
			t.Fatal("expected NUL path WriteFile error")
		}
		if err := c.WriteFile(ctx, "tenant-ssh", "req-lxc-ssh", defPath, []byte("x"), -1); err == nil || !strings.Contains(err.Error(), "invalid file mode") {
			t.Fatalf("expected negative mode WriteFile error, got %v", err)
		}
		if sshSrv.execCount() != beforeInvalid {
			t.Fatal("invalid paths/modes should be rejected before SSH exec")
		}

		// Run timeout cancels hanging command promptly.
		timeoutRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{
			Argv:     []string{"/bin/sh", "-c", "exec sleep 10"},
			Timeout:  60 * time.Millisecond,
			MaxBytes: 1024,
		})
		if !timeoutRes.TimedOut || timeoutRes.ExitCode != nil {
			t.Fatalf("SSH Run timeout = %+v, want TimedOut=true ExitCode=nil", timeoutRes)
		}
	})

	t.Run("stalled NewSession aborts cleanly within timeout", func(t *testing.T) {
		sshSrv.setHostSigners(realHostSigner)
		sshSrv.setStallSessions(true)
		defer sshSrv.setStallSessions(false)

		c := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return realHostPub, nil
		})

		start := time.Now()
		execRes := c.Exec(ctx, "tenant-ssh", "req-lxc-ssh", []string{"/bin/echo", "hi"}, 80*time.Millisecond)
		if !execRes.TimedOut || execRes.ExitCode != nil {
			t.Fatalf("stalled Exec = %+v, want TimedOut=true ExitCode=nil", execRes)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("stalled Exec took %s, expected prompt abort near 80ms", elapsed)
		}

		start = time.Now()
		runRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{
			Argv:     []string{"/bin/echo", "hi"},
			Timeout:  80 * time.Millisecond,
			MaxBytes: 1024,
		})
		if !runRes.TimedOut || runRes.ExitCode != nil {
			t.Fatalf("stalled Run = %+v, want TimedOut=true ExitCode=nil", runRes)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("stalled Run took %s, expected prompt abort near 80ms", elapsed)
		}

		writeCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		start = time.Now()
		err := c.WriteFile(writeCtx, "tenant-ssh", "req-lxc-ssh", filepath.Join(t.TempDir(), "stalled"), []byte("x"), 0o600)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled WriteFile err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("stalled WriteFile took %s, expected prompt abort near 80ms", elapsed)
		}
	})

	t.Run("mismatched stored HostKeys fails closed and never executes command", func(t *testing.T) {
		sshSrv.setHostSigners(realHostSigner)
		c := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return mitmHostPub, nil // does NOT match realHostSigner
		})

		before := sshSrv.execCount()
		tmpTarget := filepath.Join(t.TempDir(), "blocked")

		execRes := c.Exec(ctx, "tenant-ssh", "req-lxc-ssh", []string{"/bin/echo", "pwn"}, 5*time.Second)
		if execRes.ExitCode != nil || !strings.Contains(execRes.Output, "host key mismatch") {
			t.Fatalf("Exec mismatch = %+v, want host key mismatch", execRes)
		}
		runRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{Argv: []string{"/bin/echo", "pwn"}, Timeout: 5 * time.Second, MaxBytes: 1024})
		if runRes.Err == nil || !strings.Contains(runRes.Err.Error(), "host key mismatch") {
			t.Fatalf("Run mismatch = %+v, want host key mismatch", runRes)
		}
		if _, _, err := c.ReadFile(ctx, "tenant-ssh", "req-lxc-ssh", tmpTarget, 1024); err == nil || !strings.Contains(err.Error(), "host key mismatch") {
			t.Fatalf("ReadFile mismatch err = %v, want host key mismatch", err)
		}
		if err := c.WriteFile(ctx, "tenant-ssh", "req-lxc-ssh", tmpTarget, []byte("x"), 0o600); err == nil || !strings.Contains(err.Error(), "host key mismatch") {
			t.Fatalf("WriteFile mismatch err = %v, want host key mismatch", err)
		}
		if sshSrv.execCount() != before {
			t.Fatalf("server executed %d commands despite host key mismatch", sshSrv.execCount()-before)
		}
	})

	t.Run("HostKeys lookup error fails closed and never executes command", func(t *testing.T) {
		sshSrv.setHostSigners(realHostSigner)
		lookupErr := errors.New("db host key lookup unavailable")
		c := newSSHClient(t, workerSigner, func(context.Context, string, string) (string, error) {
			return "", lookupErr
		})

		before := sshSrv.execCount()
		execRes := c.Exec(ctx, "tenant-ssh", "req-lxc-ssh", []string{"/bin/echo", "pwn"}, 5*time.Second)
		if execRes.ExitCode != nil || !strings.Contains(execRes.Output, lookupErr.Error()) {
			t.Fatalf("Exec lookup error = %+v, want %q", execRes, lookupErr.Error())
		}
		runRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{Argv: []string{"/bin/echo", "pwn"}, Timeout: 5 * time.Second, MaxBytes: 1024})
		if !errors.Is(runRes.Err, lookupErr) {
			t.Fatalf("Run lookup err = %v, want %v", runRes.Err, lookupErr)
		}
		if sshSrv.execCount() != before {
			t.Fatalf("server executed %d commands despite HostKeys lookup failure", sshSrv.execCount()-before)
		}
	})

	t.Run("missing WorkerSSHKey returns clean error", func(t *testing.T) {
		c := newSSHClient(t, nil, func(context.Context, string, string) (string, error) {
			return realHostPub, nil
		})
		before := sshSrv.execCount()

		execRes := c.Exec(ctx, "tenant-ssh", "req-lxc-ssh", []string{"/bin/id"}, 5*time.Second)
		if execRes.ExitCode != nil || !strings.Contains(execRes.Output, "PROXMOX_WORKER_SSH_KEY_FILE not configured") {
			t.Fatalf("Exec missing key = %+v", execRes)
		}
		runRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{Argv: []string{"/bin/id"}, Timeout: 5 * time.Second, MaxBytes: 1024})
		if runRes.Err == nil || !strings.Contains(runRes.Err.Error(), "PROXMOX_WORKER_SSH_KEY_FILE not configured") {
			t.Fatalf("Run missing key = %+v", runRes)
		}
		if _, _, err := c.ReadFile(ctx, "tenant-ssh", "req-lxc-ssh", "/etc/hostname", 1024); err == nil || !strings.Contains(err.Error(), "PROXMOX_WORKER_SSH_KEY_FILE not configured") {
			t.Fatalf("ReadFile missing key err = %v", err)
		}
		if err := c.WriteFile(ctx, "tenant-ssh", "req-lxc-ssh", "/tmp/x", []byte("x"), 0o600); err == nil || !strings.Contains(err.Error(), "PROXMOX_WORKER_SSH_KEY_FILE not configured") {
			t.Fatalf("WriteFile missing key err = %v", err)
		}
		if sshSrv.execCount() != before {
			t.Fatal("missing WorkerSSHKey should not reach SSH server")
		}
	})

	t.Run("wrong WorkerSSHKey rejected by server auth", func(t *testing.T) {
		sshSrv.setHostSigners(realHostSigner)
		c := newSSHClient(t, wrongWorkerSigner, func(context.Context, string, string) (string, error) {
			return realHostPub, nil
		})
		before := sshSrv.execCount()

		runRes := c.Run(ctx, "tenant-ssh", "req-lxc-ssh", worker.RunSpec{
			Argv:     []string{"/bin/id"},
			Timeout:  5 * time.Second,
			MaxBytes: 1024,
		})
		if runRes.Err == nil || runRes.ExitCode != nil {
			t.Fatalf("expected auth rejection for wrong worker key, got %+v", runRes)
		}
		if sshSrv.execCount() != before {
			t.Fatal("unauthorized worker key should not execute command")
		}
	})
}
