package lsp_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/paulourio/bqlang/lsp"
)

func TestRepro_A1_ServeAfterCloseHangs(t *testing.T) {
	srv, err := lsp.NewServer(lsp.ServerOptions{
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	defer func() {
		_ = cw.Close()
		_ = cr.Close()
		_ = sw.Close()
	}()

	// Simulate early caller return executing `defer srv.Close()` before `go srv.Serve(...)`
	// installs s.serveCancel inside Serve().
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx, sr, sw)
	}()

	select {
	case err := <-done:
		t.Logf("Serve returned promptly after Close: %v", err)
	case <-time.After(250 * time.Millisecond):
		// Even calling srv.Close() a second time is a no-op because s.closed is already true.
		_ = srv.Close()
		select {
		case <-done:
		case <-time.After(100 * time.Millisecond):
			cancel()
			_ = cw.Close()
			<-done
			t.Fatalf("Serve blocked indefinitely after Server.Close() and could not be unblocked by a subsequent srv.Close()")
		}
	}
}
