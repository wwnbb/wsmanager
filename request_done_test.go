package wsmanager

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wwnbb/wsmanager/states"
)

func TestSendRequestContextReturnsGenerationDone(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m := wbConnect(t, srv.url)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done, err := m.SendRequestContext(ctx, map[string]any{"req": 1})
	if err != nil {
		t.Fatalf("SendRequestContext: %v", err)
	}
	if done == nil {
		t.Fatal("SendRequestContext returned no done channel for a written request")
	}
	select {
	case <-done:
		t.Fatal("done closed while the connection is up")
	default:
	}
	wbWaitFor(t, func() bool { return len(srv.received()) == 1 }, "delivered message")

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("done of a closed connection was not closed")
	}

	// A new generation has its own done channel; the old one stays closed.
	if err := m.Connect(); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	next, err := m.SendRequestContext(ctx, map[string]any{"req": 2})
	if err != nil {
		t.Fatalf("SendRequestContext on the new connection: %v", err)
	}
	if next == nil || next == done {
		t.Fatal("the new connection reused the done channel of the old one")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old done channel closed again")
	}
	select {
	case <-next:
		t.Fatal("done of the new connection closed while it is up")
	default:
	}
}

func TestSendRequestContextNotConnectedIsDefinite(t *testing.T) {
	m := NewWSManager("wss://example.com/ws", context.Background(), testErrLogger())
	done, err := m.SendRequestContext(context.Background(), map[string]any{"req": 1})
	if done != nil {
		t.Fatal("done returned for a request that was not written")
	}
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("err = %v, want ErrNotConnected", err)
	}
	if !strings.Contains(err.Error(), "current state: New") {
		t.Fatalf("err = %q, want the state in the message", err)
	}
	if m.GetConnState() != states.StateNew {
		t.Fatalf("state = %v, want new", m.GetConnState())
	}
}

// TestSendRequestContextBoundedByWriteTimeout: the write timeout, not the
// caller's longer budget, decides when a write that cannot get the lock gives
// up, and nothing reaches the socket.
func TestSendRequestContextBoundedByWriteTimeout(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m, conns := wbGatedConnect(t, srv.url)
	g := <-conns
	conn := m.getConn()

	if err := m.SetWriteTimeout(100 * time.Millisecond); err != nil {
		t.Fatalf("SetWriteTimeout: %v", err)
	}
	if err := conn.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	defer conn.unlockWrite()

	before := g.writes.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	done, err := m.SendRequestContext(ctx, map[string]any{"req": 1})
	elapsed := time.Since(start)
	if done != nil {
		t.Fatal("done returned for a request that was not written")
	}
	if !errors.Is(err, ErrWriteLockWait) {
		t.Fatalf("err = %v, want ErrWriteLockWait", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("write gave up after %v, want about the 100ms write timeout", elapsed)
	}
	if n := g.writes.Load() - before; n != 0 {
		t.Fatalf("%d socket writes for a request that was never sent", n)
	}
	wbAssertUp(t, m, conn)
}

// TestSendRequestContextCanceledCtxIsNotSent: a caller that gave up before the
// lock was free gets a definite failure, and the connection stays up.
func TestSendRequestContextCanceledCtxIsNotSent(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m, conns := wbGatedConnect(t, srv.url)
	g := <-conns
	conn := m.getConn()

	if err := conn.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	defer conn.unlockWrite()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := g.writes.Load()
	done, err := m.SendRequestContext(ctx, map[string]any{"req": 1})
	if done != nil {
		t.Fatal("done returned for a request that was not written")
	}
	if !errors.Is(err, ErrWriteLockWait) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want ErrWriteLockWait wrapping Canceled", err)
	}
	if n := g.writes.Load() - before; n != 0 {
		t.Fatalf("%d socket writes for a canceled request", n)
	}
	wbAssertUp(t, m, conn)
}
