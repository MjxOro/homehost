package gateway

import (
	"errors"
	"io"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/MjxOro/homehost/apps/sshgw/internal/routes"
)

// session relays one authenticated client connection to its box.
type session struct {
	g     *Gateway
	route *routes.Route
	ip    netip.Addr

	client      *ssh.ServerConn
	clientChans <-chan ssh.NewChannel
	clientReqs  <-chan *ssh.Request
	box         ssh.Conn
	boxChans    <-chan ssh.NewChannel
	boxReqs     <-chan *ssh.Request

	// bytesIn is client->box, bytesOut box->client, over all channels.
	bytesIn  atomic.Int64
	bytesOut atomic.Int64
	// activeChans bounds concurrent open channels per session across both sides.
	activeChans atomic.Int32

	done chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

func newSession(g *Gateway, r *routes.Route, ip netip.Addr,
	client *ssh.ServerConn, clientChans <-chan ssh.NewChannel, clientReqs <-chan *ssh.Request,
	box ssh.Conn, boxChans <-chan ssh.NewChannel, boxReqs <-chan *ssh.Request,
) *session {
	return &session{
		g: g, route: r, ip: ip,
		client: client, clientChans: clientChans, clientReqs: clientReqs,
		box: box, boxChans: boxChans, boxReqs: boxReqs,
		done: make(chan struct{}),
	}
}

// close tears down both connections; every relay goroutine then unblocks
// (the ssh package closes all channels and queues of a closed connection).
func (s *session) close() {
	s.once.Do(func() {
		close(s.done)
		s.client.Close()
		s.box.Close()
	})
}

// run relays until either side goes away and returns once every goroutine
// of the session has exited, so the byte counters are final.
func (s *session) run() {
	s.wg.Go(func() { s.client.Wait(); s.close() })
	s.wg.Go(func() { s.box.Wait(); s.close() })
	s.wg.Go(func() { s.channels(s.clientChans, s.box, true) })
	s.wg.Go(func() { s.channels(s.boxChans, s.client, false) })
	s.wg.Go(func() { globalRequests(s.clientReqs, s.box, hostKeysProve) })
	s.wg.Go(func() { globalRequests(s.boxReqs, s.client, hostKeysAnnounce) })
	s.wg.Go(func() { s.keepalive(s.client) })
	s.wg.Go(func() { s.keepalive(s.box) })
	s.wg.Wait()
}

// OpenSSH host key rotation (UpdateHostKeys) is about the transport the
// requests arrive on: the box's keys are not the gateway's, and a proof
// signed over the box connection cannot verify on the client's. Relaying
// them would make clients print bad-signature warnings on every login.
const (
	hostKeysAnnounce = "hostkeys-00@openssh.com"
	hostKeysProve    = "hostkeys-prove-00@openssh.com"
)

// globalRequests mirrors connection-level requests (tcpip-forward,
// cancel-tcpip-forward, keepalives, ...) in order, reply payload included.
// Requests of type local are answered "no" instead.
func globalRequests(in <-chan *ssh.Request, dst ssh.Conn, local string) {
	for r := range in {
		if r.Type == local {
			if r.WantReply {
				_ = r.Reply(false, nil)
			}
			continue
		}
		ok, payload, err := dst.SendRequest(r.Type, r.WantReply, r.Payload)
		if r.WantReply {
			if err != nil {
				ok, payload = false, nil
			}
			// A failed reply means the requester is gone; its queue closes next.
			_ = r.Reply(ok, payload)
		}
	}
}

func (s *session) channels(in <-chan ssh.NewChannel, dst ssh.Conn, fromClient bool) {
	limit := int32(s.g.cfg.MaxChannelsPerSession)
	for nc := range in {
		if s.activeChans.Add(1) > limit {
			s.activeChans.Add(-1)
			_ = nc.Reject(ssh.ResourceShortage, "homehost: too many open channels")
			continue
		}
		s.wg.Go(func() {
			defer s.activeChans.Add(-1)
			s.relay(nc, dst, fromClient)
		})
	}
}

// relay opens the same channel on the other connection, mirrors the open
// result and then pumps both directions until both sides closed.
func (s *session) relay(nc ssh.NewChannel, dst ssh.Conn, fromClient bool) {
	far, farReqs, err := dst.OpenChannel(nc.ChannelType(), nc.ExtraData())
	if err != nil {
		reason, msg := ssh.ConnectionFailed, "homehost: connection closed"
		var oe *ssh.OpenChannelError
		if errors.As(err, &oe) {
			reason, msg = oe.Reason, oe.Message
		}
		// A failed reject means the opener is gone; nothing is left to tell.
		_ = nc.Reject(reason, msg)
		return
	}
	near, nearReqs, err := nc.Accept()
	if err != nil {
		far.Close()
		ssh.DiscardRequests(farReqs)
		return
	}
	in, out := &s.bytesIn, &s.bytesOut
	if !fromClient {
		in, out = out, in
	}
	var started chan struct{}
	if nc.ChannelType() == "session" {
		started = make(chan struct{})
	}
	var nearBusy, farBusy sync.Mutex
	done := make(chan struct{}, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		pump(near, nearReqs, far, in, started, &nearBusy, &farBusy)
		done <- struct{}{}
	})
	wg.Go(func() {
		pump(far, farReqs, near, out, nil, &farBusy, &nearBusy)
		done <- struct{}{}
	})
	// Once one side closes the channel, RFC 4254 §5.3 requires the peer to
	// reply with SSH_MSG_CHANNEL_CLOSE; tear down the session if it stalls.
	<-done
	select {
	case <-done:
	default:
		grace := time.AfterFunc(s.g.cfg.ChannelCloseTimeout, s.close)
		<-done
		grace.Stop()
	}
	wg.Wait()
}

// pump carries one direction of a channel: data and stderr from src to dst
// (EOF forwarded once both drained), src's requests to dst with mirrored
// replies, and dst's close once src's peer closed and everything it sent
// before that has been delivered.
//
// busy is held while one of src's requests is being forwarded and answered;
// before closing dst, pump waits for dstBusy so a reply the box sent just
// before closing (`ssh box true`) reaches the client ahead of the close.
//
// started, if non-nil, holds back src's data until the session's shell,
// exec or subsystem request reached the box: the ssh package hands data and
// requests over on separate queues, and stdin (or its EOF) overtaking the
// command would be lost by sshd.
func pump(src ssh.Channel, srcReqs <-chan *ssh.Request, dst ssh.Channel, n *atomic.Int64, started chan struct{}, busy, dstBusy *sync.Mutex) {
	var gate sync.Once
	open := func() {
		if started != nil {
			gate.Do(func() { close(started) })
		}
	}
	var copies sync.WaitGroup
	copies.Go(func() {
		var streams sync.WaitGroup
		streams.Go(func() { copyCounted(dst, src, n, started) })
		streams.Go(func() { copyCounted(dst.Stderr(), src.Stderr(), n, started) })
		streams.Wait()
		// Fails only when dst is already closed, which ends the channel anyway.
		_ = dst.CloseWrite()
	})
	for r := range srcReqs {
		busy.Lock()
		ok, err := dst.SendRequest(r.Type, r.WantReply, r.Payload)
		if r.WantReply {
			// Replying fails only when src is gone; srcReqs closes next.
			_ = r.Reply(ok && err == nil, nil)
		}
		busy.Unlock()
		switch r.Type {
		case "shell", "exec", "subsystem":
			open()
		}
	}
	// srcReqs closes when src's peer closed the channel (or the connection
	// died): no more data can arrive, so let the copies drain and finish.
	open()
	copies.Wait()
	// Barrier, not a critical section: src is closed, so a request of
	// dst's still waiting on src for its answer gets io.EOF at once.
	dstBusy.Lock()
	dstBusy.Unlock()
	// io.EOF here only means dst was closed first.
	_ = dst.Close()
}

var bufPool = sync.Pool{New: func() any {
	b := make([]byte, 32<<10)
	return &b
}}

// copyCounted copies src to dst with a pooled buffer, adding every byte
// written to n. It stops at src EOF or the first error on either side.
func copyCounted(dst io.Writer, src io.Reader, n *atomic.Int64, started <-chan struct{}) {
	if started != nil {
		<-started
	}
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp
	for {
		nr, rerr := src.Read(buf)
		if nr > 0 {
			nw, werr := dst.Write(buf[:nr])
			n.Add(int64(nw))
			if werr != nil {
				return
			}
		}
		if rerr != nil {
			return
		}
	}
}

// keepalive probes c every interval; KeepaliveMax ticks in a row without an
// answer, or a failed probe, close the whole session.
func (s *session) keepalive(c ssh.Conn) {
	t := time.NewTicker(s.g.cfg.KeepaliveInterval)
	defer t.Stop()
	var pending chan error
	missed := 0
	for {
		select {
		case <-s.done:
			return
		case err := <-pending:
			pending = nil
			if err != nil {
				s.close()
				return
			}
			missed = 0
		case <-t.C:
			if pending != nil {
				missed++
				if missed >= s.g.cfg.KeepaliveMax {
					s.close()
					return
				}
				continue
			}
			p := make(chan error, 1)
			pending = p
			// Returns at the latest when the connection closes.
			s.wg.Go(func() {
				_, _, err := c.SendRequest(keepaliveRequest, true, nil)
				p <- err
			})
		}
	}
}
