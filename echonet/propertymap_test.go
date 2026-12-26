package echonet

import (
	"bytes"
	"testing"
)

func TestParsePropertyMap(t *testing.T) {
	bitmap := make([]byte, 17)
	bitmap[0] = 16
	var want []byte
	for i := range 8 { // 0x80-0x87 and 0xF0-0xF7
		bitmap[1+i] = 0x81
	}
	for _, high := range []byte{0x80, 0xF0} {
		for i := range byte(8) {
			want = append(want, high+i)
		}
	}

	tests := []struct {
		name    string
		edt     []byte
		want    []byte
		wantErr bool
	}{
		{name: "list", edt: []byte{5, 0xDA, 0x80, 0x81, 0x88, 0xCF}, want: []byte{0x80, 0x81, 0x88, 0xCF, 0xDA}},
		{name: "no properties", edt: []byte{0}, want: []byte{}},
		{name: "bitmap", edt: bitmap, want: want},
		{name: "empty", edt: nil, wantErr: true},
		{name: "short list", edt: []byte{3, 0x80}, wantErr: true},
		{name: "short bitmap", edt: []byte{16, 0x01}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParsePropertyMap(tt.edt)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if !bytes.Equal(got, tt.want) {
				t.Errorf("got %X, want %X", got, tt.want)
			}
		})
	}
}
