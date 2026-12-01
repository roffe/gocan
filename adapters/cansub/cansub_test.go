package cansub

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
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
		d.decode(unhex(tb, c), func(f gocan.Frame) { got = append(got, f) }, nil)
	}
	return got
}

const (
	tv12Frame1 = "7E 00 00 00 00 00 00 01 00 01 01 35 2A 0E C4 7E"
	tv12Frame2 = "7E 00 00 00 00 00 00 01 00 02 02 87 0E 0C BD 7E"
	tv12Frame3 = "7E 00 00 00 00 00 00 01 00 03 03 E9 12 0D 6A 7E"
)

func TestDecode(t *testing.T) {
	f1, f2, f3 := gocan.NewFrame(1, []byte{1}), gocan.NewFrame(2, []byte{2}), gocan.NewFrame(3, []byte{3})
	for _, tt := range []struct {
		name   string
		chunks []string
		want   []gocan.Frame
	}{
		{"TV-02 extended", []string{"7E 39 5D 18 27 C0 00 01 9F FF FF FF 00 82 83 9F 92 7E"},
			[]gocan.Frame{gocan.NewExtendedFrame(0x1FFFFFFF, []byte{0})}},
		{"TV-04 FD skipped", []string{"7E 00 00 00 00 00 00 81 00 01 00 AF 74 88 69 7E"}, nil},
		{"TV-08 TX acknowledgement not delivered", []string{"7E 00 00 00 00 00 00 11 00 01 00 12 34 69 CD 7E"}, nil},
		{"TV-10 split", []string{"7E", "00 00 00 00 00 00", "01", "00 01", "00", "42 2D 3E 52", "7E"},
			[]gocan.Frame{gocan.NewFrame(1, []byte{0})}},
		{"TV-12 several frames", []string{tv12Frame1 + tv12Frame2 + tv12Frame3}, []gocan.Frame{f1, f2, f3}},
		{"TV-13 + TV-15 garbage and bad CRC", []string{
			"01 02 03 04 05 7E 00 00 00 00 00 00 01 00 01 00 42 2D 3E 52 7E",
			"7E 00 00 00 00 00 00 01 00 01 01 35 2A 0E C4 7E 7E 00 00 00 00 00 00 01 00 02 02 00 00 00 00 7E 7E 00 00 00 00 00 00 01 00 03 03 E9 12 0D 6A 7E"},
			[]gocan.Frame{gocan.NewFrame(1, []byte{0}), f1, f3}},
		{"TV-17 stuffed CRC", []string{"7E 00 00 00 00 2A D1 01 00 01 01 27 88 7D 5E 7D 5D 7E"}, []gocan.Frame{f1}},
		{"TV-18 truncated record", []string{"7E 00 00 00 00 00 00 01 00 01 01 00 00 00 00 00 00 02 00 02 02 BE C0 22 71 7E " + tv12Frame3},
			[]gocan.Frame{f1, f3}},
		{"TV-20 error frame", []string{"7E 00 00 00 00 00 00 20 00 00 00 00 00 00 01 00 01 00 EE D4 28 4E 7E"},
			[]gocan.Frame{gocan.NewFrame(1, []byte{0})}},
		{"stray flag before frames", []string{"7E", tv12Frame1 + tv12Frame2 + tv12Frame3}, []gocan.Frame{f1, f2, f3}},
		{"frames sharing one flag", []string{tv12Frame1 + strings.TrimPrefix(tv12Frame2, "7E ")}, []gocan.Frame{f1, f2}},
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

func TestDecodeTXAcknowledgement(t *testing.T) {
	var d decoder
	acks := 0
	d.decode(unhex(t, "7E 00 00 00 00 00 00 11 00 01 00 12 34 69 CD 7E"), func(gocan.Frame) { t.Error("acknowledgement delivered as a frame") }, func() { acks++ })
	if acks != 1 {
		t.Errorf("acks = %d, want 1", acks)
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
	version string        // default apiVersion
	noAck   bool          // never acknowledge transmitted frames (no other node on the bus)
	hold    chan struct{} // if set, the WebSocket sends nothing until it is closed

	mu       sync.Mutex
	requests []string
	phy      map[string]any
	received []gocan.Frame
}

func (d *fakeDevice) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.requests = append(d.requests, r.Method+" "+r.URL.Path)
	d.mu.Unlock()
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	switch r.Method + " " + r.URL.Path {
	case "GET /api/version":
		reply(cmpOr(d.version, apiVersion))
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

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (d *fakeDevice) serveWS(w http.ResponseWriter, r *http.Request) {
	ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	if d.hold != nil {
		<-d.hold
	}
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
		var got []gocan.Frame
		dec.decode(data, func(f gocan.Frame) { got = append(got, f) }, nil)
		d.mu.Lock()
		d.received = append(d.received, got...)
		ack := d.phy["tx_ack_frames"] == true && !d.noAck
		d.mu.Unlock()
		for _, f := range got {
			if ack {
				ws.WriteMessage(websocket.BinaryMessage, appendHDLCFlags(nil, f, flagTX))
			}
		}
	}
}

// openFake opens a bus on a fake device; conns counts the device's open
// REST (HTTP) connections.
func openFake(t *testing.T, dev *fakeDevice, cfg gocan.Config, events func(gocan.Event)) (bus *gocan.Bus, conns func() int, err error) {
	bus, _, conns, err = openFakePort(t, dev, cfg, events)
	return
}

// openFakePort is openFake that also returns the Port it used.
func openFakePort(t *testing.T, dev *fakeDevice, cfg gocan.Config, events func(gocan.Event)) (bus *gocan.Bus, port string, conns func() int, err error) {
	t.Helper()
	srv := httptest.NewUnstartedServer(dev)
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		switch s {
		case http.StateNew:
			open[c] = true
		case http.StateClosed, http.StateHijacked: // the WebSocket leaves the server's tracking
			delete(open, c)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	saved := roots
	roots = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	t.Cleanup(func() { roots = saved })

	cfg.Port = strings.TrimPrefix(srv.URL, "https://") + "@2" // 127.0.0.1:port: chain-only verification
	if cfg.CANRate == 0 {
		cfg.CANRate = 500
	}
	var opts []gocan.Option
	if events != nil {
		opts = append(opts, gocan.WithEventFunc(events))
	}
	bus, err = gocan.Open(context.Background(), "CANsub", cfg, opts...)
	conns = func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(open)
	}
	return bus, cfg.Port, conns, err
}

func TestOpenSendReceiveClose(t *testing.T) {
	dev := &fakeDevice{hold: make(chan struct{})}
	bus, conns, err := openFake(t, dev, gocan.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	frames := bus.SubscribeN(ctx, 8)
	close(dev.hold)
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
	// A cleanup frame on a finished ctx still goes out and leaves the bus usable.
	done, cancel := context.WithCancel(ctx)
	cancel()
	cleanup := gocan.NewFrame(0x7E0, []byte{0x01, 0x82})
	bus.Send(done, cleanup)
	if err := bus.Send(ctx, cleanup); err != nil {
		t.Fatalf("send after a cancelled send: %v", err)
	}
	if err := bus.Close(); err != nil {
		t.Fatal(err)
	}
	if err := bus.Err(); err != nil {
		t.Fatalf("bus error after a clean close: %v", err)
	}

	dev.mu.Lock()
	defer dev.mu.Unlock()
	if want := []gocan.Frame{sent, cleanup, cleanup}; fmt.Sprint(dev.received) != fmt.Sprint(want) {
		t.Errorf("device received %v, want %v", dev.received, want)
	}
	got := strings.Join(dev.requests, ", ")
	want := "GET /api/version, GET /api/can/2, GET /api/can/2/filter, DELETE /api/can/2/filter/1, DELETE /api/can/2/filter/2, " +
		"GET /api/can/2/transmit, POST /api/can/2/filter, POST /api/can/2/filter, PUT /api/can/2/phy, GET /api/can/2/ws"
	if got != want {
		t.Errorf("requests:\n%s\nwant:\n%s", got, want)
	}
	timing := dev.phy["timing"].(map[string]any)
	if dev.phy["tx_ack_frames"] != true || timing["brp"] != 2.0 || timing["seg1"] != 63.0 {
		t.Errorf("phy = %v", dev.phy)
	}
	waitConns(t, conns, 0)
}

func waitConns(t *testing.T, conns func() int, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for conns() != want && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := conns(); n != want {
		t.Errorf("%d connections open on the device, want %d", n, want)
	}
}

func TestOpenCloseCyclesLeaveNoConnections(t *testing.T) {
	bus, port, conns, err := openFakePort(t, &fakeDevice{}, gocan.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	bus.Close()
	for i := 0; i < 4; i++ {
		bus, err := gocan.Open(context.Background(), "CANsub", gocan.Config{Port: port, CANRate: 500})
		if err != nil {
			t.Fatal(err)
		}
		bus.Close()
	}
	waitConns(t, conns, 0)
}

func TestSendUnacknowledged(t *testing.T) {
	bus, _, err := openFake(t, &fakeDevice{noAck: true}, gocan.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	start := time.Now()
	err = bus.Send(context.Background(), gocan.NewFrame(0x123, []byte{1}))
	if err == nil || !strings.Contains(err.Error(), "not acknowledged") {
		t.Fatalf("send = %v, want a missing acknowledgement", err)
	}
	if d := time.Since(start); d < txAckTimeout || d > txAckTimeout+time.Second {
		t.Errorf("send took %v", d)
	}
	start = time.Now()
	bus.Close()
	if d := time.Since(start); d > closeDrain+time.Second {
		t.Errorf("close took %v", d)
	}
}

func TestAPIVersion(t *testing.T) {
	for _, v := range []string{"05.01", "06.00"} {
		if _, _, err := openFake(t, &fakeDevice{version: v}, gocan.Config{}, nil); err == nil || !strings.Contains(err.Error(), v) {
			t.Errorf("API %s: open = %v, want an unsupported version error", v, err)
		}
	}
}
