package meshmesh

import (
	"container/list"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.bug.st/serial"
)

// fakeWritePort records write times; only Write is used by the writer.
type fakeWritePort struct {
	serial.Port
	mu     sync.Mutex
	writes []time.Time
	drains int
}

func (f *fakeWritePort) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, time.Now())
	return len(p), nil
}

func (f *fakeWritePort) Drain() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drains++
	return nil
}

func newTestSerialConn(port serial.Port) *SerialConnection {
	return &SerialConnection{isPortOpen: true, port: port, Sessions: list.New(), wake: make(chan struct{}, 1)}
}

func queueFrames(t *testing.T, c *SerialConnection, n int, guardMs int, written *int) {
	for i := 0; i < n; i++ {
		f, err := NewApiFrameFromStruct(MultiPathRequest{Id: multipathRequest, Target: 0x00B56EC4, Port: 0xA7, Payload: []byte{byte(i)}}, DirectProtocol, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		s := NewSimpleSerialSession(f)
		s.GuardMs = guardMs
		s.OnWritten = func() { *written++ }
		c.QueueApiSession(s)
	}
}

func TestWriterAppliesSessionGuardTime(t *testing.T) {
	port := &fakeWritePort{}
	c := newTestSerialConn(port)
	written := 0
	queueFrames(t, c, 5, 5, &written)
	start := time.Now()
	for i := 0; i < 5; i++ {
		if !c.writeNext() {
			t.Fatal("writeNext failed")
		}
	}
	elapsed := time.Since(start)
	if written != 5 || len(port.writes) != 5 {
		t.Fatalf("written %d writes %d", written, len(port.writes))
	}
	// 5 frames with a 5 ms guard: well below the 250 ms the default 50 ms guard needs
	if elapsed < 25*time.Millisecond || elapsed > 150*time.Millisecond {
		t.Fatalf("elapsed %v", elapsed)
	}
}

func TestWriterDefaultGuardTime(t *testing.T) {
	port := &fakeWritePort{}
	c := newTestSerialConn(port)
	written := 0
	queueFrames(t, c, 2, 0, &written)
	start := time.Now()
	c.writeNext()
	c.writeNext()
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("default guard not applied: %v", elapsed)
	}
}

func TestWriterWakesOnQueue(t *testing.T) {
	port := &fakeWritePort{}
	c := newTestSerialConn(port)
	done := make(chan struct{})
	go func() {
		c.writeNext() // idle: waits for work
		close(done)
	}()
	time.Sleep(5 * time.Millisecond)
	written := 0
	start := time.Now()
	queueFrames(t, c, 1, 5, &written)
	<-done
	if time.Since(start) > 30*time.Millisecond {
		t.Fatalf("writer not woken by QueueApiSession: %v", time.Since(start))
	}
}

func TestUnsolicitedFrameDispatchedWhileReplyPending(t *testing.T) {
	c := newTestSerialConn(&fakeWritePort{})
	got := make(chan MultiPathRecvApiReply, 1)
	c.AddFrameReceivedCallback(multipathRecvApiReply, 0, func(d any) { got <- d.(MultiPathRecvApiReply) })
	pending := &SerialSession{WaitReply1: nodeIdApiReply}
	pending.Wait.Add(1)
	c.session = pending

	c.ReadFrame([]byte{0x77, 0xC4, 0x6E, 0xB5, 0x00, 0xA7, 0x00, 0x00, 0x41})
	select {
	case r := <-got:
		if r.Source != 0x00B56EC4 || r.Payload[0] != 0x41 {
			t.Fatalf("bad %+v", r)
		}
	default:
		t.Fatal("0x77 dropped while a reply was pending")
	}
	if c.session != pending {
		t.Fatal("pending session must stay")
	}
}

// partialWritePort accepts at most chunk bytes per call and returns EINTR once,
// as a blocking tty write interrupted by a signal (Go preemption) does.
type partialWritePort struct {
	serial.Port
	chunk  int
	eintr  bool
	data   []byte
	drains int
}

func (p *partialWritePort) Write(b []byte) (int, error) {
	if !p.eintr {
		p.eintr = true
		return 0, syscall.EINTR
	}
	n := min(len(b), p.chunk)
	p.data = append(p.data, b[:n]...)
	return n, nil
}

func (p *partialWritePort) Drain() error { p.drains++; return nil }

func TestWriterCompletesPartialWrites(t *testing.T) {
	port := &partialWritePort{chunk: 27}
	c := newTestSerialConn(port)
	written := 0
	queueFrames(t, c, 1, 1, &written)
	f, _ := NewApiFrameFromStruct(MultiPathRequest{Id: multipathRequest, Target: 0x00B56EC4, Port: 0xA7, Payload: []byte{0}}, DirectProtocol, 0, nil)
	want := f.Output()
	if !c.writeNext() {
		t.Fatal("writeNext failed on partial writes")
	}
	if string(port.data) != string(want) {
		t.Fatalf("written %x want %x", port.data, want)
	}
	if written != 1 {
		t.Fatalf("OnWritten called %d times", written)
	}
	if port.drains != 1 {
		t.Fatalf("expected a drain for a guarded session, got %d", port.drains)
	}
}

func TestWriterNoDrainForDefaultSessions(t *testing.T) {
	port := &fakeWritePort{}
	c := newTestSerialConn(port)
	written := 0
	queueFrames(t, c, 1, 0, &written)
	if !c.writeNext() {
		t.Fatal("writeNext failed")
	}
	if port.drains != 0 {
		t.Fatalf("unexpected drain for default session")
	}
}
