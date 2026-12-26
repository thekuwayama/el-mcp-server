package echonet

import (
	"fmt"
	"slices"
)

// ParsePropertyMap decodes the EDT of a property map (EPC 0x9D, 0x9E or 0x9F)
// to the EPCs it lists, in ascending order.
//
// The first byte is the number of properties. Below 16, the EPCs follow as
// is. From 16 on, a 16-byte bitmap follows instead: bit b of byte i stands for
// EPC 0x80 + b*0x10 + i.
func ParsePropertyMap(edt []byte) ([]byte, error) {
	if len(edt) == 0 {
		return nil, fmt.Errorf("empty property map")
	}
	count, body := int(edt[0]), edt[1:]
	if count < 16 {
		if len(body) != count {
			return nil, fmt.Errorf("property map lists %d properties but has %d bytes", count, len(body))
		}
		epcs := slices.Clone(body)
		slices.Sort(epcs)
		return epcs, nil
	}
	if len(body) != 16 {
		return nil, fmt.Errorf("property map bitmap has %d bytes, want 16", len(body))
	}
	epcs := make([]byte, 0, count)
	for b := range 8 {
		for i := range 16 {
			if body[i]&(1<<b) != 0 {
				epcs = append(epcs, byte(0x80+b*0x10+i))
			}
		}
	}
	return epcs, nil
}
