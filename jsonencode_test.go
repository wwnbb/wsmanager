package wsmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// bybitOrderRequest is the frame of a Bybit linear order create: every numeric
// field travels as a string, as the exchange requires.
func bybitOrderRequest() map[string]any {
	return map[string]any{
		"op": "order.create",
		"args": []any{map[string]any{
			"category":    "linear",
			"symbol":      "BTCUSDT",
			"side":        "Buy",
			"orderType":   "Limit",
			"qty":         "0.001",
			"price":       "65000.5",
			"timeInForce": "GTC",
			"orderLinkId": "qant-1720000000-1",
			"reduceOnly":  false,
		}},
		"req_id": "req-1",
	}
}

// bybitOrderArgs is the typed form of a Bybit order create argument, so field
// tags and omitempty go through the encoder too.
type bybitOrderArgs struct {
	Category    string   `json:"category"`
	Symbol      string   `json:"symbol"`
	Side        string   `json:"side"`
	OrderType   string   `json:"orderType"`
	Qty         string   `json:"qty"`
	Price       *float64 `json:"price,omitempty"`
	TimeInForce string   `json:"timeInForce"`
	ReduceOnly  bool     `json:"reduceOnly,omitempty"`
	TakeProfit  string   `json:"takeProfit,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// bybitOrderStruct is the same order as a typed request struct.
func bybitOrderStruct() any {
	price := 65000.5
	return struct {
		Op    string           `json:"op"`
		Args  []bybitOrderArgs `json:"args"`
		ReqID string           `json:"req_id"`
	}{
		Op: "order.create",
		Args: []bybitOrderArgs{{
			Category:    "linear",
			Symbol:      "BTCUSDT",
			Side:        "Buy",
			OrderType:   "Limit",
			Qty:         "0.001",
			Price:       &price,
			TimeInForce: "GTC",
		}},
		ReqID: "req-1",
	}
}

// binanceOrderRequest is the frame of a Binance WS API order.place call:
// numbers, strings, bools and a nested object.
func binanceOrderRequest() map[string]any {
	return map[string]any{
		"id":     "req-2",
		"method": "order.place",
		"params": map[string]any{
			"apiKey":           "key",
			"symbol":           "BTCUSDT",
			"side":             "BUY",
			"type":             "LIMIT",
			"timeInForce":      "GTC",
			"price":            65000.5,
			"quantity":         0.001,
			"timestamp":        int64(1720000000000),
			"newOrderRespType": "RESULT",
			"quoteOrderQty":    false,
			"nested":           map[string]any{"level": 2, "tags": []string{"a", "b"}},
		},
	}
}

func bybitPingRequest() map[string]any {
	return map[string]any{"req_id": "ping-1", "op": "ping"}
}

// bybitHeaderData and bybitPlaceOrderSchema mirror the typed order.create
// request the terminal's Bybit adapter writes: a struct, not a map.
type bybitHeaderData struct {
	Timestamp  string `json:"X-BAPI-TIMESTAMP"`
	RecvWindow string `json:"X-BAPI-RECV-WINDOW"`
}

type bybitPlaceOrderParams struct {
	Category    string  `json:"category"`
	Symbol      string  `json:"symbol"`
	Side        string  `json:"side"`
	OrderType   string  `json:"orderType"`
	Qty         string  `json:"qty"`
	Price       *string `json:"price,omitempty"`
	TimeInForce *string `json:"timeInForce,omitempty"`
	OrderLinkId *string `json:"orderLinkId,omitempty"`
	ReduceOnly  *bool   `json:"reduceOnly,omitempty"`
	PositionIdx *int    `json:"positionIdx,omitempty"`
}

type bybitPlaceOrderSchema struct {
	ReqID  string                  `json:"reqId"`
	Header bybitHeaderData         `json:"header"`
	Op     string                  `json:"op"`
	Args   []bybitPlaceOrderParams `json:"args"`
}

func bybitTypedOrder() any {
	price, tif, link := "65000.5", "GTC", "qant-1720000000-1"
	return bybitPlaceOrderSchema{
		ReqID:  "req-1",
		Header: bybitHeaderData{Timestamp: "1720000000000", RecvWindow: "5000"},
		Op:     "order.create",
		Args: []bybitPlaceOrderParams{{
			Category:    "linear",
			Symbol:      "BTCUSDT",
			Side:        "Buy",
			OrderType:   "Limit",
			Qty:         "0.001",
			Price:       &price,
			TimeInForce: &tif,
			OrderLinkId: &link,
		}},
	}
}

// bybitTypedOrderPtr is the same request as a pointer: json.MarshalEncode
// copies a non-pointer top-level value to address it, so only the pointer form
// encodes without any allocation at all.
func bybitTypedOrderPtr() any {
	v := bybitTypedOrder().(bybitPlaceOrderSchema)
	return &v
}

// marshalJSONType has a MarshalJSON method: v1 compacts its output and escapes
// HTML inside it.
type marshalJSONType string

func (m marshalJSONType) MarshalJSON() ([]byte, error) {
	return []byte(`{"raw":"` + string(m) + `"}`), nil
}

// marshalTextType has a MarshalText method: its output is a JSON string.
type marshalTextType string

func (m marshalTextType) MarshalText() ([]byte, error) {
	return []byte("<" + string(m) + ">&"), nil
}

type marshalJSONErrorType struct{}

func (marshalJSONErrorType) MarshalJSON() ([]byte, error) {
	return nil, errors.New("boom")
}

// marshalJSONSpacedType returns JSON with whitespace and HTML/line-separator
// characters: v1 compacts it and escapes them.
type marshalJSONSpacedType struct{}

func (marshalJSONSpacedType) MarshalJSON() ([]byte, error) {
	return []byte(" { \"a\" : \"< >&\" , \"b\":[ 1 , 2 ] , \"e\":\"\\u00e9\\/\" } "), nil
}

// marshalJSONInvalidType returns malformed JSON, which v1 rejects.
type marshalJSONInvalidType struct{}

func (marshalJSONInvalidType) MarshalJSON() ([]byte, error) {
	return []byte(`{"a":}`), nil
}

// ptrMarshalJSONType has MarshalJSON on the pointer receiver: v1 calls it only
// for addressable values.
type ptrMarshalJSONType struct{ X int }

func (*ptrMarshalJSONType) MarshalJSON() ([]byte, error) {
	return []byte(`"ptr"`), nil
}

type embeddedInner struct {
	A int `json:"a"`
	B int
}

type embeddedInner2 struct {
	A int `json:"a"`
	C int
}

// stringTagStruct covers embedded field conflicts and the `string` tag option.
type stringTagStruct struct {
	embeddedInner
	*embeddedInner2
	B    string      `json:"b"`
	I    int64       `json:"i,string"`
	F    float64     `json:"f,string"`
	Bo   bool        `json:"bo,string"`
	S    string      `json:"s,string"`
	P    *int        `json:"p,string"`
	N    json.Number `json:"n,string"`
	Skip int         `json:"-"`
	Dash int         `json:"-,"`
}

// marshalShape is one value the golden tests encode and the benchmarks time.
type marshalShape struct {
	name  string
	value any
}

func marshalCorpus() []marshalShape {
	emptyStruct := struct{}{}
	var nilOrder *struct{ Symbol string }
	seven := 7
	return []marshalShape{
		{"bybit_order", bybitOrderRequest()},
		{"bybit_order_struct", bybitOrderStruct()},
		{"bybit_typed_order", bybitTypedOrder()},
		{"bybit_typed_order_ptr", bybitTypedOrderPtr()},
		{"binance_order", binanceOrderRequest()},
		{"ping", bybitPingRequest()},
		{"html_escaping", map[string]any{"s": "<a href=\"x\">a&b</a>", "tag": "a<b>c>d"}},
		{"line_separators", map[string]any{"s": "a\u2028b\u2029c", "ok": "d"}},
		{"unicode", map[string]any{"s": "héllo 世界", "emoji": "🚀"}},
		{"invalid_utf8", map[string]any{"s": "a\xffb", "k\xff": "v"}},
		{"invalid_utf8_struct_field", struct {
			S string `json:"s"`
		}{S: "a\xffb\xfe"}},
		{"nil_and_empty", map[string]any{
			"nilSlice":   []int(nil),
			"nilMap":     map[string]string(nil),
			"emptySlice": []int{},
			"emptyMap":   map[string]string{},
			"nilPtr":     (*int)(nil),
			"nilAny":     nil,
		}},
		{"omitempty", struct {
			Set     string   `json:"set"`
			Zero    string   `json:"zero,omitempty"`
			Count   int      `json:"count,omitempty"`
			Flag    bool     `json:"flag,omitempty"`
			Tags    []string `json:"tags,omitempty"`
			Ptr     *int     `json:"ptr,omitempty"`
			NoNameT string
		}{Set: "v", NoNameT: "bare"}},
		{"marshal_json_method", map[string]any{"m": marshalJSONType("a<b>&c")}},
		{"marshal_json_compaction", map[string]any{"m": marshalJSONSpacedType{}}},
		{"marshal_json_ptr_receiver", map[string]any{
			"top":   ptrMarshalJSONType{1},
			"slice": []ptrMarshalJSONType{{1}},
			"map":   map[string]ptrMarshalJSONType{"k": {1}},
			"ptr":   &ptrMarshalJSONType{1},
			"nil":   (*ptrMarshalJSONType)(nil),
		}},
		{"marshal_json_ptr_receiver_top", ptrMarshalJSONType{1}},
		{"raw_message", map[string]any{"r": json.RawMessage(` {"x" : "<>" } `), "nil": json.RawMessage(nil)}},
		{"marshal_text_method", map[string]any{"m": marshalTextType("x<y>z")}},
		{"string_tag_embedded", stringTagStruct{
			embeddedInner:  embeddedInner{A: 1, B: 2},
			embeddedInner2: &embeddedInner2{A: 3, C: 4},
			B:              "x<", I: 5, F: 1.5, Bo: true, S: "q\"<", P: &seven, N: "12", Dash: 9,
		}},
		{"string_tag_zero", stringTagStruct{}},
		{"json_number", map[string]any{"n": json.Number("12.50e3"), "empty": json.Number("")}},
		{"time", map[string]any{"t": time.Date(2024, 7, 3, 5, 6, 7, 123456789, time.UTC)}},
		{"floats", map[string]any{
			"f":       1.5,
			"big":     1e21,
			"small":   1e-7,
			"negZero": math.Copysign(0, -1),
			"int":     42,
			"i64":     int64(-1 << 63),
			"u64":     uint64(1 << 63),
			"float32": float32(0.1),
		}},
		{"map_int_keys", map[int]string{10: "b", 2: "a", 100: "c"}},
		{"nested_slice", []any{"s", 1, true, nil, 1.5, map[string]any{"k": []any{}}, []any{}}},
		{"bytes", map[string]any{"b": []byte("a<b>")}},
		{"empty_struct", emptyStruct},
		{"nil_struct_ptr", nilOrder},
		{"top_level_string", "plain"},
		{"top_level_int", 42},
		{"top_level_float", 1.5},
		{"top_level_bool", true},
		{"top_level_nil", nil},
		{"top_level_slice", []string{"a", "b"}},
	}
}

// v1Encode is the encode marshalJSON used before it moved to encoding/json/v2:
// json.NewEncoder over a bytes.Buffer, trailing newline included.
func v1Encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// TestMarshalJSONMatchesV1Encoder is the wire contract: every frame is the
// bytes json.NewEncoder produced, newline included.
func TestMarshalJSONMatchesV1Encoder(t *testing.T) {
	for _, tc := range marshalCorpus() {
		t.Run(tc.name, func(t *testing.T) {
			want, err := v1Encode(tc.value)
			if err != nil {
				t.Fatalf("reference encode: %v", err)
			}
			f, err := marshalJSON(tc.value)
			if err != nil {
				t.Fatalf("marshalJSON: %v", err)
			}
			got := append([]byte(nil), f.bytes()...)
			f.release()

			if !bytes.Equal(got, want) {
				t.Fatalf("frame differs from json.Encoder:\n got %q\nwant %q", got, want)
			}
			if len(got) == 0 || got[len(got)-1] != '\n' {
				t.Fatalf("frame %q lacks the trailing newline", got)
			}
		})
	}
}

// TestMarshalJSONUnencodableMatchesV1Encoder checks that values v1 refuses are
// refused the same way: same error text and no frame. Some fail after
// MarshalWrite wrote part of the value; their buffer goes back to the pool
// empty.
func TestMarshalJSONUnencodableMatchesV1Encoder(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	badMarshaler := marshalJSONErrorType{}
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"chan", map[string]any{"ch": make(chan int)}},
		{"func", func() {}},
		{"nan", math.NaN()},
		{"inf", math.Inf(1)},
		{"nan_float32", float32(math.NaN())},
		{"inf_nested_after_output", map[string]any{"a": []float64{1, math.Inf(-1)}}},
		{"cycle", cyclic},
		{"marshaler_error", badMarshaler},
		{"marshaler_invalid_json", map[string]any{"m": marshalJSONInvalidType{}}},
		{"raw_message_invalid", map[string]any{"r": json.RawMessage(`{`)}},
		{"json_number_invalid", map[string]any{"n": json.Number("abc")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, wantErr := v1Encode(tc.value)
			if wantErr == nil {
				t.Fatal("reference encode accepted an unencodable value")
			}
			f, err := marshalJSON(tc.value)
			if !errors.Is(err, ErrMarshal) {
				t.Fatalf("err = %v, want ErrMarshal", err)
			}
			if want := ErrMarshal.Error() + ": " + wantErr.Error(); err.Error() != want {
				t.Fatalf("err = %q, want %q", err, want)
			}
			if f.buf != nil {
				t.Fatalf("frame returned with an error: %d bytes", len(f.bytes()))
			}
			f.release() // must be safe on the zero frame
			assertPooledBuffersEmpty(t)
		})
	}
}

// assertPooledBuffersEmpty drains a few buffers from jsonBufPool, the one an
// error path just returned among them, and checks none holds stale bytes.
func assertPooledBuffersEmpty(t *testing.T) {
	t.Helper()
	var taken []*bytes.Buffer
	defer func() {
		for _, b := range taken {
			jsonBufPool.put(b)
		}
	}()
	for i := 0; i < 8; i++ {
		b := jsonBufPool.get()
		taken = append(taken, b)
		if b.Len() != 0 {
			t.Fatalf("pooled buffer holds %d stale bytes: %q", b.Len(), b.Bytes())
		}
	}
}

// TestJSONBufferPoolCap: a frame that grew past the cap is dropped, never
// handed out again; a pooled buffer is reset before reuse.
func TestJSONBufferPoolCap(t *testing.T) {
	p := &jsonBufferPool{}

	big := p.get()
	big.Grow(maxPooledJSONBuffer + 1)
	if p.put(big) {
		t.Fatalf("a %d-byte buffer was returned to the pool", big.Cap())
	}
	if got := p.get(); got.Cap() > maxPooledJSONBuffer {
		t.Fatalf("pool handed out a %d-byte buffer", got.Cap())
	}

	small := p.get()
	small.WriteString("stale")
	if !p.put(small) {
		t.Fatal("a small buffer was dropped")
	}
	if got := p.get(); got.Len() != 0 {
		t.Fatalf("pooled buffer handed out with %d stale bytes", got.Len())
	}
}

// TestJSONBufferPoolReusesBuffers: a released buffer is the one the next
// encode gets, so a write does not allocate its buffer.
func TestJSONBufferPoolReusesBuffers(t *testing.T) {
	p := &jsonBufferPool{}
	for i := 0; i < 100; i++ {
		b := p.get()
		if !p.put(b) {
			t.Fatalf("a %d-byte buffer was dropped", b.Cap())
		}
		if p.get() == b {
			return
		}
		// A GC between put and get empties the pool; try again.
	}
	t.Fatal("the pool never handed back a buffer it took")
}

// TestMarshalJSONConcurrent: pooled buffers are never shared between writers.
func TestMarshalJSONConcurrent(t *testing.T) {
	want := make(map[string][]byte)
	for _, tc := range marshalCorpus() {
		b, err := v1Encode(tc.value)
		if err != nil {
			t.Fatalf("reference encode %s: %v", tc.name, err)
		}
		want[tc.name] = b
	}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			corpus := marshalCorpus()
			for i := 0; i < 50; i++ {
				for _, tc := range corpus {
					f, err := marshalJSON(tc.value)
					if err != nil {
						errs <- err
						return
					}
					ok := bytes.Equal(f.bytes(), want[tc.name])
					f.release()
					if !ok {
						errs <- errors.New("frame differs under concurrent writes: " + tc.name)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestWriteJSONWireMatchesV1Encoder sends every corpus value through the
// manager and compares what the peer read with json.NewEncoder's bytes.
func TestWriteJSONWireMatchesV1Encoder(t *testing.T) {
	srv := newWBServer(t, true, nil)
	m := wbConnect(t, srv.url)

	for i, tc := range marshalCorpus() {
		want, err := v1Encode(tc.value)
		if err != nil {
			t.Fatalf("reference encode %s: %v", tc.name, err)
		}
		if err := m.SendRequest(tc.value); err != nil {
			t.Fatalf("%s: SendRequest: %v", tc.name, err)
		}
		wbWaitFor(t, func() bool { return len(srv.received()) == i+1 }, tc.name+" frame")
		if got := srv.received()[i]; got != string(want) {
			t.Fatalf("%s: peer read %q, want %q", tc.name, got, want)
		}
	}
}

// TestWriteJSONOversizedFrameExact: a frame above maxPooledJSONBuffer still goes
// out byte for byte; only its buffer is not recycled.
func TestWriteJSONOversizedFrameExact(t *testing.T) {
	srv := newWBServerWithLimit(t, 1<<20)
	m := wbConnect(t, srv.url)

	v := map[string]any{"op": "order.create", "pad": strings.Repeat("p<>&", maxPooledJSONBuffer/5+1)}
	want, err := v1Encode(v)
	if err != nil {
		t.Fatalf("reference encode: %v", err)
	}
	if len(want) <= maxPooledJSONBuffer {
		t.Fatalf("frame is %d bytes, want more than %d", len(want), maxPooledJSONBuffer)
	}
	if err := m.SendRequest(v); err != nil {
		t.Fatalf("SendRequest: %v", err)
	}
	wbWaitFor(t, func() bool { return len(srv.received()) == 1 }, "oversized frame")
	if got := srv.received()[0]; got != string(want) {
		t.Fatalf("peer read %d bytes, want the %d bytes of json.Encoder", len(got), len(want))
	}
}

// TestPingerPingFrameMatchesV1Encoder: the heartbeat goes through the same
// encode, and its frame stays json.Encoder's.
func TestPingerPingFrameMatchesV1Encoder(t *testing.T) {
	frames := make(chan string, 1)
	conn, _ := dialTestConn(t, func(c *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		frames <- string(data)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := NewDefaultPinger().Ping(ctx, conn, func(string) string { return "ping-1" }); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	want, err := v1Encode(bybitPingRequest())
	if err != nil {
		t.Fatalf("reference encode: %v", err)
	}
	select {
	case got := <-frames:
		if got != string(want) {
			t.Fatalf("ping frame %q, want %q", got, want)
		}
	case <-ctx.Done():
		t.Fatal("the peer read no ping frame")
	}
}

// newWBServerWithLimit is newWBServer for frames above coder/websocket's
// default 32 KiB read limit.
func newWBServerWithLimit(t *testing.T, readLimit int64) *wbServer {
	t.Helper()
	s := &wbServer{}
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(readLimit)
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

func benchmarkShapes() []marshalShape {
	return []marshalShape{
		{"bybit_typed_order", bybitTypedOrder()},
		{"bybit_typed_order_ptr", bybitTypedOrderPtr()},
		{"bybit_order", bybitOrderRequest()},
		{"binance_order", binanceOrderRequest()},
		{"ping", bybitPingRequest()},
	}
}

// TestMarshalJSONAllocsBelowV1 guards the point of the change: an encode
// allocates fewer objects than the json.Encoder path it replaced, because the
// buffer and the encoder wrapper are recycled. The absolute count is not
// asserted: a GC may empty the pool between two runs, and json.MarshalEncode
// itself allocates a copy to address a non-pointer top-level value, as v1 did.
func TestMarshalJSONAllocsBelowV1(t *testing.T) {
	for _, tc := range benchmarkShapes() {
		t.Run(tc.name, func(t *testing.T) {
			before := testing.AllocsPerRun(100, func() {
				if _, err := v1Encode(tc.value); err != nil {
					t.Fatalf("reference encode: %v", err)
				}
			})
			after := testing.AllocsPerRun(100, func() {
				f, err := marshalJSON(tc.value)
				if err != nil {
					t.Fatalf("marshalJSON: %v", err)
				}
				f.release()
			})
			t.Logf("allocs per encode: v1 %v, pooled %v", before, after)
			if after >= before {
				t.Fatalf("pooled encode allocates %v per write, the v1 encoder %v: no gain", after, before)
			}
		})
	}
}

func BenchmarkMarshalJSON(b *testing.B) {
	for _, tc := range benchmarkShapes() {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				f, err := marshalJSON(tc.value)
				if err != nil {
					b.Fatal(err)
				}
				f.release()
			}
		})
	}
}

func BenchmarkMarshalJSONBaselineV1(b *testing.B) {
	for _, tc := range benchmarkShapes() {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := v1Encode(tc.value); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
