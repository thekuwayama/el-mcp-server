package echonet

import "net"

// Listener receives the property value notifications (INF) devices send on
// their own. UDPPort stays bound while it is open.
type Listener struct {
	l *listener
}

// Listen joins the ECHONET Lite multicast group and calls onINF for each INF
// frame until the Listener is closed. Requests and discoveries can run in the
// meantime. onINF runs on the receive loop, so it must return quickly and must
// not call any function of this package that communicates, nor Close.
func Listen(onINF func(ip string, f *Frame)) (*Listener, error) {
	return defaultHub.listen(onINF)
}

func (h *hub) listen(onINF func(ip string, f *Frame)) (*Listener, error) {
	l, err := h.register(func(src net.IP, f *Frame) {
		if f.ESV == ESVInf {
			onINF(src.String(), f)
		}
	})
	if err != nil {
		return nil, err
	}
	if err := l.sock.joinMulticast(); err != nil {
		_ = l.close()
		return nil, err
	}
	return &Listener{l}, nil
}

// Close stops the calls to onINF. UDPPort is released once no request or
// discovery is in progress either.
func (l *Listener) Close() error {
	return l.l.close()
}
