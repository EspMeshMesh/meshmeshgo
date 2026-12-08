package meshmesh

import (
	"bytes"
	"testing"
)

// Firmware layout of CMD_UNICAST_SEND (espmeshmesh src/espmeshmesh.cpp):
// 72 AAAAAAAA BBBB AABBCCDDEE...ZZ   (accepted when len > 7)
func TestUnicastRequestWireLayout(t *testing.T) {
	f, err := NewApiFrameFromStruct(UnicastRequest{
		Id: connectedUnicastRequest, Target: 0x0094E935, Port: 0,
		Payload: []byte{0x02},
	}, DirectProtocol, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x72, 0x35, 0xE9, 0x94, 0x00, 0x00, 0x00, 0x02}
	if !bytes.Equal(f.data, want) {
		t.Fatalf("got % x want % x", f.data, want)
	}
}

func TestUnicastProtocolWrapsWithPort(t *testing.T) {
	// NodeIdApiRequest (0x04) sent via unicast to a remote node
	f, err := NewApiFrameFromStruct(NodeIdApiRequest{}, UnicastProtocol, 0x00C0E5A8, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x72, 0xA8, 0xE5, 0xC0, 0x00, 0x00, 0x00, 0x04}
	if !bytes.Equal(f.data, want) {
		t.Fatalf("got % x want % x", f.data, want)
	}
}

func TestAwaitedReplyUnicastSkipsPort(t *testing.T) {
	// unicast wrapper around a NodeIdApiRequest (0x04) whose reply is 0x05
	data := []byte{0x72, 0xA8, 0xE5, 0xC0, 0x00, 0x00, 0x00, 0x04}
	f := NewApiFrame(data, true)
	w1, w2, err := f.AwaitedReply()
	if err != nil {
		t.Fatal(err)
	}
	if w1 != 0x05 || w2 != 0 {
		t.Fatalf("got (%02x,%02x) want (05,00)", w1, w2)
	}
}
