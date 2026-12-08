package meshmesh

import (
	"bytes"
	"testing"
)

// Firmware layout of CMD_MULTIPATH_SEND (espmeshmesh src/espmeshmesh.cpp):
// 76 AAAAAAAA BBBB CC DDDDDDDD........DDDDDDDD AABBCCDDEE...ZZ
func TestMultiPathRequestWireLayoutWithPath(t *testing.T) {
	f, err := NewApiFrameFromStruct(MultiPathRequest{
		Id: multipathRequest, Target: 0x00B56EC4, Port: 0x00A7, PathLen: 1,
		Path: []uint32{0x00443311}, Payload: []byte{0xDE, 0xAD},
	}, DirectProtocol, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x76, 0xC4, 0x6E, 0xB5, 0x00, 0xA7, 0x00, 0x01, 0x11, 0x33, 0x44, 0x00, 0xDE, 0xAD}
	if !bytes.Equal(f.data, want) {
		t.Fatalf("got % x want % x", f.data, want)
	}
}

func TestMultiPathRequestWireLayoutNoPath(t *testing.T) {
	f, err := NewApiFrameFromStruct(MultiPathRequest{
		Id: multipathRequest, Target: 0x00123456, Payload: []byte{0x01},
	}, DirectProtocol, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x76, 0x56, 0x34, 0x12, 0x00, 0x00, 0x00, 0x00, 0x01}
	if !bytes.Equal(f.data, want) {
		t.Fatalf("got % x want % x", f.data, want)
	}
}

func TestAwaitedReplyMultipathSkipsPortAndPath(t *testing.T) {
	// multipath wrapper around a NodeIdApiRequest (0x04) whose reply is 0x05
	data := []byte{0x76, 0xC4, 0x6E, 0xB5, 0x00, 0xA7, 0x00, 0x01, 0x11, 0x33, 0x44, 0x00, 0x04}
	f := NewApiFrame(data, true)
	w1, w2, err := f.AwaitedReply()
	if err != nil {
		t.Fatal(err)
	}
	if w1 != 0x05 || w2 != 0 {
		t.Fatalf("got (%02x,%02x) want (05,00)", w1, w2)
	}
}
