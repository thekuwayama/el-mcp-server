package echonet

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

const (
	testEOJ  = uint32(0x027D01)
	testWait = 5 * time.Second // for things that must happen
)

var (
	deviceA = net.IPv4(192, 0, 2, 1)
	deviceB = net.IPv4(192, 0, 2, 2)
)

type packet struct {
	src  net.IP
	data []byte
}

type sentFrame struct {
	dst   net.IP
	frame *Frame
}

// fakeSocket is an in-memory socket, so that tests can play devices with
// different IP addresses.
type fakeSocket struct {
	in     chan packet
	sent   chan sentFrame
	closed chan struct{}
}

func (s *fakeSocket) ReadFromUDP(b []byte) (int, *net.UDPAddr, error) {
	select {
	case p := <-s.in:
		return copy(b, p.data), &net.UDPAddr{IP: p.src, Port: UDPPort}, nil
	case <-s.closed:
		return 0, nil, net.ErrClosed
	}
}

func (s *fakeSocket) WriteToUDP(b []byte, dst *net.UDPAddr) (int, error) {
	f, err := Decode(b)
	if err != nil {
		return 0, err
	}
	s.sent <- sentFrame{dst.IP, f}
	return len(b), nil
}

func (s *fakeSocket) Close() error            { close(s.closed); return nil }
func (s *fakeSocket) prepareMulticast() error { return nil }
func (s *fakeSocket) joinMulticast() error    { return nil }

// deliver makes f arrive from src.
func (s *fakeSocket) deliver(t *testing.T, src net.IP, f *Frame) {
	t.Helper()
	data, err := f.Encode()
	if err != nil {
		t.Fatal(err)
	}
	receive(t, "the receive loop", func() <-chan struct{} {
		done := make(chan struct{})
		go func() { s.in <- packet{src, data}; close(done) }()
		return done
	}())
}

func (s *fakeSocket) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

// newTestHub returns a hub whose sockets are fake, and the sockets it opens.
func newTestHub() (*hub, chan *fakeSocket) {
	opened := make(chan *fakeSocket, 8)
	return newHub(func() (socket, error) {
		s := &fakeSocket{in: make(chan packet), sent: make(chan sentFrame, 8), closed: make(chan struct{})}
		opened <- s
		return s, nil
	}), opened
}

func receive[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testWait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

type sendResult struct {
	resp *Frame
	err  error
}

func goSend(ctx context.Context, h *hub, ip net.IP, req *Frame) <-chan sendResult {
	ch := make(chan sendResult, 1)
	go func() {
		resp, err := h.send(ctx, req, &net.UDPAddr{IP: ip, Port: UDPPort}, time.Minute)
		ch <- sendResult{resp, err}
	}()
	return ch
}

func reply(req *Frame, esv, value byte) *Frame {
	return &Frame{TID: req.TID, SEOJ: req.DEOJ, DEOJ: req.SEOJ, ESV: esv, Props: []Property{{EPC: 0xDA, EDT: []byte{value}}}}
}

func wantValue(t *testing.T, res sendResult, value byte) {
	t.Helper()
	if res.err != nil {
		t.Fatalf("send() error = %v", res.err)
	}
	if got := res.resp.Props[0].EDT[0]; got != value {
		t.Errorf("response EDT = %02X, want %02X", got, value)
	}
}

func getRequest() *Frame { return NewGetRequest(nextTID(), testEOJ, 0xDA) }

// TestHubRequestsDuringSubscription checks that a Get and a SetC work while
// subscribed, and that an INF and a response with the same TID do not mix.
func TestHubRequestsDuringSubscription(t *testing.T) {
	h, opened := newTestHub()
	infs := make(chan *Frame, 8)
	l, err := h.listen(func(_ string, f *Frame) { infs <- f })
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s := receive(t, "socket", opened)

	for _, tt := range []struct {
		req *Frame
		esv byte
	}{
		{getRequest(), ESVGetRes},
		{NewSetCRequest(nextTID(), testEOJ, 0xDA, []byte{0x46}), ESVSetRes},
	} {
		res := goSend(context.Background(), h, deviceA, tt.req)
		req := receive(t, "request", s.sent).frame
		s.deliver(t, deviceA, reply(req, ESVInf, 0x44))
		s.deliver(t, deviceA, reply(req, ESVGet, 0x01)) // a request, not a response
		s.deliver(t, deviceB, reply(req, tt.esv, 0x02)) // another device
		s.deliver(t, deviceA, reply(&Frame{TID: req.TID + 1}, tt.esv, 0x03))
		s.deliver(t, deviceA, reply(req, tt.esv, 0x46))
		wantValue(t, receive(t, "response", res), 0x46)
		if got := receive(t, "INF", infs).Props[0].EDT[0]; got != 0x44 {
			t.Errorf("INF EDT = %02X, want 44", got)
		}
	}
	if len(infs) != 0 || len(opened) != 0 {
		t.Errorf("%d unexpected INFs, %d extra sockets", len(infs), len(opened))
	}
}

// TestHubSubscriptionDuringRequest starts and ends a subscription while a
// request is in progress: neither waits for it, and it still completes.
func TestHubSubscriptionDuringRequest(t *testing.T) {
	h, opened := newTestHub()
	res := goSend(context.Background(), h, deviceA, getRequest())
	s := receive(t, "socket", opened)
	req := receive(t, "request", s.sent).frame

	infs := make(chan *Frame, 1)
	l, err := h.listen(func(_ string, f *Frame) { infs <- f })
	if err != nil {
		t.Fatal(err)
	}
	s.deliver(t, deviceB, reply(req, ESVInf, 0x44))
	receive(t, "INF", infs)
	if err := l.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	if s.isClosed() {
		t.Fatal("the socket was closed under the request")
	}

	s.deliver(t, deviceA, reply(req, ESVGetRes, 0x46))
	wantValue(t, receive(t, "response", res), 0x46)
	if !s.isClosed() {
		t.Error("the socket is still open without a listener")
	}
}

func TestHubConcurrentDevices(t *testing.T) {
	h, opened := newTestHub()
	resA := goSend(context.Background(), h, deviceA, getRequest())
	s := receive(t, "socket", opened)
	reqA := receive(t, "request A", s.sent)
	resB := goSend(context.Background(), h, deviceB, getRequest())
	reqB := receive(t, "request B", s.sent)

	// The responses arrive in reverse order.
	s.deliver(t, deviceB, reply(reqB.frame, ESVGetRes, 0x0B))
	wantValue(t, receive(t, "response B", resB), 0x0B)
	s.deliver(t, deviceA, reply(reqA.frame, ESVGetRes, 0x0A))
	wantValue(t, receive(t, "response A", resA), 0x0A)
}

func TestHubSerializesRequestsToOneDevice(t *testing.T) {
	h, opened := newTestHub()
	first := goSend(context.Background(), h, deviceA, getRequest())
	s := receive(t, "socket", opened)
	req := receive(t, "first request", s.sent).frame

	// A canceled request leaves the queue without being sent.
	ctx, cancel := context.WithCancel(context.Background())
	canceled := goSend(ctx, h, deviceA, getRequest())
	second := goSend(context.Background(), h, deviceA, getRequest())
	time.Sleep(50 * time.Millisecond)
	cancel()
	if res := receive(t, "canceled request", canceled); !errors.Is(res.err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", res.err)
	}
	if len(s.sent) != 0 {
		t.Fatal("a request was sent while another one was in progress")
	}

	s.deliver(t, deviceA, reply(req, ESVGetRes, 0x01))
	wantValue(t, receive(t, "first response", first), 0x01)
	// The socket may have been reopened in between.
	select {
	case s = <-opened:
	case <-time.After(100 * time.Millisecond):
	}
	req = receive(t, "second request", s.sent).frame
	s.deliver(t, deviceA, reply(req, ESVGetRes, 0x02))
	wantValue(t, receive(t, "second response", second), 0x02)
}

func TestHubDiscoverDuringRequest(t *testing.T) {
	h, opened := newTestHub()
	res := goSend(context.Background(), h, deviceA, getRequest())
	s := receive(t, "socket", opened)
	req := receive(t, "request", s.sent).frame

	type result struct {
		devices []DiscoverResult
		err     error
	}
	found := make(chan result, 1)
	go func() {
		devices, err := h.discover(context.Background(), 500*time.Millisecond)
		found <- result{devices, err}
	}()
	disc := receive(t, "discovery", s.sent)
	if !disc.dst.IsMulticast() {
		t.Errorf("discovery was sent to %s", disc.dst)
	}
	for _, ip := range []net.IP{deviceA, deviceB} {
		s.deliver(t, ip, &Frame{TID: disc.frame.TID, ESV: ESVGetRes, Props: []Property{{EPC: 0xD6, EDT: []byte{1, 0x02, 0x7D, 0x01}}}})
	}
	if r := receive(t, "discovery result", found); r.err != nil || len(r.devices) != 2 {
		t.Errorf("discover() = %+v, %v, want 2 devices", r.devices, r.err)
	}
	s.deliver(t, deviceA, reply(req, ESVGetRes, 0x46))
	wantValue(t, receive(t, "response", res), 0x46)
}

func TestHubRequestEnds(t *testing.T) {
	h, _ := newTestHub()
	dst := &net.UDPAddr{IP: deviceA, Port: UDPPort}
	if _, err := h.send(context.Background(), getRequest(), dst, 20*time.Millisecond); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("timeout: error = %v, want os.ErrDeadlineExceeded", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := h.send(ctx, getRequest(), dst, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: error = %v, want context.Canceled", err)
	}
}

func TestHubBindError(t *testing.T) {
	errInUse := errors.New("in use")
	h := newHub(func() (socket, error) { return nil, errInUse })
	if _, err := h.listen(func(string, *Frame) {}); !errors.Is(err, errInUse) {
		t.Errorf("listen() error = %v, want %v", err, errInUse)
	}
	if _, err := h.send(context.Background(), getRequest(), &net.UDPAddr{IP: deviceA}, time.Second); !errors.Is(err, errInUse) {
		t.Errorf("send() error = %v, want %v", err, errInUse)
	}
}

// TestHubReleasesPort uses real loopback sockets: after the last listener is
// closed, the same port can be bound again.
func TestHubReleasesPort(t *testing.T) {
	var mu sync.Mutex
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	h := newHub(func() (socket, error) {
		mu.Lock()
		defer mu.Unlock()
		conn, err := net.ListenUDP("udp4", addr)
		if err != nil {
			return nil, err
		}
		addr = conn.LocalAddr().(*net.UDPAddr) // the same port from now on
		return &udpSocket{UDPConn: conn}, nil
	})
	device, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, src, err := device.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if req, err := Decode(buf[:n]); err == nil {
				if data, err := reply(req, ESVGetRes, 0x46).Encode(); err == nil {
					_, _ = device.WriteToUDP(data, src)
				}
			}
		}
	}()
	for range 20 {
		resp, err := h.send(context.Background(), getRequest(), device.LocalAddr().(*net.UDPAddr), testWait)
		wantValue(t, sendResult{resp, err}, 0x46)
	}
}
