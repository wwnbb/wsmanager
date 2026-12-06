package wsmanager_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/wwnbb/wsmanager"
	"github.com/wwnbb/wsmanager/states"
)

// compressionProbe is a JSON frame large enough to pass the permessage-deflate
// threshold of coder/websocket in either mode, so the negotiated extension is
// exercised, not just advertised.
type compressionProbe struct {
	Data string `json:"data"`
}

func compressionPayload(side string) string {
	return side + ":" + strings.Repeat("permessage-deflate ", 144)
}

// handshakeStore records, in order, the Sec-WebSocket-Extensions offer of each
// handshake and the extension the server answered with.
type handshakeStore struct {
	mu       sync.Mutex
	offers   []string
	accepted []string
}

func (h *handshakeStore) addOffer(offer string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.offers = append(h.offers, offer)
}

func (h *handshakeStore) addAccepted(accepted string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.accepted = append(h.accepted, accepted)
}

func (h *handshakeStore) snapshot() (offers, accepted []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.offers...), append([]string(nil), h.accepted...)
}

// wait blocks until n handshakes are recorded and returns both logs.
func (h *handshakeStore) wait(t *testing.T, n int) (offers, accepted []string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		offers, accepted = h.snapshot()
		if len(offers) >= n && len(accepted) >= n {
			return offers, accepted
		}
		if time.Now().After(deadline) {
			t.Fatalf("handshakes: %d offers, %d answers, want %d of each", len(offers), len(accepted), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// negotiationWriter captures the response headers of the 101 answer: Accept
// hijacks the connection right after writing them, so the extension it chose
// is not readable from the http.ResponseWriter afterwards.
type negotiationWriter struct {
	http.ResponseWriter
	mu     sync.Mutex
	header http.Header
}

func (w *negotiationWriter) WriteHeader(code int) {
	if code == http.StatusSwitchingProtocols {
		w.mu.Lock()
		if w.header == nil {
			w.header = w.ResponseWriter.Header().Clone()
		}
		w.mu.Unlock()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *negotiationWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("response writer does not implement http.Hijacker")
	}
	return hj.Hijack()
}

func (w *negotiationWriter) negotiated() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.header.Get("Sec-WebSocket-Extensions")
}

// compressionServer accepts with the given CompressionMode and calls handler
// for every accepted connection, recording what each handshake offered and
// what Accept answered.
func compressionServer(t *testing.T, mode websocket.CompressionMode, handler func(*websocket.Conn)) (*httptest.Server, *handshakeStore) {
	t.Helper()
	store := &handshakeStore{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		store.addOffer(r.Header.Get("Sec-WebSocket-Extensions"))
		nw := &negotiationWriter{ResponseWriter: w}
		conn, err := websocket.Accept(nw, r, &websocket.AcceptOptions{CompressionMode: mode})
		store.addAccepted(nw.negotiated())
		if err != nil {
			t.Logf("Failed to accept websocket: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		handler(conn)
	}))
	return server, store
}

// echoHandler returns every text frame it reads.
func echoHandler(conn *websocket.Conn) {
	ctx := context.Background()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
			return
		}
	}
}

// roundTrip sends one probe and waits for the echo, decoded back from JSON.
func roundTrip(t *testing.T, wsm *wsmanager.WSManager, want string) {
	t.Helper()
	if err := wsm.SendRequest(compressionProbe{Data: want}); err != nil {
		t.Fatalf("SendRequest(%q): %v", want, err)
	}
	select {
	case frame := <-wsm.DataCh:
		var probe compressionProbe
		if err := json.Unmarshal(frame.Data, &probe); err != nil {
			t.Fatalf("echo %q is not a JSON probe: %v", frame.Data, err)
		}
		if probe.Data != want {
			t.Fatalf("echo = %q, want %q", probe.Data, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no echo of %q within 2s", want)
	}
}

// hasCompressionOffer reports whether any recorded handshake offered
// permessage-deflate.
func hasCompressionOffer(offers []string) bool {
	for _, offer := range offers {
		if strings.Contains(offer, "permessage-deflate") {
			return true
		}
	}
	return false
}

// With CompressionNoContextTakeover the handshake offers permessage-deflate
// with both no_context_takeover parameters, the server accepts it, and large
// messages round-trip in both directions through the compressed connection.
func TestSetCompressionNegotiatesPerMessageDeflate(t *testing.T) {
	clientPayload := compressionPayload("client")
	serverPayload := compressionPayload("server")
	serverReceived := make(chan string, 1)

	server, store := compressionServer(t, websocket.CompressionNoContextTakeover, func(conn *websocket.Conn) {
		ctx := context.Background()
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var probe compressionProbe
		if err := json.Unmarshal(data, &probe); err != nil {
			return
		}
		serverReceived <- probe.Data
		_ = conn.Write(ctx, websocket.MessageText, []byte(serverPayload))
	})
	defer server.Close()

	wsm := wsmanager.NewWSManager(wsURL(server.URL), context.Background(), seturlTestLogger())
	wsm.SetCompression(websocket.CompressionNoContextTakeover)
	if err := wsm.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer wsm.Close()

	offers, accepted := store.wait(t, 1)
	if !strings.Contains(offers[0], "permessage-deflate") {
		t.Fatalf("handshake offer = %q, want permessage-deflate", offers[0])
	}
	if !strings.Contains(offers[0], "client_no_context_takeover") || !strings.Contains(offers[0], "server_no_context_takeover") {
		t.Fatalf("handshake offer = %q, want both no_context_takeover parameters", offers[0])
	}
	if !strings.Contains(accepted[0], "permessage-deflate") {
		t.Fatalf("server answer = %q, want permessage-deflate (it accepts with CompressionNoContextTakeover)", accepted[0])
	}

	if err := wsm.SendRequest(compressionProbe{Data: clientPayload}); err != nil {
		t.Fatalf("SendRequest: %v", err)
	}
	select {
	case got := <-serverReceived:
		if got != clientPayload {
			t.Fatalf("server received %d bytes, want the %d-byte payload", len(got), len(clientPayload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive the client message")
	}

	select {
	case frame := <-wsm.DataCh:
		if string(frame.Data) != serverPayload {
			t.Fatalf("client received %d bytes, want the %d-byte payload", len(frame.Data), len(serverPayload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client did not receive the server message")
	}
}

// Without SetCompression the handshake offers no Sec-WebSocket-Extensions, the
// server cannot negotiate the extension, and frames still flow.
func TestSetCompressionDefaultOffersNoDeflate(t *testing.T) {
	server, store := compressionServer(t, websocket.CompressionNoContextTakeover, func(conn *websocket.Conn) {
		ctx := context.Background()
		if err := conn.Write(ctx, websocket.MessageText, []byte("plain-frame")); err != nil {
			return
		}
		_, _, _ = conn.Read(ctx)
	})
	defer server.Close()

	wsm := wsmanager.NewWSManager(wsURL(server.URL), context.Background(), seturlTestLogger())
	if err := wsm.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer wsm.Close()

	offers, accepted := store.wait(t, 1)
	if offers[0] != "" {
		t.Fatalf("default handshake offered %q, want no Sec-WebSocket-Extensions", offers[0])
	}
	if accepted[0] != "" {
		t.Fatalf("server answered %q to a handshake that offered nothing", accepted[0])
	}

	select {
	case frame := <-wsm.DataCh:
		if string(frame.Data) != "plain-frame" {
			t.Fatalf("frame = %q, want %q", frame.Data, "plain-frame")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no frame received over the uncompressed connection")
	}
}

// The negotiated mode is stored on the manager, not on a connection: after a
// drop the next dial offers compression again and works.
func TestSetCompressionSurvivesReconnect(t *testing.T) {
	server, store := compressionServer(t, websocket.CompressionNoContextTakeover, echoHandler)
	defer server.Close()

	wsm := wsmanager.NewWSManager(wsURL(server.URL), context.Background(), seturlTestLogger())
	wsm.SetCompression(websocket.CompressionNoContextTakeover)
	if err := wsm.Connect(); err != nil {
		t.Fatalf("first Connect: %v", err)
	}
	if err := wsm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wsm.Wait()
	if wsm.GetConnState() != states.StateDisconnected {
		t.Fatalf("state = %v, want Disconnected", wsm.GetConnState())
	}

	if err := wsm.Connect(); err != nil {
		t.Fatalf("second Connect: %v", err)
	}
	defer wsm.Close()

	offers, accepted := store.wait(t, 2)
	for i := 0; i < 2; i++ {
		if !strings.Contains(offers[i], "permessage-deflate") {
			t.Fatalf("handshake %d offer = %q, want permessage-deflate", i+1, offers[i])
		}
		if !strings.Contains(accepted[i], "permessage-deflate") {
			t.Fatalf("handshake %d answer = %q, want permessage-deflate", i+1, accepted[i])
		}
	}

	roundTrip(t, wsm, "after-reconnect")
}

// Setting the mode on a live connection is legal, like SetHeader: the socket
// keeps what it negotiated and the next dial picks the new mode up.
func TestSetCompressionWhileConnectedAppliesToNextDial(t *testing.T) {
	server, store := compressionServer(t, websocket.CompressionNoContextTakeover, echoHandler)
	defer server.Close()

	wsm := wsmanager.NewWSManager(wsURL(server.URL), context.Background(), seturlTestLogger())
	if err := wsm.Connect(); err != nil {
		t.Fatalf("first Connect: %v", err)
	}

	offers, _ := store.wait(t, 1)
	if offers[0] != "" {
		t.Fatalf("first handshake offered %q, want no compression before SetCompression", offers[0])
	}

	wsm.SetCompression(websocket.CompressionNoContextTakeover)
	if wsm.GetConnState() != states.StateConnected {
		t.Fatalf("state = %v after SetCompression, want the live connection untouched", wsm.GetConnState())
	}
	roundTrip(t, wsm, "still-connected")

	if err := wsm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wsm.Wait()
	if err := wsm.Connect(); err != nil {
		t.Fatalf("second Connect: %v", err)
	}
	defer wsm.Close()

	offers, _ = store.wait(t, 2)
	if !strings.Contains(offers[1], "permessage-deflate") {
		t.Fatalf("second handshake offer = %q, want permessage-deflate", offers[1])
	}
	roundTrip(t, wsm, "after-reconnect")
}

// SetDialContext and SetCompression compose: the dial opens the address the
// caller chose and the handshake still offers the configured compression.
func TestSetDialContextAndCompressionDialTogether(t *testing.T) {
	server, store := compressionServer(t, websocket.CompressionNoContextTakeover, echoHandler)
	defer server.Close()

	// The URL host does not resolve: only SetDialContext can reach the server.
	wsm := wsmanager.NewWSManager("ws://wsmanager.invalid/ws", context.Background(), seturlTestLogger())
	wsm.SetDialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, server.Listener.Addr().String())
	})
	wsm.SetCompression(websocket.CompressionNoContextTakeover)
	if err := wsm.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer wsm.Close()

	offers, accepted := store.wait(t, 1)
	if !strings.Contains(offers[0], "permessage-deflate") {
		t.Fatalf("handshake offer = %q, want permessage-deflate", offers[0])
	}
	if !strings.Contains(accepted[0], "permessage-deflate") {
		t.Fatalf("server answer = %q, want permessage-deflate", accepted[0])
	}
	roundTrip(t, wsm, "dialed-and-compressed")
}

// -race regression: SetCompression is serialized with Connect and Close
// through connectMu and leaves the manager usable with the mode installed.
func TestSetCompressionConcurrentWithConnectAndClose(t *testing.T) {
	server, store := compressionServer(t, websocket.CompressionNoContextTakeover, func(conn *websocket.Conn) {
		_, _, _ = conn.Read(context.Background())
	})
	defer server.Close()
	url := wsURL(server.URL)

	const iterations = 50
	for i := 0; i < iterations; i++ {
		wsm := wsmanager.NewWSManager(url, context.Background(), seturlTestLogger())

		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); _ = wsm.Connect() }()
		go func() { defer wg.Done(); wsm.SetCompression(websocket.CompressionNoContextTakeover) }()
		go func() { defer wg.Done(); _ = wsm.Close() }()
		wg.Wait()

		// Connect after Close is legal (refreshContext): if Close won the
		// ordering, Connect may legitimately end Connected.
		if s := wsm.GetConnState(); s != states.StateConnected && s != states.StateDisconnected {
			t.Fatalf("iteration %d: state = %v, want Connected or Disconnected", i, s)
		}
		if err := wsm.Close(); err != nil {
			t.Fatalf("iteration %d: teardown Close: %v", i, err)
		}
		wsm.Wait()

		// The mode set during the race is stored: the next dial offers it.
		// A dial cut short by Close can record its (deflate-less) offer after
		// this snapshot, so scan every offer recorded from here on instead of
		// assuming the final Connect's offer comes first.
		before, _ := store.snapshot()
		if err := wsm.Connect(); err != nil {
			t.Fatalf("iteration %d: final Connect: %v", i, err)
		}
		offers, _ := store.wait(t, len(before)+1)
		if !hasCompressionOffer(offers[len(before):]) {
			t.Fatalf("iteration %d: handshake offers after the race = %q, want one with permessage-deflate", i, offers[len(before):])
		}
		if err := wsm.Close(); err != nil {
			t.Fatalf("iteration %d: final Close: %v", i, err)
		}
		wsm.Wait()
	}
}
