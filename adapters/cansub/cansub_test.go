package cansub

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	gocan "github.com/roffe/gocan/v2"
)

// Test vectors (TV-nn) from the CANsub WebSocket API documentation.
func unhex(tb testing.TB, s string) []byte {
	tb.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func decodeAll(tb testing.TB, chunks ...string) []gocan.Frame {
	tb.Helper()
	var d decoder
	var got []gocan.Frame
	for _, c := range chunks {
		d.decode(unhex(tb, c), func(f gocan.Frame) { got = append(got, f) })
	}
	return got
}

func TestDecode(t *testing.T) {
	for _, tt := range []struct {
		name   string
		chunks []string
		want   []gocan.Frame
	}{
		{"TV-02 extended", []string{"7E 39 5D 18 27 C0 00 01 9F FF FF FF 00 82 83 9F 92 7E"},
			[]gocan.Frame{gocan.NewExtendedFrame(0x1FFFFFFF, []byte{0})}},
		{"TV-04 FD skipped", []string{"7E 00 00 00 00 00 00 81 00 01 00 AF 74 88 69 7E"}, nil},
		{"TV-08 TX acknowledgement skipped", []string{"7E 00 00 00 00 00 00 11 00 01 00 12 34 69 CD 7E"}, nil},
		{"TV-10 split", []string{"7E", "00 00 00 00 00 00", "01", "00 01", "00", "42 2D 3E 52", "7E"},
			[]gocan.Frame{gocan.NewFrame(1, []byte{0})}},
		{"TV-13 + TV-15 garbage and bad CRC", []string{
			"01 02 03 04 05 7E 00 00 00 00 00 00 01 00 01 00 42 2D 3E 52 7E",
			"7E 00 00 00 00 00 00 01 00 01 01 35 2A 0E C4 7E 7E 00 00 00 00 00 00 01 00 02 02 00 00 00 00 7E 7E 00 00 00 00 00 00 01 00 03 03 E9 12 0D 6A 7E"},
			[]gocan.Frame{gocan.NewFrame(1, []byte{0}), gocan.NewFrame(1, []byte{1}), gocan.NewFrame(3, []byte{3})}},
		{"TV-17 stuffed CRC", []string{"7E 00 00 00 00 2A D1 01 00 01 01 27 88 7D 5E 7D 5D 7E"},
			[]gocan.Frame{gocan.NewFrame(1, []byte{1})}},
		{"TV-18 truncated record", []string{"7E 00 00 00 00 00 00 01 00 01 01 00 00 00 00 00 00 02 00 02 02 BE C0 22 71 7E 7E 00 00 00 00 00 00 01 00 03 03 E9 12 0D 6A 7E"},
			[]gocan.Frame{gocan.NewFrame(1, []byte{1}), gocan.NewFrame(3, []byte{3})}},
		{"TV-20 error frame", []string{"7E 00 00 00 00 00 00 20 00 00 00 00 00 00 01 00 01 00 EE D4 28 4E 7E"},
			[]gocan.Frame{gocan.NewFrame(1, []byte{0})}},
	} {
		got := decodeAll(t, tt.chunks...)
		if len(got) != len(tt.want) {
			t.Errorf("%s: decoded %v, want %v", tt.name, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("%s: frame %d = %s, want %s", tt.name, i, got[i], tt.want[i])
			}
		}
	}
}

func TestAppendHDLC(t *testing.T) {
	for _, tt := range []struct {
		name string
		f    gocan.Frame
		want string
	}{
		{"TV-03 remote", gocan.Frame{ID: 1, Remote: true, Length: 8}, "7E 00 00 00 00 00 00 48 00 01 EF 87 F8 40 7E"},
		{"TV-09", gocan.NewFrame(1, []byte{0}), "7E 00 00 00 00 00 00 01 00 01 00 42 2D 3E 52 7E"},
		{"TV-16 stuffing", gocan.NewFrame(1, []byte{0x7E, 0x7E, 0x7E, 0x7E, 0x7D, 0x7D, 0x7D, 0x7D}),
			"7E 00 00 00 00 00 00 08 00 01 7D 5E 7D 5E 7D 5E 7D 5E 7D 5D 7D 5D 7D 5D 7D 5D 67 49 97 08 7E"},
	} {
		if got := appendHDLC(nil, tt.f); !bytes.Equal(got, unhex(t, tt.want)) {
			t.Errorf("%s: encoded % X", tt.name, got)
		}
	}
}

func TestNominalTiming(t *testing.T) {
	for _, tt := range []struct {
		kbit float64
		want timing
	}{
		{1000, timing{1, 63, 16, 4}},
		{500, timing{2, 63, 16, 4}},
		{250, timing{4, 63, 16, 4}},
		{615.384, timing{2, 51, 13, 4}},
		{47.619, timing{21, 63, 16, 4}},
		{33.333, timing{30, 63, 16, 4}},
	} {
		got, err := nominalTiming(tt.kbit * 1000)
		if err != nil || got != tt.want {
			t.Errorf("nominalTiming(%v kbit/s) = %+v, %v, want %+v", tt.kbit, got, err, tt.want)
		}
	}
	if _, err := nominalTiming(0); err == nil {
		t.Error("nominalTiming(0) succeeded")
	}
}

// fakeDevice serves the REST calls and channel WebSocket of a CANsub.
type fakeDevice struct {
	mu       sync.Mutex
	requests []string
	phy      map[string]any
	received []gocan.Frame
	open     bool
}

func (d *fakeDevice) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.requests = append(d.requests, r.Method+" "+r.URL.Path)
	d.mu.Unlock()
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	switch r.Method + " " + r.URL.Path {
	case "GET /api/version":
		reply(apiVersion)
	case "GET /api/can/2":
		reply(map[string]any{"state": "stopped"})
	case "GET /api/can/2/filter":
		reply([]int{1, 2})
	case "GET /api/can/2/transmit":
		reply([]int{})
	case "PUT /api/can/2/phy":
		d.mu.Lock()
		json.NewDecoder(r.Body).Decode(&d.phy)
		d.mu.Unlock()
	case "GET /api/can/2/ws":
		d.serveWS(w, r)
	default:
		if r.Method != http.MethodDelete && r.Method != http.MethodPost {
			http.NotFound(w, r)
		}
	}
}

func (d *fakeDevice) serveWS(w http.ResponseWriter, r *http.Request) {
	ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	// TV-11: four frames in one HDLC frame, split over two messages.
	tv11 := []byte{0x7E, 0, 0, 0, 0, 0, 0, 0x01, 0x00, 0x01, 0x01, 0, 0, 0, 0, 0, 0, 0x01, 0x00, 0x02, 0x02,
		0, 0, 0, 0, 0, 0, 0x01, 0x00, 0x03, 0x03, 0, 0, 0, 0, 0, 0, 0x01, 0x00, 0x04, 0x04, 0xD1, 0x2C, 0x1F, 0xD9, 0x7E}
	ws.WriteMessage(websocket.BinaryMessage, tv11[:20])
	ws.WriteMessage(websocket.BinaryMessage, tv11[20:])
	var dec decoder
	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return // the close is echoed by gorilla's default close handler
		}
		d.mu.Lock()
		dec.decode(data, func(f gocan.Frame) { d.received = append(d.received, f) })
		d.mu.Unlock()
	}
}

func TestOpenSendReceiveClose(t *testing.T) {
	dev := &fakeDevice{}
	srv := httptest.NewTLSServer(dev)
	defer srv.Close()
	saved := roots
	roots = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	defer func() { roots = saved }()

	ctx := context.Background()
	host := strings.TrimPrefix(srv.URL, "https://") // 127.0.0.1:port: chain-only verification
	bus, err := gocan.Open(ctx, "CANsub", gocan.Config{Port: host + "@2", CANRate: 500})
	if err != nil {
		t.Fatal(err)
	}
	frames := bus.SubscribeN(ctx, 8)
	for i := uint32(1); i <= 4; i++ {
		select {
		case f := <-frames:
			if want := gocan.NewFrame(i, []byte{byte(i)}); f != want {
				t.Fatalf("received %s, want %s", f, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for frames")
		}
	}
	sent := gocan.NewExtendedFrame(0x18DA00F1, []byte{0x02, 0x10, 0x01})
	if err := bus.Send(ctx, sent); err != nil {
		t.Fatal(err)
	}
	if err := bus.Close(); err != nil {
		t.Fatal(err)
	}
	if err := bus.Err(); err != nil {
		t.Fatalf("bus error after a clean close: %v", err)
	}

	dev.mu.Lock()
	defer dev.mu.Unlock()
	if len(dev.received) != 1 || dev.received[0] != sent {
		t.Errorf("device received %v, want [%s]", dev.received, sent)
	}
	got := strings.Join(dev.requests, ", ")
	want := "GET /api/version, GET /api/can/2, GET /api/can/2/filter, DELETE /api/can/2/filter/1, DELETE /api/can/2/filter/2, " +
		"GET /api/can/2/transmit, POST /api/can/2/filter, POST /api/can/2/filter, PUT /api/can/2/phy, GET /api/can/2/ws"
	if got != want {
		t.Errorf("requests:\n%s\nwant:\n%s", got, want)
	}
	timing := dev.phy["timing"].(map[string]any)
	if dev.phy["tx_ack_frames"] != false || timing["brp"] != 2.0 || timing["seg1"] != 63.0 {
		t.Errorf("phy = %v", dev.phy)
	}
}
