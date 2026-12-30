package echonet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/net/ipv4"
)

// defaultHub is the hub every function of this package communicates through.
var defaultHub = newHub(bindUDPPort)

// hub shares one UDP socket among everything that waits for frames: requests
// waiting for their response, discoveries and INF subscriptions. Each of them
// registers a listener and picks the frames meant for it, so they can all run
// at the same time.
//
// ECHONET Lite peers conventionally send responses back to the fixed port
// UDPPort regardless of the request's source port, and only one process on the
// host can bind it. The socket is therefore open only while a listener is
// registered.
type hub struct {
	bind func() (socket, error) // replaced in tests

	// socketMu guards the socket's lifecycle. It is separate from listenersMu
	// because closing the socket waits for the receive loop, which takes
	// listenersMu.
	socketMu sync.Mutex
	sock     socket
	done     chan struct{} // closed when sock's receive loop has ended
	users    int           // number of registered listeners

	listenersMu sync.Mutex
	listeners   map[*listener]struct{}

	devicesMu sync.Mutex
	devices   map[string]chan struct{} // by IP; see lockDevice
}

// socket is the part of a UDP socket the hub uses.
type socket interface {
	ReadFromUDP(b []byte) (int, *net.UDPAddr, error)
	WriteToUDP(b []byte, addr *net.UDPAddr) (int, error)
	Close() error
	// prepareMulticast sets the socket up to send to the multicast group.
	prepareMulticast() error
	// joinMulticast sets the socket up to receive from the multicast group.
	joinMulticast() error
}

// listener is one registered receiver of frames.
type listener struct {
	hub  *hub
	sock socket
	// receive runs on the receive loop, so it must return quickly and must
	// not use the hub.
	receive func(src net.IP, f *Frame)
	once    sync.Once
}

func newHub(bind func() (socket, error)) *hub {
	return &hub{bind: bind, listeners: map[*listener]struct{}{}, devices: map[string]chan struct{}{}}
}

// register passes every frame that arrives to receive until the listener is
// closed. The first listener opens the socket.
func (h *hub) register(receive func(src net.IP, f *Frame)) (*listener, error) {
	h.socketMu.Lock()
	defer h.socketMu.Unlock()

	if h.sock == nil {
		sock, err := h.bind()
		if err != nil {
			return nil, err
		}
		h.sock, h.done = sock, make(chan struct{})
		go h.loop(sock, h.done)
	}
	h.users++
	l := &listener{hub: h, sock: h.sock, receive: receive}
	h.listenersMu.Lock()
	h.listeners[l] = struct{}{}
	h.listenersMu.Unlock()
	return l, nil
}

// close unregisters l; receive is never called after it returns. The last
// listener closes the socket.
func (l *listener) close() (err error) {
	l.once.Do(func() {
		h := l.hub
		h.listenersMu.Lock()
		delete(h.listeners, l)
		h.listenersMu.Unlock()

		h.socketMu.Lock()
		defer h.socketMu.Unlock()
		h.users--
		if h.users > 0 {
			return
		}
		err = h.sock.Close()
		// The port is not released until the pending read has returned.
		<-h.done
		h.sock = nil
	})
	return err
}

func (h *hub) loop(sock socket, done chan struct{}) {
	defer close(done)
	buf := make([]byte, 1500)
	for {
		n, src, err := sock.ReadFromUDP(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Transient, e.g. the network went away; avoid a busy loop.
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if f, err := Decode(buf[:n]); err == nil {
			h.dispatch(src.IP, f)
		}
	}
}

// dispatch passes f to every listener. Frames nobody wants are dropped.
func (h *hub) dispatch(src net.IP, f *Frame) {
	h.listenersMu.Lock()
	defer h.listenersMu.Unlock()
	for l := range h.listeners {
		l.receive(src, f)
	}
}

// exchange sends frame to dst and passes the frames that arrive to receive
// until it returns true, timeout elapses or ctx is done. receive is never
// called after exchange returns.
func (h *hub) exchange(ctx context.Context, frame *Frame, dst *net.UDPAddr, timeout time.Duration, receive func(src net.IP, f *Frame) bool) error {
	data, err := frame.Encode()
	if err != nil {
		return fmt.Errorf("encode frame: %w", err)
	}

	// Register before sending, so that a quick response is not missed.
	finished := make(chan struct{})
	var once sync.Once
	l, err := h.register(func(src net.IP, f *Frame) {
		if receive(src, f) {
			once.Do(func() { close(finished) })
		}
	})
	if err != nil {
		return err
	}
	defer l.close()

	if dst.IP.IsMulticast() {
		if err := l.sock.prepareMulticast(); err != nil {
			return err
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	if _, err := l.sock.WriteToUDP(data, dst); err != nil {
		return fmt.Errorf("write udp: %w", err)
	}
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("read udp: %w", os.ErrDeadlineExceeded)
	}
}

// send sends frame to dst and waits for its response.
func (h *hub) send(ctx context.Context, frame *Frame, dst *net.UDPAddr, timeout time.Duration) (*Frame, error) {
	unlock, err := h.lockDevice(ctx, dst.IP)
	if err != nil {
		return nil, err
	}
	defer unlock()

	var resp *Frame
	err = h.exchange(ctx, frame, dst, timeout, func(src net.IP, f *Frame) bool {
		if resp == nil && src.Equal(dst.IP) && isResponse(f, frame.TID) {
			resp = f
		}
		return resp != nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// lockDevice waits until no other request to the device at ip is in progress,
// or ctx is done. Devices may not handle several requests at once, so each one
// gets them one at a time.
func (h *hub) lockDevice(ctx context.Context, ip net.IP) (unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.devicesMu.Lock()
	lock, ok := h.devices[ip.String()]
	if !ok {
		lock = make(chan struct{}, 1)
		h.devices[ip.String()] = lock
	}
	h.devicesMu.Unlock()

	select {
	case lock <- struct{}{}:
		// Both cases may have been ready; a canceled request must not be sent.
		if err := ctx.Err(); err != nil {
			<-lock
			return nil, err
		}
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// udpSocket is the real socket.
type udpSocket struct {
	*net.UDPConn
	mu     sync.Mutex
	joined bool
}

func bindUDPPort() (socket, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: UDPPort})
	if err != nil {
		return nil, fmt.Errorf("listen udp :%d: %w", UDPPort, err)
	}
	return &udpSocket{UDPConn: conn}, nil
}

func (s *udpSocket) prepareMulticast() error {
	// Explicitly select the outgoing interface for the multicast send. Without
	// this, the socket (bound to 0.0.0.0) relies on the OS's default route to
	// pick an interface, which can point at a non-multicast-capable interface
	// (e.g. a VPN tunnel) and fail with "sendto: no route to host".
	iface, err := defaultMulticastInterface()
	if err != nil {
		return err
	}
	p := ipv4.NewPacketConn(s.UDPConn)
	// Enable multicast loopback so that emulators running on the same host respond.
	_ = p.SetMulticastLoopback(true)
	if err := p.SetMulticastInterface(iface); err != nil {
		return fmt.Errorf("set multicast interface %s: %w", iface.Name, err)
	}
	return nil
}

func (s *udpSocket) joinMulticast() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.joined { // joining twice is an error
		return nil
	}
	iface, err := defaultMulticastInterface()
	if err != nil {
		return err
	}
	if err := ipv4.NewPacketConn(s.UDPConn).JoinGroup(iface, &net.UDPAddr{IP: net.ParseIP(MulticastAddr)}); err != nil {
		return fmt.Errorf("join multicast group on %s: %w", iface.Name, err)
	}
	s.joined = true
	return nil
}
