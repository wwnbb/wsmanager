package wsmanager

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	neturl "net/url"
	"sync"
	"sync/atomic"
	"time"

	"log/slog"

	"github.com/coder/websocket"

	"github.com/wwnbb/wsmanager/bpool"
	"github.com/wwnbb/wsmanager/states"
)

// DefaultReadLimit is the default maximum size in bytes of a complete inbound
// WebSocket message (16 MiB).
const DefaultReadLimit int64 = 16 << 20

// ErrConnectionReplaced is returned by SendRequest when its connection snapshot
// was superseded by a newer generation before/while the write completed. The
// newer connection is authoritative and is not torn down.
var ErrConnectionReplaced = errors.New("websocket connection replaced")

// ErrNotConnected is returned by SendRequest when there is no connected socket
// to write on: nothing was written.
var ErrNotConnected = errors.New("websocket not connected")

// sendRequestErrHook, set only by in-package tests, runs after a failed write
// and before SendRequest inspects the current generation.
var sendRequestErrHook func()

// DisconnectEvent is delivered on DisconnectSig to describe why a connection
// tore down. Reason is a short human-readable string; Err is the best-effort
// underlying error (nil for intentional close or when no specific error applies).
type DisconnectEvent struct {
	Reason string
	Err    error
}

type WSManager struct {
	logger atomic.Pointer[slog.Logger]

	parentCtx context.Context
	ctx       context.Context
	ctxCancel context.CancelFunc
	ctxMu     sync.RWMutex // guards ctx / ctxCancel

	connState states.ConnectionState
	conn      *WSConnection
	url       string

	// DataCh preserves frame order for delivered frames and blocks the reader when
	// its buffer is full. Queued frames remain readable after Close. An in-flight
	// frame blocked on send is dropped when the connection context is canceled;
	// callers need not drain DataCh for Wait to return.
	// While the reader is blocked, WSConnection.ReadBackpressured reports true.
	DataCh chan ReceivedFrame

	// DisconnectSig receives one event for every successful transition to
	// Disconnected, including failed Connect attempts and intentional Close.
	// Reconnect by consuming one event and making exactly one Connect call (apply
	// backoff before the call); a failed attempt queues the next event. Do not run
	// an inner retry loop without consuming this channel, because its queued
	// "connect failed" event can become stale after a later successful connection.
	// On shutdown, cancel the parent context or stop the loop before calling Close.
	DisconnectSig chan DisconnectEvent
	disconnectWg  sync.WaitGroup

	requestIds map[string]int
	reqIDMu    sync.Mutex
	connMu     sync.RWMutex
	connectMu  sync.Mutex
	cfgMu      sync.RWMutex
	readLimit  int64 // complete inbound message limit; guarded by cfgMu

	writeTimeout time.Duration // guarded by cfgMu

	nextConnID atomic.Uint64

	// httpClient/transport are built once in NewWSManager and reused across
	// Connect calls so failed-dial retries cannot accumulate idle connections;
	// transport stays directly accessible for CloseIdleConnections in Close.
	httpClient *http.Client
	transport  *http.Transport
	// header is sent with every dial request; guarded by connectMu.
	header http.Header
	// compressionMode is offered on every dial request; guarded by connectMu.
	// The zero value (websocket.CompressionDisabled) sends no offer.
	compressionMode websocket.CompressionMode

	pinger Pinger
}

// Wait blocks until the current connection's reader and pinger have stopped.
// Queued DataCh frames remain readable; draining is not required for Wait to return.
func (m *WSManager) Wait() {
	// Serialize with an in-flight Connect so its disconnectWg.Add is registered
	// before the counter is observed. Acquire/release only: refreshContext
	// waits on disconnectWg directly and must not hold connectMu (deadlock).
	m.connectMu.Lock() // XXX: !Important
	m.connectMu.Unlock()
	m.disconnectWg.Wait()
}

func (m *WSManager) getConn() *WSConnection {
	m.connMu.RLock()
	defer m.connMu.RUnlock()
	return m.conn
}

func (m *WSManager) setConn(conn *WSConnection) {
	m.connMu.Lock()
	defer m.connMu.Unlock()
	if conn != nil {
		conn.id = m.nextConnID.Add(1)
	}
	m.conn = conn
}

func (m *WSManager) isCurrentConn(conn *WSConnection) bool {
	if conn == nil {
		return false
	}
	m.connMu.RLock()
	defer m.connMu.RUnlock()
	return m.conn != nil && m.conn.id == conn.id
}

func (m *WSManager) closeConn(closeCode websocket.StatusCode, reason string) {
	m.connMu.Lock()
	conn := m.conn
	m.conn = nil
	m.connMu.Unlock()

	closeDetachedConn(conn, closeCode, reason, true)
}

// closeConnIfCurrent detaches and closes conn only when it is still the active connection.
func (m *WSManager) closeConnIfCurrent(conn *WSConnection, closeCode websocket.StatusCode, reason string) bool {
	if conn == nil {
		return false
	}
	m.connMu.Lock()
	if m.conn == nil || m.conn.id != conn.id {
		m.connMu.Unlock()
		return false
	}
	current := m.conn
	m.conn = nil
	m.connMu.Unlock()

	closeDetachedConn(current, closeCode, reason, true)
	return true
}

func (m *WSManager) SetPinger(pinger Pinger) {
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()
	m.pinger = pinger
}

func (m *WSManager) getPinger() Pinger {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()
	return m.pinger
}

// SetReadLimit sets the maximum complete inbound WebSocket message size in bytes.
// limit must be positive. The value is stored for future connections and applied
// immediately to the current connection when one exists.
//
// Lock ordering: cfgMu then connMu (never inverted) so Connect cannot install a
// connection with a stale limit while a concurrent SetReadLimit runs.
func (m *WSManager) SetReadLimit(limit int64) error {
	if limit <= 0 {
		return fmt.Errorf("invalid read limit: %d (must be positive)", limit)
	}

	m.cfgMu.Lock()
	m.readLimit = limit
	m.connMu.RLock()
	conn := m.conn
	m.connMu.RUnlock()
	if conn != nil && conn.conn != nil {
		conn.conn.SetReadLimit(limit)
	}
	m.cfgMu.Unlock()
	return nil
}

// applyReadLimitLocked applies the current read limit to conn.
// Caller must hold cfgMu (read or write).
func (m *WSManager) applyReadLimitLocked(conn *WSConnection) {
	if conn == nil || conn.conn == nil {
		return
	}
	conn.conn.SetReadLimit(m.readLimit)
}

// SetWriteTimeout sets the bound on WriteJSON and SendRequest (write-lock wait
// plus write); d must be positive. It applies to the current connection and
// to later ones. A request whose write started and failed tears the
// connection down (SendRequest); one that only waited for the write lock
// returns ErrWriteLockWait and leaves it alone.
func (m *WSManager) SetWriteTimeout(d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("invalid write timeout: %v (must be positive)", d)
	}
	m.cfgMu.Lock()
	m.writeTimeout = d
	m.connMu.RLock()
	conn := m.conn
	m.connMu.RUnlock()
	if conn != nil {
		conn.writeTimeout.Store(int64(d))
	}
	m.cfgMu.Unlock()
	return nil
}

// WriteTimeout returns the current write timeout (DefaultWriteTimeout unless
// SetWriteTimeout changed it).
func (m *WSManager) WriteTimeout() time.Duration {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()
	if m.writeTimeout <= 0 {
		return DefaultWriteTimeout
	}
	return m.writeTimeout
}

func (m *WSManager) GetReqId(topic string) string {
	m.reqIDMu.Lock()
	defer m.reqIDMu.Unlock()

	if n, ok := m.requestIds[topic]; ok {
		id := n + 1
		m.requestIds[topic] = id
		return fmt.Sprintf("%s_%d", topic, id)
	}

	m.requestIds[topic] = 1
	return fmt.Sprintf("%s_%d", topic, 1)
}

/*
 ******************************
* Connection State Transitions *
 ******************************
*/

func changeState(from, to states.ConnectionState, m *WSManager) bool {
	if m == nil {
		return false
	}
	return atomic.CompareAndSwapInt32((*int32)(&m.connState), int32(from), int32(to))
}

func (m *WSManager) SetConnecting() bool {
	m.Logger().Debug("SetConnecting", "from", m.GetConnState(), "to", states.StateConnecting)
	currentState := m.GetConnState()
	switch currentState {
	case states.StateNew, states.StateDisconnected:
		return changeState(currentState, states.StateConnecting, m)
	default:
		return false
	}
}

func (m *WSManager) SetConnected() bool {
	m.Logger().Debug("SetConnected", "from", m.GetConnState(), "to", states.StateConnected)
	return changeState(states.StateConnecting, states.StateConnected, m)
}

func (m *WSManager) setDisconnected(from states.ConnectionState, reason string) bool {
	m.Logger().Debug("SetDisconnected", "from", m.GetConnState(), "to", states.StateDisconnected, "reason", reason)
	if !changeState(from, states.StateDisconnected, m) {
		return false
	}

	m.closeConn(websocket.StatusNormalClosure, reason)
	m.notifyDisconnect(reason, nil)
	return true
}

// failConnection disconnects only when conn is still the active connection and
// the manager is Connected. Stale failures from older connections are ignored.
// Always stops the snapshotted pinger (reader/send paths).
func (m *WSManager) failConnection(conn *WSConnection, reason string, err error) bool {
	return m.failConnectionLocked(conn, reason, true, err)
}

// failConnectionFromPinger is the generation-scoped failure path for callbacks
// originating inside Pinger.Start (onError or a recovered panic).
//
// It transitions state, detaches the connection, cancels conn.ctx, closes the
// websocket, and signals DisconnectSig — but does not call Pinger.Stop.
// onError is the terminal callback for that Start invocation; Start must return
// after invoking it. Calling Stop here would deadlock if Stop waits for Start.
func (m *WSManager) failConnectionFromPinger(conn *WSConnection, reason string, err error) bool {
	return m.failConnectionLocked(conn, reason, false, err)
}

// failConnectionLocked performs generation-aware Connected→Disconnected teardown.
// Manager locks are released before cancel/Close/log/notify.
func (m *WSManager) failConnectionLocked(conn *WSConnection, reason string, stopPinger bool, err error) bool {
	if conn == nil {
		return false
	}

	m.connMu.Lock()
	if m.conn == nil || m.conn.id != conn.id {
		m.connMu.Unlock()
		return false
	}
	if !changeState(states.StateConnected, states.StateDisconnected, m) {
		m.connMu.Unlock()
		return false
	}
	current := m.conn
	m.conn = nil
	m.connMu.Unlock()

	m.Logger().Debug("SetDisconnected", "from", states.StateConnected, "to", states.StateDisconnected, "reason", reason)
	closeDetachedConn(current, websocket.StatusNormalClosure, reason, stopPinger)
	m.notifyDisconnect(reason, err)
	return true
}

func (m *WSManager) SetDisconnectedFromConnected() bool {
	return m.setDisconnected(states.StateConnected, "connection lost")
}

func (m *WSManager) SetDisconnectedFromConnecting() bool {
	return m.setDisconnected(states.StateConnecting, "connect failed")
}

func (m *WSManager) SetConnectingFromDisconnected() bool {
	m.Logger().Debug("SetConnecting", "from", m.GetConnState(), "to", states.StateConnecting)
	return changeState(states.StateDisconnected, states.StateConnecting, m)
}

func (m *WSManager) notifyDisconnect(reason string, err error) {
	select {
	case m.DisconnectSig <- DisconnectEvent{Reason: reason, Err: err}:
	default:
	}
}

// NewWSManager creates a manager. nil logger becomes slog.Default().
// dataChSize is optional; default buffer is 10,000.
func NewWSManager(url string, parentCtx context.Context, logger *slog.Logger, dataChSize ...int) *WSManager {
	ctx, cancel := context.WithCancel(parentCtx)
	chSz := 10_000
	if len(dataChSize) > 0 && dataChSize[0] > 0 {
		chSz = dataChSize[0]
	}
	if logger == nil {
		logger = slog.Default()
	}
	transport := &http.Transport{
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		DisableKeepAlives:     false,
		MaxIdleConnsPerHost:   -1,
	}
	wsm := &WSManager{
		requestIds:    make(map[string]int),
		httpClient:    &http.Client{Transport: transport},
		transport:     transport,
		url:           url,
		connState:     states.StateNew,
		parentCtx:     parentCtx,
		ctx:           ctx,
		ctxCancel:     cancel,
		readLimit:     DefaultReadLimit,
		writeTimeout:  DefaultWriteTimeout,
		DataCh:        make(chan ReceivedFrame, chSz),
		DisconnectSig: make(chan DisconnectEvent, 1),
		pinger:        NewDefaultPinger(),
	}
	wsm.logger.Store(logger)
	return wsm
}

// Logger returns the current logger. Always non-nil.
func (m *WSManager) Logger() *slog.Logger {
	l := m.logger.Load()
	if l == nil {
		return slog.Default()
	}
	return l
}

// SetLogger replaces the logger atomically; nil becomes slog.Default().
// Safe to call concurrently with Connect and the reader/pinger goroutines.
func (m *WSManager) SetLogger(logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	m.logger.Store(logger)
}

func (m *WSManager) managerCtx() context.Context {
	m.ctxMu.RLock()
	defer m.ctxMu.RUnlock()
	return m.ctx
}

func (m *WSManager) cancelManagerCtx() {
	m.ctxMu.RLock()
	cancel := m.ctxCancel
	m.ctxMu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func (m *WSManager) refreshContext() error {
	m.disconnectWg.Wait()

	m.ctxMu.Lock()
	defer m.ctxMu.Unlock()

	select {
	case <-m.parentCtx.Done():
		return fmt.Errorf("parent context done:  %w", m.parentCtx.Err())
	default:
	}

	select {
	case <-m.ctx.Done():
		m.ctx, m.ctxCancel = context.WithCancel(m.parentCtx)
	default:
	}
	return nil
}

// SetURL replaces the connection URL while the manager is not connected.
// It is legal only from StateNew or StateDisconnected — the same states from
// which Connect is allowed — and returns an error in any other state without
// changing anything. The URL is validated up front (parse, ws/wss scheme,
// non-empty host) so a bad URL fails here instead of inside Connect's dial.
//
// SetURL changes nothing but the URL: the connection state, manager context,
// DataCh, DisconnectSig, and requestIds are untouched and no disconnect event
// is emitted. It remains valid after Close; the next Connect refreshes the
// manager context itself.
//
// Lock ordering: connectMu only — the same mutex Connect and Close hold — so
// SetURL cannot interleave with an in-flight Connect, and the write is
// visible to Connect's reads of m.url under the same lock.
func (m *WSManager) SetURL(url string) error {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()

	current := m.GetConnState()
	if current != states.StateNew && current != states.StateDisconnected {
		return fmt.Errorf("SetURL requires state New or Disconnected, current: %s", current)
	}

	u, err := neturl.Parse(url)
	if err != nil {
		return fmt.Errorf("invalid websocket URL: %w", err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return fmt.Errorf("invalid websocket URL scheme %q: must be ws or wss", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("invalid websocket URL %q: missing host", url)
	}

	m.url = url
	return nil
}

// URL returns the current connection URL. It takes connectMu, so it blocks
// while a concurrent Connect/Close/SetURL runs; intended for logging and tests.
func (m *WSManager) URL() string {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	return m.url
}

// SetHeader sets the HTTP headers sent with every later dial request, such
// as Gate's X-Gate-Size-Decimal. A nil header sends none.
func (m *WSManager) SetHeader(header http.Header) {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	m.header = header.Clone()
}

// SetDialContext sets how later dials open the TCP connection, such as to
// one chosen address of the host. TLS still verifies the URL's host name.
func (m *WSManager) SetDialContext(dial func(ctx context.Context, network, addr string) (net.Conn, error)) {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	m.transport.DialContext = dial
}

// SetCompression sets the permessage-deflate mode offered by every later dial,
// such as websocket.CompressionNoContextTakeover for exchanges that require
// compressed WebSocket handshakes (XT).
//
// Like SetHeader it is legal in any state and takes connectMu: a connected
// socket keeps the mode it negotiated, and the new value applies from the next
// dial on, including reconnects. websocket.CompressionDisabled (the default)
// leaves the handshake untouched and offers no Sec-WebSocket-Extensions.
func (m *WSManager) SetCompression(mode websocket.CompressionMode) {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	m.compressionMode = mode
}

func (m *WSManager) Connect() error {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()

	currentState := m.GetConnState()
	var transitionOk bool

	switch currentState {
	case states.StateNew:
		transitionOk = m.SetConnecting()
	case states.StateDisconnected:
		transitionOk = m.SetConnecting()
	default:
		return fmt.Errorf("state transition failed from %s to %s", currentState, states.StateConnecting)
	}
	if !transitionOk {
		return fmt.Errorf("state transition failed from %s to %s", currentState, states.StateConnecting)
	}

	err := m.refreshContext()
	if err != nil {
		m.SetDisconnectedFromConnecting()
		return fmt.Errorf("failed to refresh context: %w", err)
	}

	// Stable snapshot for dial + conn lifetime (ctxMu-protected).
	mgrCtx := m.managerCtx()

	m.Logger().Info("Connecting to websocket", "url", m.url)

	existing := m.getConn()
	if existing != nil {
		m.closeConn(websocket.StatusNormalClosure, "replacing connection")
	}

	dialCtx, dialCancel := context.WithTimeout(mgrCtx, 15*time.Second)
	defer dialCancel()

	opts := &websocket.DialOptions{HTTPClient: m.httpClient, HTTPHeader: m.header}
	if m.compressionMode != websocket.CompressionDisabled {
		opts.CompressionMode = m.compressionMode
	}

	wsConn, _, err := websocket.Dial(dialCtx, m.url, opts)
	if err != nil {
		m.SetDisconnectedFromConnecting()
		return fmt.Errorf("websocket dial failed: %w", err)
	}

	if err := mgrCtx.Err(); err != nil {
		// Connection is not published yet; skip the close-handshake (peer may be
		// slow or unresponsive) and tear down the socket immediately.
		_ = wsConn.CloseNow()
		m.SetDisconnectedFromConnecting()
		return fmt.Errorf("connect canceled during dial: %w", err)
	}

	connCtx, cancel := context.WithCancel(mgrCtx)
	pinger := m.getPinger()

	conn := &WSConnection{
		conn:   wsConn,
		ctx:    connCtx,
		cancel: cancel,
		done:   make(chan struct{}),
		pinger: pinger,
	}
	conn.onWriteError = func(err error) {
		// The caller gets err back and logs it (SendRequest does); the
		// disconnect event carries it too, so this is not logged again.
		m.Logger().Debug("websocket write failed, dropping connection", "error", err)
		// No Pinger.Stop: the write may come from the pinger goroutine, where a
		// Stop that waits for Start would stall; cancelling ctx ends Start.
		m.failConnectionLocked(conn, "connection lost", false, err)
	}
	m.setConn(conn)
	// Apply limits under cfgMu so a concurrent SetReadLimit/SetWriteTimeout
	// cannot race to a stale value.
	m.cfgMu.RLock()
	m.applyReadLimitLocked(conn)
	conn.writeTimeout.Store(int64(m.writeTimeout))
	m.cfgMu.RUnlock()

	// Register workers once before Connected is visible; never Add after Start.
	workers := 1
	if pinger != nil {
		workers++
	}
	m.disconnectWg.Add(workers)

	if !m.SetConnected() {
		m.disconnectWg.Add(-workers)
		state := m.GetConnState()
		// Roll back Connecting and drop this attempt without touching a newer conn.
		if !m.SetDisconnectedFromConnecting() {
			m.closeConnIfCurrent(conn, websocket.StatusInternalError, "connect failed")
		}
		return fmt.Errorf("state transition failed from %s to %s", state, states.StateConnected)
	}

	go func() {
		defer m.disconnectWg.Done()
		m.readMessages(conn)
	}()

	if pinger != nil {
		logger := m.Logger()
		go func() {
			defer m.disconnectWg.Done()
			defer func() {
				if r := recover(); r != nil {
					m.Logger().Error("recovered from panic in Pinger.Start", "panic", r)
					// Same no-Stop path as onError: Start is unwinding through recover.
					m.failConnectionFromPinger(conn, "connection lost", nil)
				}
			}()
			// onError is terminal for this Start: do not Stop from that path.
			onError := func() {
				m.failConnectionFromPinger(conn, "connection lost", nil)
			}
			pinger.Start(conn.ctx, conn, logger, m.GetReqId, onError)
			// Start returned without onError: exit-failConnection safety net.
			// Idempotent no-op after onError or intentional Close.
			m.failConnection(conn, "connection lost", nil)
		}()
	}

	return nil
}

func (m *WSManager) handleReaderError(conn *WSConnection, err error) {
	logger := m.Logger()
	if !m.isCurrentConn(conn) || m.GetConnState() != states.StateConnected {
		logger.Debug("reader error after disconnect", "error", err)
		return
	}

	var closeErr websocket.CloseError
	if errors.As(err, &closeErr) {
		switch closeErr.Code {
		case websocket.StatusNormalClosure, websocket.StatusGoingAway:
			logger.Warn("connection closed", "code", closeErr.Code, "reason", closeErr.Reason)
		case websocket.StatusAbnormalClosure:
			logger.Error("abnormal connection closure", "code", closeErr.Code, "reason", closeErr.Reason)
		default:
			logger.Error("connection closed with error", "code", closeErr.Code, "reason", closeErr.Reason)
		}
		m.failConnection(conn, "connection lost", closeErr)
		return
	}

	if errors.Is(err, net.ErrClosed) {
		logger.Warn("connection already closed")
		m.failConnection(conn, "connection lost", err)
		return
	}

	if errors.Is(err, context.DeadlineExceeded) {
		logger.Warn("read context deadline exceeded")
		m.failConnection(conn, "connection lost", err)
		return
	}
	if errors.Is(err, context.Canceled) {
		logger.Warn("read context canceled")
		m.failConnection(conn, "connection lost", err)
		return
	}

	logger.Error("failed to get reader", "error", err, "conn_state", m.GetConnState().String())
	m.failConnection(conn, "connection lost", err)
}

func (m *WSManager) readMessages(conn *WSConnection) {
	logger := m.Logger()
	defer func() {
		if r := recover(); r != nil {
			logger.Error("recovered from panic in readMessages", "panic", r)
			m.failConnection(conn, "connection lost", nil)
			return
		}
	}()

	if conn == nil {
		logger.Error("readMessages: connection is nil, exiting")
		return
	}

	logger.Debug("Starting ReadMessages")
	defer logger.Debug("Exiting ReadMessages")

	dataChFullLogged := false
	dataChFullLogAt := time.Time{}
	logDelivered := func(frame ReceivedFrame) {
		if logger.Enabled(context.Background(), slog.LevelDebug) {
			logger.Debug("received message", "type", frame.Type, "data", string(frame.Data))
		}
	}

loop:
	for {
		select {
		case <-conn.ctx.Done():
			logger.Debug("Read messages context done, exiting")
			break loop
		default:
		}

		if !m.isCurrentConn(conn) || m.GetConnState() != states.StateConnected {
			break loop
		}

		func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("recovered from panic in ReadMessage", "panic", r)
					m.failConnection(conn, "connection lost", nil)
					return
				}
			}()

			messageType, reader, err := conn.conn.Reader(conn.ctx)
			if err != nil {
				m.handleReaderError(conn, err)
				return
			}

			b := bpool.Get()
			defer bpool.Put(b)

			_, err = b.ReadFrom(reader)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					logger.Error("read timeout")
				} else {
					logger.Error("failed to read message", "error", err)
				}
				m.failConnection(conn, "connection lost", err)
				return
			}
			receivedAt := time.Now()
			frame := ReceivedFrame{
				Type:       messageType,
				Data:       append([]byte(nil), b.Bytes()...),
				ReceivedAt: receivedAt,
			}

			if conn.pinger != nil && conn.pinger.HandleMessage(conn.ctx, conn, frame, logger) {
				return
			}

			select {
			case m.DataCh <- frame:
				dataChFullLogged = false
				logDelivered(frame)
				return
			default:
			}

			// DataCh full: lossless backpressure. Log at most once per 10s while
			// saturated to avoid flooding when the buffer oscillates between
			// full and nearly full.
			now := time.Now()
			if !dataChFullLogged || now.Sub(dataChFullLogAt) >= 10*time.Second {
				logger.Warn("DataCh buffer full; applying websocket read backpressure",
					"queued", len(m.DataCh), "capacity", cap(m.DataCh))
				dataChFullLogAt = now
			}
			dataChFullLogged = true

			conn.readBlockedDeliveries.Add(1)
			conn.readBlockedSince.Store(now.UnixNano())
			defer conn.readBlockedSince.Store(0)

			// Cancellation wins over a blocked DataCh send: drop this in-flight frame.
			select {
			case m.DataCh <- frame:
				logDelivered(frame)
			case <-conn.ctx.Done():
				logger.Debug("dropping in-flight frame on connection cancel")
			}
		}()
	}

	// Every loop exit lands here. Generation-guarded and idempotent: no-op on
	// intentional Close (already detached/Disconnected) and on stale generations.
	m.failConnection(conn, "connection lost", nil)
}

// Close stops the current connection. DataCh remains open for reconnects.
// Manager context is canceled before connectMu is acquired so an in-flight
// Connect's dial (derived from mgrCtx) fails promptly and Close does not
// block for up to the dial timeout. Reader/pinger observe cancellation before
// the connection is detached and closed.
func (m *WSManager) Close() error {
	m.cancelManagerCtx()

	m.connectMu.Lock()
	defer m.connectMu.Unlock()

	m.SetDisconnectedFromConnected()
	m.SetDisconnectedFromConnecting()
	m.closeConn(websocket.StatusNormalClosure, "done")
	m.transport.CloseIdleConnections()
	return nil
}

func (m *WSManager) SendRequest(v any) error {
	_, err := m.sendRequest(nil, v)
	return err
}

// SendRequestContext writes v like SendRequest. ctx, the write timeout and the
// connection ctx bound the write-lock wait and the write; whichever ends first
// stops it. A nil ctx means the write timeout alone.
//
// When the write succeeds it returns the done channel of the connection the
// message was written on (see WSConnection.Done): a caller waiting for the
// answer correlates it with that generation and fails at once when the
// connection goes down instead of waiting for its own timeout.
//
// done is nil whenever err is non-nil; classify the outcome by the error, not
// by done. ErrMarshal, ErrWriteLockWait and ErrNotConnected mean nothing was
// written. Any other error (ErrConnectionReplaced without ErrWriteLockWait
// included) means the write may have started: the peer may have received the
// message, and the connection has been torn down.
func (m *WSManager) SendRequestContext(ctx context.Context, v any) (<-chan struct{}, error) {
	return m.sendRequest(ctx, v)
}

// sendRequest writes v on the current connection. A nil ctx leaves the write
// to the write timeout.
func (m *WSManager) sendRequest(ctx context.Context, v any) (<-chan struct{}, error) {
	// Coherent snapshot: capture the connection pointer once, then validate state.
	conn := m.getConn()
	if state := m.GetConnState(); state != states.StateConnected {
		return nil, fmt.Errorf("%w, current state: %s", ErrNotConnected, state.String())
	}
	if conn == nil {
		return nil, fmt.Errorf("%w: connection is nil", ErrNotConnected)
	}

	var err error
	if ctx == nil {
		err = conn.WriteJSON(v)
	} else {
		wctx, cancel := context.WithTimeout(ctx, m.WriteTimeout())
		defer cancel()
		err = conn.WriteJSONContext(wctx, v)
	}
	if err != nil {
		return nil, m.sendRequestError(conn, err)
	}

	m.Logger().Debug("sent message")
	return conn.Done(), nil
}

// sendRequestError logs a failed write once and tears the generation down
// unless the failure happened before anything was written.
func (m *WSManager) sendRequestError(conn *WSConnection, err error) error {
	if errors.Is(err, ErrMarshal) {
		m.Logger().Error("message not sent: marshal failed", "error", err)
		return fmt.Errorf("failed to send message: %w", err)
	}
	if sendRequestErrHook != nil {
		sendRequestErrHook()
	}
	cur := m.getConn()
	replaced := cur != nil && cur.id != conn.id
	// Only waited for the write lock: nothing was written, whatever happened
	// to the connection meanwhile. The lock holder is bounded by its own
	// deadline and tears down if its write fails.
	if errors.Is(err, ErrWriteLockWait) {
		m.Logger().Warn("message not sent: write lock not acquired", "error", err, "replaced", replaced)
		if replaced {
			return fmt.Errorf("failed to send message: %w: %w", ErrConnectionReplaced, err)
		}
		return fmt.Errorf("failed to send message: %w", err)
	}
	m.Logger().Error("failed to send message", "error", err)
	// If the snapshot was replaced by a newer generation, the new connection
	// is authoritative: do not tear it down. Report a distinct error so
	// callers can distinguish a race-driven write loss from a real failure.
	if replaced {
		return fmt.Errorf("%w", ErrConnectionReplaced)
	}
	// cur == nil (closed) or cur.id == conn.id (genuine write error on the
	// current connection): tear down this generation only.
	m.failConnection(conn, "connection lost", err)
	return fmt.Errorf("failed to send message: %w", err)
}
