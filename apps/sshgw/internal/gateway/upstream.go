package gateway

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/sshgw/internal/routes"
)

var errHostKeyMismatch = errors.New("host key does not match the pinned keys")

// dial connects and logs in to the route's box with the gateway key,
// accepting only the box's pinned host keys.
func (g *Gateway) dial(r *routes.Route) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
	d := net.Dialer{Timeout: g.cfg.DialTimeout, KeepAlive: g.cfg.KeepaliveInterval}
	if g.cfg.SourceIP.IsValid() {
		d.LocalAddr = net.TCPAddrFromAddrPort(netip.AddrPortFrom(g.cfg.SourceIP, 0))
	}
	nc, err := d.DialContext(g.ctx, "tcp", r.Addr)
	if err != nil {
		return nil, nil, nil, err
	}
	// Shutdown must not wait out a stalled upstream handshake.
	stop := context.AfterFunc(g.ctx, func() { nc.Close() })
	defer stop()
	if err := nc.SetDeadline(time.Now().Add(g.cfg.HandshakeTimeout)); err != nil {
		nc.Close()
		return nil, nil, nil, err
	}
	conn, chans, reqs, err := ssh.NewClientConn(nc, r.Addr, &ssh.ClientConfig{
		User:              r.UpstreamUser,
		Auth:              g.clientAuth,
		HostKeyCallback:   pinnedHostKeys(r.HostKeys),
		HostKeyAlgorithms: hostKeyAlgorithms(r.HostKeys),
		ClientVersion:     Version,
	})
	if err != nil {
		nc.Close()
		return nil, nil, nil, err
	}
	if err := nc.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		drain(chans, reqs)
		return nil, nil, nil, err
	}
	return conn, chans, reqs, nil
}

func pinnedHostKeys(keys []ssh.PublicKey) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		got := key.Marshal()
		for _, k := range keys {
			if bytes.Equal(k.Marshal(), got) {
				return nil
			}
		}
		return errHostKeyMismatch
	}
}

// hostKeyAlgorithms offers only algorithms the pinned keys can satisfy, so
// the box presents a pinned key instead of one we would reject.
func hostKeyAlgorithms(keys []ssh.PublicKey) []string {
	algos := make([]string, 0, len(keys)+1)
	add := func(a ...string) {
		for _, x := range a {
			if !slices.Contains(algos, x) {
				algos = append(algos, x)
			}
		}
	}
	for _, k := range keys {
		if k.Type() == ssh.KeyAlgoRSA {
			add(ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		} else {
			add(k.Type())
		}
	}
	return algos
}

var exitStatusFailure = ssh.Marshal(struct{ Status uint32 }{1})

// refuse answers an authenticated client the gateway will not relay: the
// first session channel gets one stderr line and exit status 1, everything
// else is rejected, and the connection ends when the client leaves or after
// RefusalTimeout.
func (g *Gateway) refuse(sconn *ssh.ServerConn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request, reason string) {
	msg := "homehost: " + reason
	timer := time.AfterFunc(g.cfg.RefusalTimeout, func() { sconn.Close() })
	defer timer.Stop()
	var wg sync.WaitGroup
	wg.Go(func() { ssh.DiscardRequests(reqs) })
	served := false
	for nc := range chans {
		if served || nc.ChannelType() != "session" {
			// A failed reject means the client is gone; chans closes next.
			_ = nc.Reject(ssh.Prohibited, msg)
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		served = true
		wg.Go(func() { refuseSession(ch, creqs, msg) })
	}
	wg.Wait()
}

// refuseSession accepts the client's session setup, then answers its
// shell/exec/subsystem with the refusal so the client prints it and exits 1.
func refuseSession(ch ssh.Channel, reqs <-chan *ssh.Request, msg string) {
	done := false
	for r := range reqs {
		if r.WantReply {
			// Fails only once the client is gone; reqs closes next.
			_ = r.Reply(!done, nil)
		}
		if done {
			continue
		}
		switch r.Type {
		case "shell", "exec", "subsystem":
			done = true
			// Write errors mean the client left; the close below still runs.
			_, _ = ch.Stderr().Write([]byte(msg + "\r\n"))
			_, _ = ch.SendRequest("exit-status", false, exitStatusFailure)
			_ = ch.Close()
		}
	}
}
