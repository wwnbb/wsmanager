package wsmanager

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/wwnbb/wsmanager/states"
)

// wbServer is a local peer: send runs first on each connection, then the
// peer records every message it reads verbatim, or reads nothing when read
// is false.
type wbServer struct {
	url string
	mu  sync.Mutex
	got []string
}

func newWBServer(t *testing.T, read bool, send func(ctx context.Context, c *websocket.Conn)) *wbServer {
	t.Helper()
	s := &wbServer{}
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		if send != nil {
			send(ctx, c)
		}
		if !read {
			<-ctx.Done()
			return
		}
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			s.mu.Lock()
			s.got = append(s.got, string(data))
			s.mu.Unlock()
		}
	}))
	t.Cleanup(func() {
		close(stop)
		srv.Close()
	})
	s.url = "ws" + strings.TrimPrefix(srv.URL, "http")
	return s
}

func (s *wbServer) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...)
}

func wbConnect(t *testing.T, url string, dataChSize ...int) *WSManager {
	t.Helper()
	m := NewWSManager(url, context.Background(), testErrLogger(), dataChSize...)
	m.SetPinger(nil)
	if err := m.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		_ = m.Close()
		m.Wait()
	})
	return m
}

func wbWaitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func wbAssertUp(t *testing.T, m *WSManager, conn *WSConnection) {
	t.Helper()
	if m.GetConnState() != states.StateConnected || m.getConn() != conn {
		t.Fatalf("connection torn down (state %v)", m.GetConnState())
	}
	select {
	case ev := <-m.DisconnectSig:
		t.Fatalf("unexpected disconnect: %+v", ev)
	default:
	}
}

func wbExpectDisconnect(t *testing.T, m *WSManager) {
	t.Helper()
	select {
	case <-m.DisconnectSig:
	case <-time.After(5 * time.Second):
		t.Fatal("connection not torn down after a write timeout")
	}
	if m.GetConnState() != states.StateDisconnected {
		t.Fatalf("state = %v, want Disconnected", m.GetConnState())
	}
}

// wbGatedConn wraps the client socket: while hold is set, Write blocks until
// the conn is closed (coder/websocket closes it when a write ctx ends
// mid-write) and then fails.
type wbGatedConn struct {
	net.Conn
	hold      atomic.Bool
	writes    atomic.Int64
	blocked   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func (g *wbGatedConn) Write(p []byte) (int, error) {
	g.writes.Add(1)
	if !g.hold.Load() {
		return g.Conn.Write(p)
	}
	select {
	case g.blocked <- struct{}{}:
	default:
	}
	<-g.closed
	return 0, net.ErrClosed
}

func (g *wbGatedConn) Close() error {
	g.closeOnce.Do(func() { close(g.closed) })
	return g.Conn.Close()
}

// wbGatedConnect connects through the manager's own transport with every
// dialed socket wrapped in a wbGatedConn, delivered on the returned channel.
func wbGatedConnect(t *testing.T, url string) (*WSManager, <-chan *wbGatedConn) {
	t.Helper()
	m := NewWSManager(url, context.Background(), testErrLogger())
	m.SetPinger(nil)
	conns := make(chan *wbGatedConn, 4)
	var dialer net.Dialer
	m.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		g := &wbGatedConn{Conn: c, blocked: make(chan struct{}, 1), closed: make(chan struct{})}
		conns <- g
		return g, nil
	}
	if err := m.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		_ = m.Close()
		m.Wait()
	})
	return m, conns
}

func wbExpectBlockedWrite(t *testing.T, g *wbGatedConn) {
	t.Helper()
	select {
	case <-g.blocked:
	default:
		t.Fatal("write never reached the socket")
	}
}

func TestWriteLockWaitHonoursCtx(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m := wbConnect(t, srv.url)
	conn := m.getConn()

	if err := conn.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	for name, write := range map[string]func(context.Context) error{
		"WriteJSONContext": func(ctx context.Context) error { return conn.WriteJSONContext(ctx, map[string]any{"blocked": true}) },
		"WriteText":        func(ctx context.Context) error { return conn.WriteText(ctx, []byte("blocked")) },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		err := write(ctx)
		cancel()
		if !errors.Is(err, ErrWriteLockWait) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: err = %v, want ErrWriteLockWait wrapping DeadlineExceeded", name, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("%s: lock wait took %v", name, d)
		}
	}
	wbAssertUp(t, m, conn)

	conn.unlockWrite()
	if err := m.SendRequest(map[string]any{"after": true}); err != nil {
		t.Fatalf("SendRequest after unlock: %v", err)
	}
	wbWaitFor(t, func() bool { return len(srv.received()) > 0 }, "message after unlock")
	if got := srv.received(); strings.TrimSpace(got[0]) != `{"after":true}` {
		t.Fatalf("server got %q first, want the message sent after unlock", got)
	}
	wbAssertUp(t, m, conn)
}

func TestWriteJSONContextBoundedByCtxAndConnCtx(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m := wbConnect(t, srv.url)
	conn := m.getConn()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := conn.WriteJSONContext(ctx, map[string]any{"ok": 1}); err != nil {
		t.Fatalf("WriteJSONContext: %v", err)
	}
	wbWaitFor(t, func() bool { return len(srv.received()) == 1 }, "delivered message")

	// No deadline of its own: the wait still ends with the connection.
	if err := conn.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	defer conn.unlockWrite()
	errc := make(chan error, 1)
	go func() { errc <- conn.WriteJSONContext(context.Background(), map[string]any{"x": 1}) }()
	select {
	case err := <-errc:
		t.Fatalf("WriteJSONContext returned while the lock was held: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, ErrWriteLockWait) || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want ErrWriteLockWait wrapping Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WriteJSONContext ignored the connection ctx")
	}
}

func TestSetWriteTimeoutValidationAndEffect(t *testing.T) {
	// Shorter than the 10s a request is typically given for its answer, so a
	// write that cannot start in time fails with nothing written instead of
	// reaching the wire after the caller gave up.
	if DefaultWriteTimeout != 5*time.Second {
		t.Fatalf("DefaultWriteTimeout = %v, want 5s", DefaultWriteTimeout)
	}
	idle := NewWSManager("wss://example.com/ws", context.Background(), testErrLogger())
	if got := idle.WriteTimeout(); got != DefaultWriteTimeout {
		t.Fatalf("default WriteTimeout = %v", got)
	}
	for _, d := range []time.Duration{0, -time.Second} {
		if err := idle.SetWriteTimeout(d); err == nil || !strings.Contains(err.Error(), "invalid write timeout") {
			t.Fatalf("SetWriteTimeout(%v) err = %v, want invalid write timeout", d, err)
		}
	}
	if got := idle.WriteTimeout(); got != DefaultWriteTimeout {
		t.Fatalf("rejected SetWriteTimeout changed the value to %v", got)
	}

	srv := newWBServer(t, true, nil)

	early := NewWSManager(srv.url, context.Background(), testErrLogger())
	early.SetPinger(nil)
	if err := early.SetWriteTimeout(3 * time.Second); err != nil {
		t.Fatalf("SetWriteTimeout: %v", err)
	}
	if err := early.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		_ = early.Close()
		early.Wait()
	})
	if got := early.getConn().writeTimeoutValue(); got != 3*time.Second {
		t.Fatalf("new connection write timeout = %v, want 3s", got)
	}

	// Live connection: a SendRequest stuck behind the write lock gives up
	// after the new timeout without tearing the connection down.
	m := wbConnect(t, srv.url)
	conn := m.getConn()
	if got := conn.writeTimeoutValue(); got != DefaultWriteTimeout {
		t.Fatalf("write timeout = %v, want default", got)
	}
	if err := m.SetWriteTimeout(80 * time.Millisecond); err != nil {
		t.Fatalf("SetWriteTimeout: %v", err)
	}
	if got := conn.writeTimeoutValue(); got != 80*time.Millisecond {
		t.Fatalf("live connection write timeout = %v, want 80ms", got)
	}
	if err := conn.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	start := time.Now()
	err := m.SendRequest(map[string]any{"x": 1})
	elapsed := time.Since(start)
	conn.unlockWrite()
	if !errors.Is(err, ErrWriteLockWait) {
		t.Fatalf("SendRequest err = %v, want ErrWriteLockWait", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("SendRequest waited %v for the lock", elapsed)
	}
	wbAssertUp(t, m, conn)
}

func TestActualWriteTimeoutTearsDown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(m *WSManager) error
	}{
		{"SendRequest", func(m *WSManager) error {
			if err := m.SetWriteTimeout(200 * time.Millisecond); err != nil {
				t.Fatalf("SetWriteTimeout: %v", err)
			}
			return m.SendRequest(map[string]any{"x": 1})
		}},
		{"WriteJSONContext", func(m *WSManager) error {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			return m.getConn().WriteJSONContext(ctx, map[string]any{"x": 1})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWBServer(t, true, nil)
			m, conns := wbGatedConnect(t, srv.url)
			g := <-conns
			g.hold.Store(true)
			err := tc.write(m)
			if err == nil || errors.Is(err, ErrWriteLockWait) || errors.Is(err, ErrMarshal) {
				t.Fatalf("err = %v, want a failure of the started write", err)
			}
			wbExpectBlockedWrite(t, g)
			wbExpectDisconnect(t, m)
		})
	}
}

func wbFrame(i int) string {
	return fmt.Sprintf(`{"seq":%d,"pad":%q}`, i, strings.Repeat(string(rune('a'+i%26)), 1+i*37))
}

func TestReadBackpressureTrackedAndLossless(t *testing.T) {
	const total = 20
	srv := newWBServer(t, true, func(ctx context.Context, c *websocket.Conn) {
		for i := 0; i < total; i++ {
			if c.Write(ctx, websocket.MessageText, []byte(wbFrame(i))) != nil {
				return
			}
		}
	})
	m := wbConnect(t, srv.url, 3)
	conn := m.getConn()

	wbWaitFor(t, conn.ReadBackpressured, "reader backpressure")
	if conn.ReadBackpressureSince().IsZero() || conn.ReadBlockedDeliveries() == 0 {
		t.Fatalf("since=%v blocked deliveries=%d while backpressured", conn.ReadBackpressureSince(), conn.ReadBlockedDeliveries())
	}
	if len(m.DataCh) != cap(m.DataCh) {
		t.Fatalf("DataCh len = %d, want full (%d)", len(m.DataCh), cap(m.DataCh))
	}

	frames := make([]ReceivedFrame, 0, total)
	for i := 0; i < total; i++ {
		select {
		case f := <-m.DataCh:
			if string(f.Data) != wbFrame(i) {
				t.Fatalf("frame %d = %.40q, want %.40q", i, f.Data, wbFrame(i))
			}
			frames = append(frames, f)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out at frame %d", i)
		}
	}
	wbWaitFor(t, func() bool { return !conn.ReadBackpressured() }, "backpressure cleared")
	if !conn.ReadBackpressureSince().IsZero() {
		t.Fatal("ReadBackpressureSince not reset after the drain")
	}
	// ReceivedFrame.Data is a private copy: frames delivered before the reader
	// reused its pooled buffer are still intact.
	for i, f := range frames {
		if string(f.Data) != wbFrame(i) {
			t.Fatalf("frame %d changed after delivery", i)
		}
	}
	wbAssertUp(t, m, conn)
}

func TestMinWriteBudgetAfterLockWait(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m, conns := wbGatedConnect(t, srv.url)
	g := <-conns
	conn := m.getConn()

	// Hold the lock for held, then release it to a write with a 300ms budget.
	write := func(held time.Duration) error {
		if err := conn.lockWrite(context.Background()); err != nil {
			t.Fatalf("lockWrite: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		errc := make(chan error, 1)
		go func() { errc <- conn.WriteJSONContext(ctx, map[string]any{"held": held.String()}) }()
		time.Sleep(held)
		conn.unlockWrite()
		select {
		case err := <-errc:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("WriteJSONContext did not return")
			return nil
		}
	}

	// ~50ms left once the lock is free: below minWriteBudget, not started.
	before := g.writes.Load()
	if err := write(250 * time.Millisecond); !errors.Is(err, ErrWriteLockWait) {
		t.Fatalf("err = %v, want ErrWriteLockWait", err)
	}
	if n := g.writes.Load() - before; n != 0 {
		t.Fatalf("%d socket writes for a write that must not start", n)
	}
	wbAssertUp(t, m, conn)

	// ~250ms left: the write goes out.
	if err := write(50 * time.Millisecond); err != nil {
		t.Fatalf("write with enough budget left: %v", err)
	}
	wbWaitFor(t, func() bool { return len(srv.received()) == 1 }, "delivered message")
	wbAssertUp(t, m, conn)
}

func TestMarshalErrorDoesNotTearDown(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m, conns := wbGatedConnect(t, srv.url)
	g := <-conns
	conn := m.getConn()
	before := g.writes.Load()

	bad := map[string]any{"ch": make(chan int)}
	for name, write := range map[string]func() error{
		"SendRequest":      func() error { return m.SendRequest(bad) },
		"WriteJSONContext": func() error { return conn.WriteJSONContext(context.Background(), bad) },
		"writeJSONWithCtx": func() error { return conn.writeJSONWithCtx(context.Background(), bad) },
	} {
		if err := write(); !errors.Is(err, ErrMarshal) {
			t.Fatalf("%s: err = %v, want ErrMarshal", name, err)
		}
	}
	if n := g.writes.Load() - before; n != 0 {
		t.Fatalf("%d socket writes for unencodable values", n)
	}
	wbAssertUp(t, m, conn)
	if err := m.SendRequest(map[string]any{"ok": true}); err != nil {
		t.Fatalf("SendRequest after marshal errors: %v", err)
	}
	wbWaitFor(t, func() bool { return len(srv.received()) == 1 }, "message after marshal errors")
}

func TestWriteJSONWireFormatMatchesWsjson(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m := wbConnect(t, srv.url)
	v := map[string]any{"html": "<a&b>", "n": 1.5, "s": []int{1, 2}}
	if err := m.SendRequest(v); err != nil {
		t.Fatalf("SendRequest: %v", err)
	}
	wbWaitFor(t, func() bool { return len(srv.received()) == 1 }, "SendRequest frame")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ref, _, err := websocket.Dial(ctx, srv.url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ref.CloseNow()
	if err := wsjson.Write(ctx, ref, v); err != nil {
		t.Fatalf("wsjson.Write: %v", err)
	}
	wbWaitFor(t, func() bool { return len(srv.received()) == 2 }, "wsjson frame")

	got := srv.received()
	if got[0] != got[1] {
		t.Fatalf("SendRequest frame %q, wsjson.Write frame %q", got[0], got[1])
	}
	if !strings.HasSuffix(got[0], "\n") {
		t.Fatalf("frame %q lacks json.Encoder's trailing newline", got[0])
	}
}

// TestStaleSendRequestWriteErrorReturnsErrConnectionReplaced: a write that
// started on gen 1 fails for real when gen 1 is closed; the test hook holds
// SendRequest until gen 2 is up, so it reports ErrConnectionReplaced and
// leaves gen 2 alone.
func TestStaleSendRequestWriteErrorReturnsErrConnectionReplaced(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m, conns := wbGatedConnect(t, srv.url)
	old := <-conns

	parked := make(chan struct{})
	resume := make(chan struct{})
	sendRequestErrHook = func() {
		close(parked)
		<-resume
	}
	t.Cleanup(func() { sendRequestErrHook = nil })

	old.hold.Store(true)
	errc := make(chan error, 1)
	go func() { errc <- m.SendRequest(map[string]any{"stale": true}) }()
	select {
	case <-old.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("write never reached the socket")
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-m.DisconnectSig:
	case <-time.After(5 * time.Second):
		t.Fatal("Close emitted no disconnect event")
	}
	select {
	case <-parked:
	case <-time.After(5 * time.Second):
		t.Fatal("stale write did not fail")
	}
	if err := m.Connect(); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	newConn := m.getConn()
	close(resume)

	select {
	case err := <-errc:
		if !errors.Is(err, ErrConnectionReplaced) {
			t.Fatalf("err = %v, want ErrConnectionReplaced", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendRequest did not return")
	}
	wbAssertUp(t, m, newConn)
	if err := m.SendRequest(map[string]any{"ok": true}); err != nil {
		t.Fatalf("SendRequest on the new connection: %v", err)
	}
}

// TestStaleLockWaitOnReplacedConnectionStaysNotSent: a request that only
// waited for the write lock of a connection replaced meanwhile wrote nothing,
// so its error keeps ErrWriteLockWait (a definite non-send) next to
// ErrConnectionReplaced, and the new generation is left alone.
func TestStaleLockWaitOnReplacedConnectionStaysNotSent(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m := wbConnect(t, srv.url)
	old := m.getConn()
	if err := old.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	defer old.unlockWrite()

	parked := make(chan struct{})
	resume := make(chan struct{})
	sendRequestErrHook = func() {
		close(parked)
		<-resume
	}
	t.Cleanup(func() { sendRequestErrHook = nil })

	errc := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		done, err := m.SendRequestContext(ctx, map[string]any{"stale": true})
		if done != nil {
			err = errors.Join(err, errors.New("done channel returned for a failed write"))
		}
		errc <- err
	}()
	select {
	case <-parked:
	case <-time.After(5 * time.Second):
		t.Fatal("lock wait did not fail")
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	<-m.DisconnectSig
	if err := m.Connect(); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	newConn := m.getConn()
	close(resume)

	select {
	case err := <-errc:
		if !errors.Is(err, ErrWriteLockWait) || !errors.Is(err, ErrConnectionReplaced) {
			t.Fatalf("err = %v, want ErrWriteLockWait and ErrConnectionReplaced", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendRequestContext did not return")
	}
	wbAssertUp(t, m, newConn)
}

// TestDefaultPingerHeldWriteLockOnErrorAtBudget documents a behaviour
// change: a DefaultPinger ping that cannot get the write lock fails at its
// attempt budget (ErrWriteLockWait -> onError) instead of waiting for it.
func TestDefaultPingerHeldWriteLockOnErrorAtBudget(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m := wbConnect(t, srv.url)
	conn := m.getConn()
	if err := conn.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	defer conn.unlockWrite()

	p := newTestDefaultPinger(time.Hour, 0, 200*time.Millisecond)
	var onErr atomic.Int32
	start := time.Now()
	ok := p.heartbeat(context.Background(), make(chan struct{}), make(chan struct{}, 1), conn, testErrLogger(),
		func(string) string { return "ping_1" }, func() { onErr.Add(1) }, 0, 200*time.Millisecond)
	elapsed := time.Since(start)
	if ok || onErr.Load() != 1 {
		t.Fatalf("heartbeat ok=%v onError=%d, want false and 1", ok, onErr.Load())
	}
	if elapsed < 150*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("heartbeat failed after %v, want about the 200ms attempt budget", elapsed)
	}
}

func TestWriteLockMisuseAndZeroValues(t *testing.T) {
	var nilConn *WSConnection
	if nilConn.ReadBackpressured() || !nilConn.ReadBackpressureSince().IsZero() || nilConn.ReadBlockedDeliveries() != 0 {
		t.Fatal("nil WSConnection accessors are not zero")
	}
	var m WSManager
	if got := m.WriteTimeout(); got != DefaultWriteTimeout {
		t.Fatalf("zero-value WriteTimeout = %v, want %v", got, DefaultWriteTimeout)
	}

	c := &WSConnection{}
	mustPanic := func(what string) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic", what)
			}
		}()
		c.unlockWrite()
	}
	mustPanic("release before any lock")
	if err := c.lockWrite(context.Background()); err != nil {
		t.Fatalf("lockWrite: %v", err)
	}
	c.unlockWrite()
	mustPanic("double release")
}
