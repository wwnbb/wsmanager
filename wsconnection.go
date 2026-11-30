package wsmanager

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/wwnbb/wsmanager/states"
)

// pingerStopTimeout bounds Pinger.Stop during teardown. A Stop that exceeds it
// is logged once and teardown proceeds; the leaked Stop goroutine is unblocked
// whenever the pinger implementation eventually returns.
const pingerStopTimeout = 5 * time.Second

// closeHandshakeTimeout bounds the WebSocket close handshake during teardown.
// A peer that never answers the close frame forces a CloseNow fallback so
// Close/failConnection cannot block indefinitely on a mute peer.
const closeHandshakeTimeout = 5 * time.Second

// DefaultWriteTimeout bounds WriteJSON and SendRequest (write-lock wait plus
// write) unless SetWriteTimeout overrides it. It is shorter than the 10s a
// caller typically allows a request to take an answer: a write that cannot
// start within it fails with ErrWriteLockWait, nothing written, instead of
// reaching the wire after the caller gave up.
const DefaultWriteTimeout = 5 * time.Second

// ErrWriteLockWait wraps why a write was not started: the write lock was not
// acquired in time, or too little of the deadline was left once it was.
// Nothing was written and the connection was not touched.
var ErrWriteLockWait = errors.New("websocket write lock not acquired")

// ErrMarshal wraps a JSON encoding error: nothing was written and the
// connection was not touched.
var ErrMarshal = errors.New("websocket message marshal failed")

// minWriteBudget is the deadline that must remain once the write lock is
// held, capped at half the budget seen on entry so short budgets still work.
// A deadline hit mid-write closes the connection, so such a write is not
// started.
const minWriteBudget = 100 * time.Millisecond

type WSConnection struct {
	conn *websocket.Conn

	ctx    context.Context
	cancel context.CancelFunc

	// done is closed when the connection goes down, before its ctx ends. It
	// identifies the connection generation: a waiter that took it with a
	// request written on this connection learns at once when that connection
	// can no longer deliver the answer.
	done     chan struct{}
	doneOnce sync.Once

	// writeSem is a 1-slot write lock whose waiters can give up on ctx.
	writeOnce    sync.Once
	writeSem     chan struct{}
	writeTimeout atomic.Int64 // ns; 0 means DefaultWriteTimeout
	// onWriteError tears the generation down after a failed WriteJSONContext
	// write; set by Connect.
	onWriteError func(error)

	// id uniquely identifies this connection instance for stale-teardown guards.
	id uint64
	// pinger is snapshotted at connect time so teardown stops the correct instance.
	pinger Pinger

	readBlockedSince      atomic.Int64 // UnixNano; 0 while the reader is not blocked on DataCh
	readBlockedDeliveries atomic.Uint64
}

// ReceivedFrame is one complete WebSocket message. ReceivedAt is captured
// immediately after the message reader reaches EOF and before delivery.
type ReceivedFrame struct {
	Type       websocket.MessageType
	Data       []byte
	ReceivedAt time.Time
}

// Done returns a channel closed when the connection goes down, or nil when it
// was never created. A request written on the connection can no longer be
// answered after this closes; whether the peer received it is unknown.
func (c *WSConnection) Done() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.done
}

func (c *WSConnection) closeDone() {
	if c == nil {
		return
	}
	c.doneOnce.Do(func() {
		if c.done != nil {
			close(c.done)
		}
	})
}

// WriteJSON writes v as one JSON text frame, byte-identical to wsjson.Write
// (trailing newline included). The write timeout (SetWriteTimeout) and the
// connection ctx bound the write-lock wait and the write; v is encoded before
// either starts.
func (c *WSConnection) WriteJSON(v any) error {
	f, err := marshalJSON(v)
	if err != nil {
		return err
	}
	defer f.release()
	ctx, cancel := context.WithTimeout(c.baseCtx(), c.writeTimeoutValue())
	defer cancel()
	return c.writeMessage(ctx, f.bytes())
}

// WriteJSONContext writes v like WriteJSON; ctx and the connection ctx bound
// the write-lock wait and the write. ErrMarshal and ErrWriteLockWait mean
// nothing was written and the connection is left alone. Any other error
// means the write started and failed: an I/O error or a deadline hit
// mid-write leaves the socket closed by coder/websocket, its internal
// lock-wait expiry does not; the generation is torn down either way.
func (c *WSConnection) WriteJSONContext(ctx context.Context, v any) error {
	f, err := marshalJSON(v)
	if err != nil {
		return err
	}
	defer f.release()
	ctx, cancel := c.withConnCtx(ctx)
	defer cancel()
	err = c.writeMessage(ctx, f.bytes())
	if err != nil && !errors.Is(err, ErrWriteLockWait) && c.onWriteError != nil && c.baseCtx().Err() == nil {
		c.onWriteError(err)
	}
	return err
}

// WriteText writes data verbatim as one text frame, for protocols whose
// heartbeat is not JSON, such as the bare "ping" string of OKX. ctx and the
// connection ctx bound the write-lock wait; ctx bounds the write.
func (c *WSConnection) WriteText(ctx context.Context, data []byte) error {
	lockCtx, cancel := c.withConnCtx(ctx)
	defer cancel()
	if err := c.lockWrite(lockCtx); err != nil {
		return err
	}
	defer c.unlockWrite()
	return c.conn.Write(ctx, websocket.MessageText, data)
}

// writeJSONWithCtx is the DefaultPinger entry point: ctx is the per-attempt
// budget for the lock wait and the write. Failures go to the caller only;
// DefaultPinger reports them through onError.
func (c *WSConnection) writeJSONWithCtx(ctx context.Context, v any) error {
	f, err := marshalJSON(v)
	if err != nil {
		return err
	}
	defer f.release()
	return c.writeMessage(ctx, f.bytes())
}

func (c *WSConnection) writeMessage(ctx context.Context, b []byte) error {
	if err := c.lockWrite(ctx); err != nil {
		return err
	}
	defer c.unlockWrite()
	return c.conn.Write(ctx, websocket.MessageText, b)
}

const (
	// initialJSONBufferSize holds a Bybit or Binance order request without
	// growing; a larger frame grows the buffer as it encodes.
	initialJSONBufferSize = 512
	// maxPooledJSONBuffer caps the capacity of a buffer returned to
	// jsonBufPool: a frame that grew past it is left to the GC so one large
	// message cannot pin memory for the life of the process.
	maxPooledJSONBuffer = 64 << 10
)

// jsonBufferPool recycles the buffers frames are encoded into. Every
// WriteJSON, WriteJSONContext and pinger ping encodes into one of them.
type jsonBufferPool struct {
	pool sync.Pool
}

var jsonBufPool = &jsonBufferPool{}

// jsonV1Options is the option set json.NewEncoder holds internally, shared
// read-only: a package-level slice keeps MarshalWrite from allocating one per
// encode.
var jsonV1Options = []jsonv2.Options{json.DefaultOptionsV1()}

func (p *jsonBufferPool) get() *bytes.Buffer {
	if b, ok := p.pool.Get().(*bytes.Buffer); ok {
		return b
	}
	return bytes.NewBuffer(make([]byte, 0, initialJSONBufferSize))
}

// put returns b to the pool, reporting whether the pool took it: a buffer
// grown past maxPooledJSONBuffer is dropped instead.
func (p *jsonBufferPool) put(b *bytes.Buffer) bool {
	if b.Cap() > maxPooledJSONBuffer {
		return false
	}
	b.Reset()
	p.pool.Put(b)
	return true
}

// jsonFrame is one encoded frame living in a pooled buffer. Release it once
// the bytes reached the socket: coder/websocket consumes the payload before
// conn.Write returns, so the buffer is free to be reused then.
type jsonFrame struct {
	buf *bytes.Buffer
}

func (f jsonFrame) bytes() []byte { return f.buf.Bytes() }

func (f jsonFrame) release() {
	if f.buf != nil {
		jsonBufPool.put(f.buf)
	}
}

// marshalJSON encodes v into a pooled buffer with the bytes json.Encoder.Encode
// (and so wsjson.Write) produces: HTML and U+2028/U+2029 escaping, sorted map
// keys, MarshalJSON/MarshalText methods, nil slices and maps as null, and the
// trailing newline. encoding/json v1 is encoding/json/v2 plus
// json.DefaultOptionsV1, so the frames are identical and a write allocates no
// buffer. The caller must release the frame once the write is done.
// The identity is to the Go 1.27 encoding/json (jsonv2 experiment on by default).
func marshalJSON(v any) (jsonFrame, error) {
	buf := jsonBufPool.get()
	if err := jsonv2.MarshalWrite(buf, v, jsonV1Options...); err != nil {
		jsonBufPool.put(buf)
		return jsonFrame{}, fmt.Errorf("%w: %w", ErrMarshal, err)
	}
	// MarshalWrite leaves the newline off; json.Encoder appends it.
	buf.WriteByte('\n')
	return jsonFrame{buf: buf}, nil
}

func (c *WSConnection) lockWrite(ctx context.Context) error {
	c.writeOnce.Do(func() { c.writeSem = make(chan struct{}, 1) })
	deadline, hasDeadline := ctx.Deadline()
	need := minWriteBudget
	if hasDeadline {
		need = min(need, time.Until(deadline)/2)
	}
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrWriteLockWait, ctx.Err())
	}
	// coder/websocket closes the connection when the write ctx ends during a
	// write, so a ctx that expired, or nearly did, while we were acquiring must
	// not reach it.
	if err := ctx.Err(); err != nil {
		c.unlockWrite()
		return fmt.Errorf("%w: %w", ErrWriteLockWait, err)
	}
	if hasDeadline && time.Until(deadline) < need {
		c.unlockWrite()
		return fmt.Errorf("%w: %w: under %v left", ErrWriteLockWait, context.DeadlineExceeded, need)
	}
	return nil
}

func (c *WSConnection) unlockWrite() {
	select {
	case <-c.writeSem:
	default:
		panic("wsmanager: write lock released while not held")
	}
}

func (c *WSConnection) baseCtx() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// withConnCtx derives a ctx that also ends with the connection ctx.
func (c *WSConnection) withConnCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if c.ctx == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(c.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (c *WSConnection) writeTimeoutValue() time.Duration {
	if d := time.Duration(c.writeTimeout.Load()); d > 0 {
		return d
	}
	return DefaultWriteTimeout
}

// ReadBackpressured reports whether the reader is blocked delivering a frame
// to a full DataCh. Meanwhile no further frames are read, so
// Pinger.HandleMessage cannot see replies.
func (c *WSConnection) ReadBackpressured() bool {
	return c != nil && c.readBlockedSince.Load() != 0
}

// ReadBackpressureSince returns when the current blocked delivery to DataCh
// started, or the zero Time when the reader is not blocked.
func (c *WSConnection) ReadBackpressureSince() time.Time {
	if c == nil {
		return time.Time{}
	}
	if ns := c.readBlockedSince.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

// ReadBlockedDeliveries counts frames whose delivery to a full DataCh had to
// block on this connection; a change across an interval means the reader
// stalled in it.
func (c *WSConnection) ReadBlockedDeliveries() uint64 {
	if c == nil {
		return 0
	}
	return c.readBlockedDeliveries.Load()
}

func (m *WSManager) GetConnState() states.ConnectionState {
	return states.ConnectionState(atomic.LoadInt32((*int32)(&m.connState)))
}

// closeDetachedConn tears down a connection that has already been detached from
// m.conn (or is otherwise unshared). Locks must not be held by the caller.
//
// stopPinger controls whether conn.pinger.Stop is invoked:
//   - true: reader/SendRequest/Close/connect-failure paths (cancel then Stop).
//   - false: pinger-originated onError/panic path. onError is terminal for that
//     Start invocation; calling Stop here would deadlock if Stop waits for Start.
func closeDetachedConn(conn *WSConnection, closeCode websocket.StatusCode, reason string, stopPinger bool) {
	if conn == nil {
		return
	}
	// Fail the requests waiting on this connection first: the answer can no
	// longer arrive, and the caller must learn that before any teardown work
	// that may block.
	conn.closeDone()
	// Cancel first so Stop (when used) may wait for Start to observe ctx done.
	if conn.cancel != nil {
		conn.cancel()
	}
	if stopPinger && conn.pinger != nil {
		// Stop may block; bound it with a watchdog so a hung Stop cannot jam
		// Close/reconnect teardown. No manager logger is reachable here.
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn.pinger.Stop()
		}()
		select {
		case <-done:
		case <-time.After(pingerStopTimeout):
			slog.Default().Error("pinger Stop exceeded watchdog timeout", "timeout", pingerStopTimeout)
		}
	}
	if conn.conn != nil {
		// Close blocks until the peer answers the close handshake; a mute peer
		// would jam teardown forever, so bound it and fall back to CloseNow.
		// No manager logger is reachable here.
		done := make(chan error, 1)
		go func() {
			done <- conn.conn.Close(closeCode, reason)
		}()
		select {
		case err := <-done:
			if err != nil {
				slog.Default().Warn("websocket close handshake failed", "error", err)
			}
		case <-time.After(closeHandshakeTimeout):
			slog.Default().Error("websocket close handshake exceeded watchdog timeout", "timeout", closeHandshakeTimeout)
			_ = conn.conn.CloseNow()
		}
	}
}
