package meshmesh

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"
)

type sentFrame struct {
	target  MeshNodeId
	port    uint16
	path    []uint32
	payload []byte
}

type fakeSender struct {
	mu        sync.Mutex
	frames    []sentFrame
	holdWrite bool
	pendingCb []func()
}

func (f *fakeSender) SendMultipath(target MeshNodeId, port uint16, path []uint32, payload []byte, onWritten func()) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames = append(f.frames, sentFrame{target, port, path, payload})
	if f.holdWrite {
		f.pendingCb = append(f.pendingCb, onWritten)
	} else {
		onWritten()
	}
	return nil
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.frames)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func newTestProxy(t *testing.T, s MultipathSender) *UdpOtaProxy {
	p, err := NewUdpOtaProxy(0x00B56EC4, "127.0.0.1:0", s, func(MeshNodeId) ([]uint32, error) { return []uint32{0x00C0E5A8}, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func dialProxy(t *testing.T, p *UdpOtaProxy) *net.UDPConn {
	c, err := net.DialUDP("udp4", nil, p.LocalAddr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestUdpOtaProxyForwardsDatagramAsMultipath(t *testing.T) {
	s := &fakeSender{}
	p := newTestProxy(t, s)
	c := dialProxy(t, p)
	dgram := []byte{0x83, 0, 0, 0, 1, 0, 1, 0, 0, 0xAA}
	c.Write(dgram)
	waitFor(t, func() bool { return s.count() == 1 })
	f := s.frames[0]
	if f.target != 0x00B56EC4 || f.port != 0xA7 || len(f.path) != 1 || f.path[0] != 0x00C0E5A8 || !bytes.Equal(f.payload, dgram) {
		t.Fatalf("bad frame %+v", f)
	}
}

func TestUdpOtaProxyRepliesToLatestClient(t *testing.T) {
	s := &fakeSender{}
	p := newTestProxy(t, s)
	c1 := dialProxy(t, p)
	c2 := dialProxy(t, p)
	c1.Write([]byte{1})
	waitFor(t, func() bool { return s.count() == 1 })
	c2.Write([]byte{2})
	waitFor(t, func() bool { return s.count() == 2 })

	p.HandleMeshReply(&MultiPathRecvApiReply{Source: 0x00B56EC4, Port: 0xA7, Payload: []byte{0x40, 0x99}})
	c2.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 64)
	n, err := c2.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], []byte{0x40, 0x99}) {
		t.Fatalf("latest client got % x err %v", buf[:n], err)
	}
	c1.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, err := c1.Read(buf); err == nil {
		t.Fatal("stale client must not get the reply")
	}
}

func TestUdpOtaProxyDropsOversize(t *testing.T) {
	s := &fakeSender{}
	p := newTestProxy(t, s)
	c := dialProxy(t, p)
	c.Write(make([]byte, maxOtaUdpDatagram+1))
	c.Write(make([]byte, maxOtaUdpDatagram))
	waitFor(t, func() bool { return s.count() == 1 })
	if len(s.frames[0].payload) != maxOtaUdpDatagram || p.dropOversize.Load() != 1 {
		t.Fatalf("oversize not dropped: %d %d", len(s.frames[0].payload), p.dropOversize.Load())
	}
}

func TestUdpOtaProxyBoundsQueue(t *testing.T) {
	s := &fakeSender{holdWrite: true}
	p := newTestProxy(t, s)
	c := dialProxy(t, p)
	for i := 0; i < otaUdpMaxQueued+4; i++ {
		c.Write([]byte{byte(i)})
	}
	waitFor(t, func() bool { return p.fromClient.Load() == otaUdpMaxQueued+4 })
	if s.count() != otaUdpMaxQueued || p.dropQueue.Load() != 4 {
		t.Fatalf("queued %d dropped %d", s.count(), p.dropQueue.Load())
	}
	// writer drains: new datagrams flow again
	s.mu.Lock()
	for _, cb := range s.pendingCb {
		cb()
	}
	s.pendingCb = nil
	s.mu.Unlock()
	c.Write([]byte{0xFF})
	waitFor(t, func() bool { return s.count() == otaUdpMaxQueued+1 })
}

func TestUdpOtaProxyReplyWithoutClientIsDropped(t *testing.T) {
	p := newTestProxy(t, &fakeSender{})
	p.HandleMeshReply(&MultiPathRecvApiReply{Payload: []byte{1}})
	if p.dropNoClient.Load() != 1 {
		t.Fatal("expected drop")
	}
}

func TestOtaBridgeHoldsFirstReply(t *testing.T) {
	var mu sync.Mutex
	var out []byte
	var firstAt time.Time
	d := newFirstReplyDelayer(200*time.Millisecond, func(b []byte) {
		mu.Lock()
		defer mu.Unlock()
		if firstAt.IsZero() {
			firstAt = time.Now()
		}
		out = append(out, b...)
	})
	start := time.Now()
	d.clientData()
	d.deviceData([]byte{0x00, 0x02}) // OK + version
	d.deviceData([]byte{0x45})       // features, queued behind
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if len(out) != 0 {
		t.Fatal("first reply released too early")
	}
	mu.Unlock()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(out) == 3 })
	if firstAt.Sub(start) < 190*time.Millisecond {
		t.Fatalf("held only %v", firstAt.Sub(start))
	}
	d.deviceData([]byte{0x46}) // after release: immediate
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Equal(out, []byte{0x00, 0x02, 0x45, 0x46}) {
		t.Fatalf("order % x", out)
	}
}

func TestOtaBridgeNoHoldWhenDisabled(t *testing.T) {
	var out []byte
	d := newFirstReplyDelayer(0, func(b []byte) { out = append(out, b...) })
	d.clientData()
	d.deviceData([]byte{1})
	if len(out) != 1 {
		t.Fatal("must write at once")
	}
}

func TestOtaUdpGuardMs(t *testing.T) {
	if otaUdpGuardMs(0, false) != 5 || otaUdpGuardMs(0, true) != 20 || otaUdpGuardMs(12, true) != 12 {
		t.Fatal("guard")
	}
}

func TestNormalizeOtaUdpMode(t *testing.T) {
	if NormalizeOtaUdpMode("") != "force" || NormalizeOtaUdpMode("auto") != "auto" || NormalizeOtaUdpMode("off") != "off" || NormalizeOtaUdpMode("bogus") != "force" {
		t.Fatal("mode")
	}
}
