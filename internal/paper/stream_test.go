package paper

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"
)

type fullTradePayload struct {
	EventType string `json:"e"`
	EventTime int64  `json:"E"`
	Symbol    string `json:"s"`
	TradeID   uint64 `json:"t"`
	Price     string `json:"p"`
	Quantity  string `json:"q"`
	TradeTime int64  `json:"T"`
	IsBuyerMM bool   `json:"m"`
	Ignore    bool   `json:"M"`
}

func TestTradePayloadUnmarshal(t *testing.T) {
	payload := []byte(`{"stream":"btcusdt@trade","data":{"e":"trade","E":1793862063463,"s":"BTCUSDT","t":6821515870,"p":"80626.01000000","q":"0.00056000","T":1793862063463,"m":false,"M":true}}`)

	var combined binanceCombinedStreamPayload
	if err := json.Unmarshal(payload, &combined); err != nil {
		t.Fatalf("combined unmarshal failed: %v", err)
	}

	var tr fullTradePayload
	if err := json.Unmarshal(combined.Data, &tr); err != nil {
		t.Fatalf("trade unmarshal failed: %v", err)
	}
	t.Logf("SUCCESS: event=%q time=%d symbol=%q price=%s qty=%s id=%d isBuyerMM=%v",
		tr.EventType, tr.EventTime, tr.Symbol, tr.Price, tr.Quantity, tr.TradeID, tr.IsBuyerMM)
	if tr.TradeID != 6821515870 {
		t.Fatalf("TradeID mismatch: got %d, want 6821515870", tr.TradeID)
	}
	if tr.IsBuyerMM != false {
		t.Fatalf("IsBuyerMM mismatch: got %v, want false", tr.IsBuyerMM)
	}
}

func TestReadWSFrameUnmaskedServerFrames(t *testing.T) {
	// Per RFC 6455, server-to-client data frames are unmasked (MASK bit = 0).
	msg := []byte(`{"type":"ticker"}`)
	frame := append([]byte{0x81, byte(len(msg))}, msg...)
	ws := wsReader{r: bytes.NewReader(frame)}
	payload, err := ws.next()
	if err != nil || string(payload) != string(msg) {
		t.Fatalf("unmasked server frame: %q %v", payload, err)
	}

	// A fragmented message with a ping and a pong in the middle, an orphan continuation before it, and a masked frame.
	var in []byte
	in = append(in, 0x80, 3, 'x', 'y', 'z')                 // orphan continuation: ignored
	in = append(in, append([]byte{0x01, 5}, "hello"...)...) // fragment 1
	in = append(in, 0x89, 2, 'p', 'g')                      // ping
	in = append(in, 0x8A, 0)                                // pong
	in = append(in, append([]byte{0x80, 6}, " world"...)...)
	in = append(in, 0x81, 0x82, 1, 2, 3, 4, 'o'^1, 'k'^2) // masked
	in = append(in, 0x01, 1, 'q', 0x81, 1, 'r')           // unfinished message dropped by a new one
	in = append(in, 0x88, 0)
	var pings []string
	ws = wsReader{r: bytes.NewReader(in), onPing: func(p []byte) { pings = append(pings, string(p)) }}
	for _, want := range []string{"hello world", "ok", "r"} {
		if got, err := ws.next(); err != nil || string(got) != want {
			t.Fatalf("want %q got %q %v", want, got, err)
		}
	}
	if _, err := ws.next(); err != io.EOF {
		t.Fatalf("close frame: %v", err)
	}
	if len(pings) != 1 || pings[0] != "pg" {
		t.Fatalf("pings %q", pings)
	}

	for name, bad := range map[string][]byte{
		"rsv": {0xC1, 0}, "opcode": {0x83, 0}, "fragmented ping": {0x09, 0}, "long ping": {0x89, 126, 0, 200},
		"huge": {0x81, 127, 0xFF, 0, 0, 0, 0, 0, 0, 0}, "short": {0x81, 9, 'a'},
	} {
		ws = wsReader{r: bytes.NewReader(bad)}
		if _, err := ws.next(); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestWSReaderCapsFragmentedMessagesAndReusesItsBuffer(t *testing.T) {
	frag := append([]byte{0x00, 127, 0, 0, 0, 0, 0, 0x60, 0, 0}, make([]byte, 6<<20)...)
	first := append([]byte{0x01}, frag[1:]...)
	ws := wsReader{r: io.MultiReader(bytes.NewReader(first), bytes.NewReader(frag), bytes.NewReader(frag))}
	if _, err := ws.next(); err == nil {
		t.Fatal("an endless fragmented message must be refused")
	}

	frame := append([]byte{0x81, 126, 0x03, 0xE8}, make([]byte, 1000)...)
	src := bytes.NewReader(frame)
	ws = wsReader{r: src}
	if n := testing.AllocsPerRun(100, func() {
		src.Reset(frame)
		if _, err := ws.next(); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("%v allocs per frame", n)
	}
}

func TestBinanceCandidateEndpointsFailover(t *testing.T) {
	eps, vision := binanceCandidateEndpoints("wss://data-stream.binance.vision/stream?streams=btcusdt@depth20")
	if len(eps) != 2 || eps[1] != "wss://stream.binance.com:9443/stream?streams=btcusdt@depth20" {
		t.Fatalf("unexpected failover endpoints for vision primary: %+v", eps)
	}
	if vision != "" {
		t.Fatalf("expected empty visionFallback when primary is vision, got %q", vision)
	}

	eps2, vision2 := binanceCandidateEndpoints("wss://stream.binance.com:9443/stream?streams=btcusdt@depth20")
	if len(eps2) != 2 || vision2 == "" || eps2[1] != vision2 {
		t.Fatalf("unexpected failover endpoints for com primary: eps=%+v vision=%q", eps2, vision2)
	}
}
