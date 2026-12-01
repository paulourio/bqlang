package workerpool

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestPoolWakesWaitersOnStartFailure(t *testing.T) {
	t.Parallel()

	p := New("echo", 1)
	p.exe = filepath.Join(t.TempDir(), "missing-worker-exe")
	p.mu.Lock()
	p.live = 1
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := p.Call(ctx, []byte("hi"))
		errCh <- err
	}()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		n := len(p.waiters)
		p.mu.Unlock()

		if n == 1 {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	p.mu.Lock()
	p.live--
	p.broken = true
	p.wakeDeadlockedWaitersLocked()
	p.mu.Unlock()

	if err := <-errCh; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable, got %v", err)
	}
}

func TestPoolReleaseNilWakesRemainingWaitersOnReplacementFailure(t *testing.T) {
	t.Parallel()

	p := New("echo", 1)
	defer p.Close()

	p.exe = filepath.Join(t.TempDir(), "missing-worker-exe")
	p.mu.Lock()
	p.live = 1
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	errCh := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := p.Call(ctx, []byte("hi"))
			errCh <- err
		}()
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		n := len(p.waiters)
		p.mu.Unlock()

		if n == 2 {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	p.release(nil)

	for i := range 2 {
		if err := <-errCh; !errors.Is(err, ErrUnavailable) {
			t.Fatalf("waiter %d: expected ErrUnavailable, got %v", i, err)
		}
	}
}

func TestPoolReplacementCancelDoesNotLeakWorker(t *testing.T) {
	t.Parallel()

	p := New("echo", 1)

	w, err := p.acquire(context.Background())
	if err != nil {
		t.Fatalf("initial acquire: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, aerr := p.acquire(ctx)
		done <- aerr
	}()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		n := len(p.waiters)
		p.mu.Unlock()

		if n == 1 {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	w.kill()
	p.release(nil)
	cancel()
	<-done

	p.Close()

	p.mu.Lock()
	live := p.live
	p.mu.Unlock()
	if live != 0 {
		t.Fatalf("expected p.live == 0 after Close, got %d", live)
	}
}

func TestReadFrameBound(t *testing.T) {
	t.Parallel()

	// Just under/at bound header check: 4-byte payload succeeds.
	var okBuf bytes.Buffer
	if err := writeFrame(&okBuf, []byte("ping")); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	got, err := readFrame(&okBuf)
	if err != nil || string(got) != "ping" {
		t.Fatalf("readFrame control = (%q, %v), want (ping, nil)", got, err)
	}

	// Just past maxFrame fails naming the bound without allocating.
	var over [4]byte
	binary.BigEndian.PutUint32(over[:], maxFrame+1)
	if _, err := readFrame(bytes.NewReader(over[:])); err == nil {
		t.Fatalf("expected error for frame > maxFrame (%d)", maxFrame)
	}
}
