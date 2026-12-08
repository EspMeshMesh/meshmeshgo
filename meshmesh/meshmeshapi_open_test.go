package meshmesh

import (
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeDrainer struct {
	mu      sync.Mutex
	rx      []byte
	idle    time.Duration
	resets  int
	timeout time.Duration
}

func (f *fakeDrainer) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rx) > 0 {
		n := copy(p, f.rx)
		f.rx = f.rx[n:]
		return n, nil
	}
	wait := f.timeout
	if wait <= 0 {
		wait = f.idle
	}
	if wait > 0 {
		f.mu.Unlock()
		time.Sleep(wait)
		f.mu.Lock()
		if len(f.rx) > 0 {
			n := copy(p, f.rx)
			f.rx = f.rx[n:]
			return n, nil
		}
	}
	return 0, nil
}

func (f *fakeDrainer) SetReadTimeout(t time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.timeout = t
	return nil
}

func (f *fakeDrainer) ResetInputBuffer() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets++
	f.rx = nil
	return nil
}

func TestDrainUntilIdleDiscardsBootJunkThenStops(t *testing.T) {
	junk := []byte("ets Jul 29 2019\r\nrst:0x1 (POWERON_RESET)\r\n\xfd garbage")
	port := &fakeDrainer{rx: append([]byte(nil), junk...), idle: 20 * time.Millisecond}

	n := drainUntilIdle(port, time.Second, 40*time.Millisecond)
	if n != len(junk) {
		t.Fatalf("drained %d bytes, want %d", n, len(junk))
	}
	if port.resets != 1 {
		t.Fatalf("ResetInputBuffer called %d times, want 1", port.resets)
	}
	if len(port.rx) != 0 {
		t.Fatalf("leftover rx %q", port.rx)
	}
}

func TestDrainUntilIdleReturnsQuicklyWhenIdle(t *testing.T) {
	port := &fakeDrainer{idle: 15 * time.Millisecond}
	start := time.Now()
	n := drainUntilIdle(port, 2*time.Second, 20*time.Millisecond)
	elapsed := time.Since(start)
	if n != 0 {
		t.Fatalf("drained %d bytes from idle port", n)
	}
	// Read timeout is clamped to at least 50ms; one empty read should settle.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("idle drain took %s, want a short wait", elapsed)
	}
}

func TestDrainUntilIdleKeepsGoingWhileDataArrives(t *testing.T) {
	port := &fakeDrainer{idle: 5 * time.Millisecond}
	go func() {
		for i := 0; i < 5; i++ {
			time.Sleep(30 * time.Millisecond)
			port.mu.Lock()
			port.rx = append(port.rx, byte('A'+i))
			port.mu.Unlock()
		}
	}()
	n := drainUntilIdle(port, 500*time.Millisecond, 80*time.Millisecond)
	if n < 5 {
		t.Fatalf("drained %d bytes, want at least the late boot bytes", n)
	}
}

func TestRetryInitCommandEventuallySucceeds(t *testing.T) {
	n := 0
	err := retryInitCommand(5, time.Millisecond, func() error {
		n++
		if n < 3 {
			return errors.New("not ready")
		}
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 3 {
		t.Fatalf("attempts = %d, want 3", n)
	}
}

func TestRetryInitCommandGivesUp(t *testing.T) {
	n := 0
	err := retryInitCommand(3, time.Millisecond, func() error {
		n++
		return errors.New("down")
	}, nil)
	if err == nil {
		t.Fatal("expected error after retries")
	}
	if n != 3 {
		t.Fatalf("attempts = %d, want 3", n)
	}
}

func TestRetryInitCommandRunsBetweenAttempts(t *testing.T) {
	between := 0
	err := retryInitCommand(3, time.Millisecond, func() error {
		return errors.New("boot junk")
	}, func() { between++ })
	if err == nil {
		t.Fatal("expected error")
	}
	if between != 2 {
		t.Fatalf("betweenAttempts = %d, want 2", between)
	}
}
