package echonet

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

type infMessage struct {
	ip    string
	frame *Frame
}

// newTestListener makes a Listener on an ephemeral loopback port active, so
// that Send and Discover share it, and returns the INFs it receives.
func newTestListener(t *testing.T) (*Listener, chan infMessage) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	infs := make(chan infMessage, 8)
	l := newListener(conn, func(ip string, f *Frame) { infs <- infMessage{ip, f} })
	udpMu.Lock()
	activeListener = l
	udpMu.Unlock()
	t.Cleanup(func() { _ = l.Close() })
	return l, infs
}

// newFakeDevice answers each request it receives with the frames reply builds.
func newFakeDevice(t *testing.T, reply func(req *Frame) []*Frame) *net.UDPAddr {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, src, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req, err := Decode(buf[:n])
			if err != nil {
				continue
			}
			for _, f := range reply(req) {
				if data, err := f.Encode(); err == nil {
					_, _ = conn.WriteToUDP(data, src)
				}
			}
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr)
}

// TestListenerSeparatesINFFromResponse sends an INF with the TID of the
// request right before its response: each must reach its own destination.
func TestListenerSeparatesINFFromResponse(t *testing.T) {
	l, infs := newTestListener(t)
	const eoj = uint32(0x027D01)
	dev := newFakeDevice(t, func(req *Frame) []*Frame {
		return []*Frame{
			{TID: req.TID, SEOJ: eoj, DEOJ: NodeProfileEOJ, ESV: ESVInf, Props: []Property{{EPC: 0xDA, EDT: []byte{0x44}}}},
			{TID: req.TID + 1, SEOJ: eoj, DEOJ: ControllerEOJ, ESV: ESVGetRes, Props: []Property{{EPC: 0xDA, EDT: []byte{0x00}}}},
			{TID: req.TID, SEOJ: eoj, DEOJ: ControllerEOJ, ESV: ESVGetRes, Props: []Property{{EPC: 0xDA, EDT: []byte{0x46}}}},
		}
	})

	req := NewGetRequest(nextTID(), eoj, 0xDA)
	data, err := req.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var resp *Frame
	udpMu.Lock()
	err = l.exchange(context.Background(), data, dev, 2*time.Second, func(src net.IP, data []byte) bool {
		var ok bool
		if resp == nil {
			resp, ok = matchResponse(src, data, dev.IP, req.TID)
		}
		return ok
	})
	udpMu.Unlock()
	if err != nil {
		t.Fatalf("exchange() error = %v", err)
	}
	if got := resp.Props[0].EDT[0]; got != 0x46 {
		t.Errorf("response EDT = %02X, want 46", got)
	}
	select {
	case inf := <-infs:
		if inf.ip != "127.0.0.1" || inf.frame.SEOJ != eoj || inf.frame.Props[0].EDT[0] != 0x44 {
			t.Errorf("unexpected INF: %+v", inf)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("INF was not delivered")
	}
}

func TestListenerExchangeEnds(t *testing.T) {
	l, _ := newTestListener(t)
	silent := newFakeDevice(t, func(*Frame) []*Frame { return nil })
	never := func(net.IP, []byte) bool { return false }

	udpMu.Lock()
	defer udpMu.Unlock()
	if err := l.exchange(context.Background(), []byte{0}, silent, 20*time.Millisecond, never); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("timeout: error = %v, want os.ErrDeadlineExceeded", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if err := l.exchange(ctx, []byte{0}, silent, 5*time.Second, never); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: error = %v, want context.Canceled", err)
	}
}

func TestListenerClose(t *testing.T) {
	l, _ := newTestListener(t)
	if _, err := Listen(func(string, *Frame) {}); err == nil {
		t.Error("Listen() while another Listener is open succeeded, want an error")
	}
	if err := l.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	udpMu.Lock()
	defer udpMu.Unlock()
	if activeListener != nil {
		t.Error("activeListener is still set after Close")
	}
}

func TestDiscoverCollectorIgnoresStrayPackets(t *testing.T) {
	encode := func(f *Frame) []byte {
		data, err := f.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	list := []Property{{EPC: 0xD6, EDT: []byte{1, 0x02, 0x7D, 0x01}}}
	c := &discoverCollector{tid: 7, seen: map[string]bool{}}
	src := net.IPv4(192, 0, 2, 1)
	c.add(src, encode(&Frame{TID: 7, ESV: ESVInf, Props: list}))
	c.add(src, encode(&Frame{TID: 7, ESV: ESVGetRes, Props: list}))
	c.add(src, encode(&Frame{TID: 7, ESV: ESVGetRes, Props: list}))
	if len(c.results) != 1 || c.results[0].IP != "192.0.2.1" || c.results[0].EOJs[0] != 0x027D01 {
		t.Errorf("results = %+v, want one device with 027D01", c.results)
	}
}
