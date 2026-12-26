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

// activeListener is the Listener that currently owns UDPPort, if any. While it
// is set, Send and Discover exchange frames over its socket instead of binding
// UDPPort themselves. Guarded by udpMu.
var activeListener *Listener

// Listener keeps UDPPort bound and joined to the ECHONET Lite multicast group
// to receive the property value notifications (INF) devices send on their own.
// Everything else that arrives is handed to the Send or Discover in progress.
type Listener struct {
	conn  *net.UDPConn
	onINF func(ip string, f *Frame)
	done  chan struct{}

	mu sync.Mutex
	// receive gets the non-INF packets while a Send or Discover is in
	// progress. udpMu allows only one of them at a time.
	receive func(src net.IP, data []byte)
}

// Listen binds UDPPort, joins the multicast group and calls onINF for each INF
// frame until the Listener is closed. onINF runs on the receive loop, so it
// must return quickly and must not call Send, Discover or Close. Only one
// Listener can be open at a time.
func Listen(onINF func(ip string, f *Frame)) (*Listener, error) {
	udpMu.Lock()
	defer udpMu.Unlock()

	if activeListener != nil {
		return nil, errors.New("already listening")
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: UDPPort})
	if err != nil {
		return nil, fmt.Errorf("listen udp :%d: %w", UDPPort, err)
	}
	if err := joinMulticast(conn); err != nil {
		conn.Close()
		return nil, err
	}

	l := newListener(conn, onINF)
	activeListener = l
	return l, nil
}

// joinMulticast sets conn up to both send to and receive from the ECHONET Lite
// multicast group on the LAN interface.
func joinMulticast(conn *net.UDPConn) error {
	iface, err := defaultMulticastInterface()
	if err != nil {
		return err
	}
	p := ipv4.NewPacketConn(conn)
	_ = p.SetMulticastLoopback(true)
	if err := p.SetMulticastInterface(iface); err != nil {
		return fmt.Errorf("set multicast interface %s: %w", iface.Name, err)
	}
	if err := p.JoinGroup(iface, &net.UDPAddr{IP: net.ParseIP(MulticastAddr)}); err != nil {
		return fmt.Errorf("join multicast group on %s: %w", iface.Name, err)
	}
	return nil
}

func newListener(conn *net.UDPConn, onINF func(ip string, f *Frame)) *Listener {
	l := &Listener{conn: conn, onINF: onINF, done: make(chan struct{})}
	go l.loop()
	return l
}

// Close releases UDPPort, after any Send or Discover in progress finishes.
func (l *Listener) Close() error {
	udpMu.Lock()
	defer udpMu.Unlock()

	if activeListener == l {
		activeListener = nil
	}
	err := l.conn.Close()
	<-l.done
	return err
}

func (l *Listener) loop() {
	defer close(l.done)
	buf := make([]byte, 1500)
	for {
		n, src, err := l.conn.ReadFromUDP(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Transient, e.g. the network went away; avoid a busy loop.
			time.Sleep(100 * time.Millisecond)
			continue
		}
		l.dispatch(src.IP, buf[:n])
	}
}

// dispatch routes one packet: INF frames to onINF, the rest to the Send or
// Discover in progress. Packets nobody is waiting for are dropped.
func (l *Listener) dispatch(src net.IP, data []byte) {
	f, err := Decode(data)
	if err != nil {
		return
	}
	if f.ESV == ESVInf {
		l.onINF(src.String(), f)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.receive != nil {
		l.receive(src, data)
	}
}

// exchange writes data to dst and passes the packets that arrive to receive
// until it returns true, timeout elapses or ctx is done. The caller must hold
// udpMu. receive is never called after exchange returns.
func (l *Listener) exchange(ctx context.Context, data []byte, dst *net.UDPAddr, timeout time.Duration, receive func(src net.IP, data []byte) bool) error {
	finished := make(chan struct{})
	var once sync.Once
	l.setReceive(func(src net.IP, data []byte) {
		if receive(src, data) {
			once.Do(func() { close(finished) })
		}
	})
	defer l.setReceive(nil)

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	if _, err := l.conn.WriteToUDP(data, dst); err != nil {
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

func (l *Listener) setReceive(receive func(src net.IP, data []byte)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.receive = receive
}
