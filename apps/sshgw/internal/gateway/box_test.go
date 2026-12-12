package gateway

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// testBox is an in-process stand-in for a box's sshd: keys only (just the
// gateway's client key), a pinned host key, and the handful of features
// the relay must carry: exec, pty/shell/window-change, stderr, exit
// status, direct-tcpip, tcpip-forward and agent forwarding.
type testBox struct {
	ln       net.Listener
	hostKey  ssh.Signer
	cfg      *ssh.ServerConfig
	wg       sync.WaitGroup
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	closed   bool
	accepted int
	unblock  chan struct{}
}

func newTestBox(t testing.TB, gatewayKey ssh.PublicKey, extraHostKeys ...ssh.Signer) *testBox {
	b := &testBox{hostKey: newSigner(t), conns: map[net.Conn]struct{}{}, unblock: make(chan struct{})}
	want := string(gatewayKey.Marshal())
	b.cfg = &ssh.ServerConfig{
		PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == "root" && string(k.Marshal()) == want {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	b.cfg.AddHostKey(b.hostKey)
	for _, k := range extraHostKeys {
		b.cfg.AddHostKey(k)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b.ln = ln
	b.wg.Go(b.serve)
	t.Cleanup(b.close)
	return b
}

func (b *testBox) addr() string { return b.ln.Addr().String() }

func (b *testBox) track(c io.Closer) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		c.Close()
		return false
	}
	if nc, ok := c.(net.Conn); ok {
		b.conns[nc] = struct{}{}
	}
	return true
}

func (b *testBox) close() {
	b.mu.Lock()
	b.closed = true
	b.ln.Close()
	for c := range b.conns {
		c.Close()
	}
	b.mu.Unlock()
	b.wg.Wait()
}

func (b *testBox) logins() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.accepted
}

func (b *testBox) serve() {
	for {
		c, err := b.ln.Accept()
		if err != nil {
			return
		}
		if !b.track(c) {
			return
		}
		b.wg.Go(func() { b.handle(c) })
	}
}

func (b *testBox) handle(c net.Conn) {
	defer c.Close()
	conn, chans, reqs, err := ssh.NewServerConn(c, b.cfg)
	if err != nil {
		return
	}
	b.mu.Lock()
	b.accepted++
	b.mu.Unlock()
	defer conn.Close()
	// Like OpenSSH's sshd: announce host keys (UpdateHostKeys), then a
	// marker the tests can see arrive.
	conn.SendRequest("hostkeys-00@openssh.com", false, ssh.Marshal(struct{ Key string }{string(b.hostKey.PublicKey().Marshal())}))
	conn.SendRequest("box-hello@test", false, nil)
	var wg sync.WaitGroup
	defer wg.Wait()
	fwd := &boxForwards{conn: conn, listeners: map[string]net.Listener{}}
	defer fwd.closeAll()
	wg.Go(func() {
		for r := range reqs {
			fwd.handle(r, &wg)
		}
	})
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			wg.Go(func() { (&boxSession{conn: conn, ch: ch, unblock: b.unblock}).serve(creqs) })
		case "direct-tcpip":
			var p struct {
				Host     string
				Port     uint32
				OrigHost string
				OrigPort uint32
			}
			if err := ssh.Unmarshal(nc.ExtraData(), &p); err != nil {
				nc.Reject(ssh.ConnectionFailed, "bad payload")
				continue
			}
			tc, err := net.Dial("tcp", net.JoinHostPort(p.Host, strconv.Itoa(int(p.Port))))
			if err != nil {
				nc.Reject(ssh.ConnectionFailed, err.Error())
				continue
			}
			ch, creqs, err := nc.Accept()
			if err != nil {
				tc.Close()
				continue
			}
			wg.Go(func() { ssh.DiscardRequests(creqs) })
			wg.Go(func() { splice(ch, tc) })
		default:
			nc.Reject(ssh.UnknownChannelType, "no "+nc.ChannelType())
		}
	}
}

// splice copies both ways and closes both ends when either is done.
func splice(ch ssh.Channel, c net.Conn) {
	var wg sync.WaitGroup
	wg.Go(func() {
		io.Copy(c, ch)
		if tc, ok := c.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
	})
	wg.Go(func() {
		io.Copy(ch, c)
		ch.CloseWrite()
	})
	wg.Wait()
	ch.Close()
	c.Close()
}

type boxForwards struct {
	conn      ssh.Conn
	mu        sync.Mutex
	listeners map[string]net.Listener
}

func (f *boxForwards) handle(r *ssh.Request, wg *sync.WaitGroup) {
	switch r.Type {
	case "tcpip-forward":
		var p struct {
			Addr string
			Port uint32
		}
		if err := ssh.Unmarshal(r.Payload, &p); err != nil {
			r.Reply(false, nil)
			return
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(p.Addr, strconv.Itoa(int(p.Port))))
		if err != nil {
			r.Reply(false, nil)
			return
		}
		port := uint32(ln.Addr().(*net.TCPAddr).Port)
		f.mu.Lock()
		f.listeners[net.JoinHostPort(p.Addr, strconv.Itoa(int(port)))] = ln
		f.mu.Unlock()
		r.Reply(true, ssh.Marshal(struct{ Port uint32 }{port}))
		wg.Go(func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				origin := c.RemoteAddr().(*net.TCPAddr)
				ch, reqs, err := f.conn.OpenChannel("forwarded-tcpip", ssh.Marshal(struct {
					Addr       string
					Port       uint32
					OriginAddr string
					OriginPort uint32
				}{p.Addr, port, origin.IP.String(), uint32(origin.Port)}))
				if err != nil {
					c.Close()
					continue
				}
				wg.Go(func() { ssh.DiscardRequests(reqs) })
				wg.Go(func() { splice(ch, c) })
			}
		})
	case "cancel-tcpip-forward":
		var p struct {
			Addr string
			Port uint32
		}
		ssh.Unmarshal(r.Payload, &p)
		key := net.JoinHostPort(p.Addr, strconv.Itoa(int(p.Port)))
		f.mu.Lock()
		ln, ok := f.listeners[key]
		delete(f.listeners, key)
		f.mu.Unlock()
		if ok {
			ln.Close()
		}
		r.Reply(ok, nil)
	default:
		if r.WantReply {
			r.Reply(false, nil)
		}
	}
}

func (f *boxForwards) closeAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ln := range f.listeners {
		ln.Close()
	}
}

// boxSession serves one session channel. Output writes are serialised:
// the shell and window-change replies write from different goroutines.
type boxSession struct {
	conn       ssh.Conn
	ch         ssh.Channel
	unblock    <-chan struct{}
	mu         sync.Mutex
	term       string
	cols, rows uint32
	env        []string
	agent      bool
}

func (s *boxSession) write(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ch.Write(p)
}

func (s *boxSession) serve(reqs <-chan *ssh.Request) {
	var run sync.WaitGroup
	defer run.Wait()
	for r := range reqs {
		ok := true
		// Like sshd, a command starts only after its request was answered,
		// so its exit and close never overtake the reply.
		var start func()
		switch r.Type {
		case "pty-req":
			var p struct {
				Term       string
				Cols, Rows uint32
				W, H       uint32
				Modes      string
			}
			if ssh.Unmarshal(r.Payload, &p) == nil {
				s.term, s.cols, s.rows = p.Term, p.Cols, p.Rows
			}
		case "window-change":
			var p struct{ Cols, Rows, W, H uint32 }
			if ssh.Unmarshal(r.Payload, &p) == nil {
				s.write(fmt.Appendf(nil, "win %dx%d\n", p.Cols, p.Rows))
			}
		case "env":
			var p struct{ Name, Value string }
			if ssh.Unmarshal(r.Payload, &p) == nil {
				s.env = append(s.env, p.Name+"="+p.Value)
			}
		case "auth-agent-req@openssh.com":
			s.agent = true
		case "shell":
			start = func() {
				s.write(fmt.Appendf(nil, "pty %s %dx%d\n", s.term, s.cols, s.rows))
				s.finish(s.copyStdin())
			}
		case "exec":
			var p struct{ Command string }
			if ssh.Unmarshal(r.Payload, &p) != nil {
				ok = false
				break
			}
			start = func() { s.finish(s.exec(p.Command)) }
		default:
			ok = false
		}
		if r.WantReply {
			r.Reply(ok, nil)
		}
		if start != nil {
			run.Go(start)
		}
	}
}

func (s *boxSession) copyStdin() uint32 {
	buf := make([]byte, 32<<10)
	for {
		n, err := s.ch.Read(buf)
		if n > 0 {
			s.write(buf[:n])
		}
		if err != nil {
			return 0
		}
	}
}

func (s *boxSession) exec(cmd string) uint32 {
	switch cmd {
	case "cat":
		return s.copyStdin()
	case "stderr":
		s.write([]byte("out\n"))
		s.ch.Stderr().Write([]byte("err\n"))
		return 3
	case "env":
		s.write([]byte(fmt.Sprint(s.env)))
		return 0
	case "agent":
		if !s.agent {
			return 2
		}
		ch, reqs, err := s.conn.OpenChannel("auth-agent@openssh.com", nil)
		if err != nil {
			return 4
		}
		go ssh.DiscardRequests(reqs)
		defer ch.Close()
		keys, err := agent.NewClient(ch).List()
		if err != nil {
			return 5
		}
		var out bytes.Buffer
		for _, k := range keys {
			fmt.Fprintln(&out, ssh.FingerprintSHA256(k))
		}
		s.write(out.Bytes())
		return 0
	case "wait":
		io.Copy(io.Discard, s.ch)
		return 0
	case "wait-signal":
		s.write([]byte("ready\n"))
		<-s.unblock
		return 0
	}
	return 127
}

func (s *boxSession) finish(status uint32) {
	s.ch.CloseWrite()
	s.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
	s.ch.Close()
}
