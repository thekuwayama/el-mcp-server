package echonet

import (
	"net"
	"testing"
)

func TestDiscoverCollectorIgnoresStrayFrames(t *testing.T) {
	list := []Property{{EPC: 0xD6, EDT: []byte{1, 0x02, 0x7D, 0x01}}}
	c := &discoverCollector{tid: 7, seen: map[string]bool{}}
	src := net.IPv4(192, 0, 2, 1)
	c.add(src, &Frame{TID: 7, ESV: ESVInf, Props: list})
	c.add(src, &Frame{TID: 7, ESV: ESVGetRes, Props: list})
	c.add(src, &Frame{TID: 7, ESV: ESVGetRes, Props: list})
	if len(c.results) != 1 || c.results[0].IP != "192.0.2.1" || c.results[0].EOJs[0] != 0x027D01 {
		t.Errorf("results = %+v, want one device with 027D01", c.results)
	}
}
