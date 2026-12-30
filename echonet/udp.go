package echonet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"time"
)

var tidCounter atomic.Uint32

// ErrPropertyNotAvailable is wrapped by the error GetProperty returns when the
// device answered Get_SNA, i.e. it does not support (or cannot currently
// provide) the requested property. Callers can tell this apart from timeouts
// and other failures with errors.Is.
var ErrPropertyNotAvailable = errors.New("not available")

func nextTID() uint16 {
	return uint16(tidCounter.Add(1))
}

// Send sends a frame to the given IP address (unicast) and waits for a
// matching response, until timeout elapses or ctx is done. Requests to the
// same device are sent one at a time; timeout does not include that wait.
func Send(ctx context.Context, ip string, frame *Frame, timeout time.Duration) (*Frame, error) {
	raddr := &net.UDPAddr{IP: net.ParseIP(ip), Port: UDPPort}
	if raddr.IP == nil {
		return nil, fmt.Errorf("invalid IP address: %s", ip)
	}
	return defaultHub.send(ctx, frame, raddr, timeout)
}

// isResponse reports whether f is a response to the request identified by tid.
// Checking the ESV matters because the TID of an INF or a request, chosen by
// the device, can happen to equal tid.
func isResponse(f *Frame, tid uint16) bool {
	switch f.ESV {
	case ESVGetRes, ESVGetSNA, ESVSetRes, ESVSetCSNA:
		return f.TID == tid
	}
	return false
}

// DiscoverResult holds the result of a device discovery.
type DiscoverResult struct {
	IP   string
	EOJs []uint32
}

// Discover sends an instance list Get to the ECHONET Lite multicast address
// and collects responses until the timeout expires. If ctx is canceled
// first, collection stops and ctx's error is returned.
func Discover(ctx context.Context, timeout time.Duration) ([]DiscoverResult, error) {
	return defaultHub.discover(ctx, timeout)
}

func (h *hub) discover(ctx context.Context, timeout time.Duration) ([]DiscoverResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	tid := nextTID()
	dst := &net.UDPAddr{IP: net.ParseIP(MulticastAddr), Port: UDPPort}
	c := &discoverCollector{tid: tid, seen: map[string]bool{}}
	err := h.exchange(ctx, NewGetRequest(tid, NodeProfileEOJ, 0xD6), dst, timeout, func(src net.IP, f *Frame) bool {
		c.add(src, f)
		return false
	})
	// Running out of time, even at ctx's deadline, is the normal end of the
	// collection window. A canceled caller no longer wants the results.
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return c.results, nil
	}
	return nil, err
}

// discoverCollector gathers the responses to the discovery request tid.
type discoverCollector struct {
	tid     uint16
	seen    map[string]bool
	results []DiscoverResult
}

// add records the device at src if f is its first valid response. The IP is
// only marked as seen then, so that stray frames (e.g. a late response to an
// earlier get_property, a Get_SNA or an unsolicited INF) do not hide the real
// response.
func (c *discoverCollector) add(src net.IP, f *Frame) {
	ip := src.String()
	if c.seen[ip] {
		return
	}
	eojs, ok := parseDiscoverResponse(f, c.tid)
	if !ok {
		return
	}
	c.seen[ip] = true
	c.results = append(c.results, DiscoverResult{IP: ip, EOJs: eojs})
}

// parseDiscoverResponse checks whether resp is a Get_Res to the discovery
// request identified by tid and, if so, returns the EOJs listed in its
// self-node instance list S (EPC 0xD6). It reports false for frames that carry
// a different TID, are not Get_Res, or lack EPC 0xD6.
func parseDiscoverResponse(resp *Frame, tid uint16) ([]uint32, bool) {
	if resp.TID != tid || resp.ESV != ESVGetRes {
		return nil, false
	}
	for _, p := range resp.Props {
		if p.EPC == 0xD6 {
			return parseInstanceList(p.EDT), true
		}
	}
	return nil, false
}

// defaultMulticastInterface returns the first up, non-loopback,
// non-point-to-point network interface with an IPv4 address and multicast
// support, for use as the outgoing interface of a multicast send.
func defaultMulticastInterface() (*net.Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list network interfaces: %w", err)
	}

	for _, iface := range ifaces {
		if !isMulticastCandidate(iface.Flags) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if ok && ipNet.IP.To4() != nil {
				return &iface, nil
			}
		}
	}
	return nil, fmt.Errorf("no active IPv4 multicast-capable network interface found")
}

// isMulticastCandidate reports whether an interface with the given flags can
// be used to reach ECHONET Lite devices on the LAN by multicast. Point-to-point
// interfaces are excluded: VPN tunnels such as macOS utun also carry the
// MULTICAST flag but do not lead to the local network.
func isMulticastCandidate(flags net.Flags) bool {
	return flags&net.FlagUp != 0 &&
		flags&net.FlagLoopback == 0 &&
		flags&net.FlagPointToPoint == 0 &&
		flags&net.FlagMulticast != 0
}

// GetProperty retrieves a single EPC value from a device via unicast UDP.
func GetProperty(ctx context.Context, ip string, eoj uint32, epc byte, timeout time.Duration) ([]byte, error) {
	tid := nextTID()
	req := NewGetRequest(tid, eoj, epc)
	resp, err := Send(ctx, ip, req, timeout)
	if err != nil {
		return nil, err
	}
	return parseGetPropertyResponse(resp, epc)
}

// parseGetPropertyResponse extracts the value of epc from the response to a
// single-EPC Get. A Get_SNA response yields an error wrapping
// ErrPropertyNotAvailable.
func parseGetPropertyResponse(resp *Frame, epc byte) ([]byte, error) {
	if resp.ESV == ESVGetSNA {
		return nil, fmt.Errorf("device returned Get_SNA (EPC %02X %w)", epc, ErrPropertyNotAvailable)
	}
	if resp.ESV != ESVGetRes {
		return nil, fmt.Errorf("unexpected ESV: %02X", resp.ESV)
	}
	for _, p := range resp.Props {
		if p.EPC == epc {
			return p.EDT, nil
		}
	}
	return nil, fmt.Errorf("EPC %02X not found in response", epc)
}

// GetProperties retrieves several EPC values from a device with a single
// unicast Get (OPC = len(epcs)), so an unreachable device costs one timeout
// instead of one per EPC. The returned map holds only the EPCs the device
// actually returned; with Get_SNA, EPCs it could not read (PDC = 0) are
// omitted. An error is returned only when no usable response was received.
func GetProperties(ctx context.Context, ip string, eoj uint32, timeout time.Duration, epcs ...byte) (map[byte][]byte, error) {
	if len(epcs) == 0 {
		return map[byte][]byte{}, nil
	}
	if len(epcs) > MaxOPC {
		return nil, fmt.Errorf("too many EPCs in one Get: %d", len(epcs))
	}
	tid := nextTID()
	req := NewGetRequest(tid, eoj, epcs...)
	resp, err := Send(ctx, ip, req, timeout)
	if err != nil {
		return nil, err
	}
	return parseGetResponse(resp, epcs)
}

// parseGetResponse extracts the requested EPC values from a Get_Res or
// Get_SNA response. In Get_SNA, a property with an empty EDT (PDC = 0) marks
// an EPC the device could not read, so it is left out of the result; EPCs
// that were not requested are ignored as well.
func parseGetResponse(resp *Frame, epcs []byte) (map[byte][]byte, error) {
	if resp.ESV != ESVGetRes && resp.ESV != ESVGetSNA {
		return nil, fmt.Errorf("unexpected ESV: %02X", resp.ESV)
	}
	requested := make(map[byte]bool, len(epcs))
	for _, epc := range epcs {
		requested[epc] = true
	}
	props := make(map[byte][]byte, len(resp.Props))
	for _, p := range resp.Props {
		if !requested[p.EPC] {
			continue
		}
		if resp.ESV == ESVGetSNA && len(p.EDT) == 0 {
			continue
		}
		props[p.EPC] = p.EDT
	}
	return props, nil
}

// SetProperty writes a single EPC value to a device via unicast UDP SetC,
// waiting for the device's Set_Res (success) or SetC_SNA (failure) response.
func SetProperty(ctx context.Context, ip string, eoj uint32, epc byte, edt []byte, timeout time.Duration) error {
	tid := nextTID()
	req := NewSetCRequest(tid, eoj, epc, edt)
	resp, err := Send(ctx, ip, req, timeout)
	if err != nil {
		return err
	}
	if resp.ESV == ESVSetCSNA {
		return fmt.Errorf("device returned SetC_SNA (EPC %02X write rejected)", epc)
	}
	if resp.ESV != ESVSetRes {
		return fmt.Errorf("unexpected ESV: %02X", resp.ESV)
	}
	return nil
}

// parseInstanceList decodes the EDT of EPC 0xD5/0xD6 to a slice of EOJ values.
// Format: [count(1)] [EOJ(3)] × count
func parseInstanceList(edt []byte) []uint32 {
	if len(edt) < 1 {
		return nil
	}
	count := int(edt[0])
	eojs := make([]uint32, 0, count)
	for i := 0; i < count && 1+i*3+2 < len(edt); i++ {
		base := 1 + i*3
		eoj := uint32(edt[base])<<16 | uint32(edt[base+1])<<8 | uint32(edt[base+2])
		eojs = append(eojs, eoj)
	}
	return eojs
}
