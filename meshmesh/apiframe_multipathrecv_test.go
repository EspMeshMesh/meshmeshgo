package meshmesh

import (
	"bytes"
	"testing"
)

// Firmware layout of CMD_MULTIPATH_RECV (espmeshmesh 1.8.0 src/serialframes.cpp):
// 77 SSSSSSSS PPPP LL path(LL*u32) payload
func TestDecodeMultiPathRecv(t *testing.T) {
	raw := []byte{0x77, 0xC4, 0x6E, 0xB5, 0x00, 0xA7, 0x00, 0x01, 0xCC, 0xBB, 0xAA, 0x00, 0x78, 0x79}
	v, err := NewApiFrame(raw, true).Decode()
	if err != nil {
		t.Fatal(err)
	}
	r, ok := v.(MultiPathRecvApiReply)
	if !ok {
		t.Fatalf("decoded %T", v)
	}
	if r.Source != 0x00B56EC4 || r.Port != 0xA7 || r.PathLen != 1 || len(r.Path) != 1 || r.Path[0] != 0x00AABBCC {
		t.Fatalf("bad header %+v", r)
	}
	if !bytes.Equal(r.Payload, []byte("xy")) {
		t.Fatalf("payload % x", r.Payload)
	}
}

func TestDecodeMultiPathRecvNoPath(t *testing.T) {
	raw := []byte{0x77, 0xA8, 0xE5, 0xC0, 0x00, 0xA7, 0x00, 0x00, 0x40, 0x01}
	v, err := NewApiFrame(raw, true).Decode()
	if err != nil {
		t.Fatal(err)
	}
	r := v.(MultiPathRecvApiReply)
	if r.Source != 0x00C0E5A8 || r.Port != 0xA7 || r.PathLen != 0 || len(r.Path) != 0 || !bytes.Equal(r.Payload, []byte{0x40, 0x01}) {
		t.Fatalf("bad %+v", r)
	}
}

func TestDecodeMultiPathRecvTruncated(t *testing.T) {
	// pathLen 2 but only one path entry
	raw := []byte{0x77, 0xA8, 0xE5, 0xC0, 0x00, 0xA7, 0x00, 0x02, 0xCC, 0xBB, 0xAA, 0x00}
	if _, err := NewApiFrame(raw, true).Decode(); err == nil {
		t.Fatal("want error")
	}
}
