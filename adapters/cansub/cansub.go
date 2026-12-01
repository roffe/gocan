// Package cansub drives the CSS Electronics CANsub.2 and CANsub.4 (USB or
// Ethernet) through the device's REST and WebSocket API, without a vendor
// driver. Importing the package registers the "CANsub" adapter.
//
// cfg.Port is the device address, `<id>-usb.local`, `<id>-eth.local` or an
// IPv4 address, optionally followed by `@<channel>` (default 1, i.e. CAN1),
// e.g. "192.168.1.10@2". The device is verified against the CANsub root
// certificate; when connecting by IP address only the certificate chain can
// be checked, as the device certificate names its hostnames.
//
// Open configures the channel over REST (bit timing from cfg.CANRate, one
// hardware filter per cfg.CANFilter ID, or accept-all) and connects the
// channel WebSocket, which opens the CAN channel. Send returns once the
// device acknowledges that the frame went out on the bus. Close discards
// frames the device could not transmit and closes the channel.
package cansub

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	gocan "github.com/roffe/gocan/v2"
)

func init() {
	gocan.Register(gocan.AdapterInfo{
		Name:               "CANsub",
		Description:        "CSS Electronics CANsub, port <address>[@<channel>]",
		RequiresSerialPort: true,
		Capabilities:       gocan.Capabilities{HSCAN: true},
		New:                New,
	})
}

const (
	apiVersion   = "05.00"
	netTimeout   = 3 * time.Second
	txAckTimeout = time.Second            // a classic frame takes at most a few ms on the bus
	closeDrain   = 250 * time.Millisecond // before queued frames are discarded on Close
)

// keepAlive detects a dead link (pulled cable) in about 11 s: the device
// answers no WebSocket pings, so TCP keepalive stands in for them.
var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 3}

// rootCert is the CANsub root certificate (also in the CANsub documentation).
const rootCert = `-----BEGIN CERTIFICATE-----
MIIBkDCCATegAwIBAgIUXNdJNtJWKeOF1jo//9d5b4ogt8MwCgYIKoZIzj0EAwIw
FjEUMBIGA1UEAwwLQ0FOc3ViIHJvb3QwHhcNMjYwNDIxMDQ1NDQwWhcNNDYwNDE2
MDQ1NDQwWjAWMRQwEgYDVQQDDAtDQU5zdWIgcm9vdDBZMBMGByqGSM49AgEGCCqG
SM49AwEHA0IABE/d9+b3ev4iv6R2K75IE+V+6Tiy7F0FZCOfh/XgcUDrHjGRFdG1
HM7g77ca+yBXebiZOLAhSaDgVghdF4nCLy6jYzBhMB0GA1UdDgQWBBQLrD8RSEnY
1TuXPi9/acQRBcMD9zAfBgNVHSMEGDAWgBQLrD8RSEnY1TuXPi9/acQRBcMD9zAP
BgNVHRMBAf8EBTADAQH/MA4GA1UdDwEB/wQEAwICBDAKBggqhkjOPQQDAgNHADBE
AiAknEW1MJy1PUO5I8T94ruNSqoFJ0aqrBXM8qBSEmWYhQIgc1wRS3jTucldvwKZ
yXf3o3Cmm+ebthFrKw7Bk5LtbkY=
-----END CERTIFICATE-----
`

// roots verifies the device; tests replace it.
var roots = func() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(rootCert))
	return pool
}()

// CANsub is the adapter for one channel of a CSS Electronics CANsub, created
// by New through gocan.Open with the "CANsub" adapter name.
type CANsub struct {
	cfg     gocan.Config
	host    string // hostname or IP, with ":port" if not 443
	channel int
	nominal timing

	bus      *gocan.Bus
	http     *http.Client
	ws       *websocket.Conn
	readDone chan struct{}
	closing  chan struct{}
	txAck    chan struct{} // one per transmit acknowledgement from the device

	closeOnce sync.Once
	txBuf     []byte // Send's encoded frame, reused; the Bus serializes Send
}

// New returns a CANsub adapter for cfg.Port, `<address>[@<channel>]`, with
// the bit rate cfg.CANRate (kbit/s). It does not connect; Open does.
func New(cfg gocan.Config) (gocan.Adapter, error) {
	address, channel, found := strings.Cut(cfg.Port, "@")
	if address == "" {
		return nil, errors.New("cansub: no device address, set the port to <address>[@<channel>]")
	}
	ch := 1
	if found {
		var err error
		if ch, err = strconv.Atoi(channel); err != nil || ch < 1 {
			return nil, fmt.Errorf("cansub: invalid channel %q", channel)
		}
	}
	nominal, err := nominalTiming(cfg.CANRate * 1000)
	if err != nil {
		return nil, err
	}
	return &CANsub{cfg: cfg, host: address, channel: ch, nominal: nominal}, nil
}

// tlsConfig verifies the device against roots. The device certificate names
// <id>-usb.local and <id>-eth.local, so for an IP address only the chain is
// verified.
func tlsConfig(host string) *tls.Config {
	if net.ParseIP(host) == nil {
		return &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12}
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // replaced by VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("cansub: no device certificate")
			}
			intermediates := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				intermediates.AddCert(c)
			}
			_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates})
			return err
		},
	}
}

func (c *CANsub) Open(ctx context.Context, bus *gocan.Bus) error {
	c.bus = bus
	hostname, port, err := net.SplitHostPort(c.host)
	if err != nil {
		hostname, port = c.host, "443"
	}
	// Resolve once: mDNS (.local) lookups can be slow.
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", hostname)
	if err != nil {
		return fmt.Errorf("cansub: resolve %s: %w", hostname, err)
	}
	ipAddr := net.JoinHostPort(ips[0].String(), port)
	dialer := &net.Dialer{Timeout: netTimeout, KeepAliveConfig: keepAlive}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, ipAddr)
	}
	tlsCfg := tlsConfig(hostname)
	c.http = &http.Client{
		Timeout:   netTimeout,
		Transport: &http.Transport{DialContext: dial, TLSClientConfig: tlsCfg},
	}

	if err := c.configure(ctx); err != nil {
		c.http.CloseIdleConnections()
		return err
	}

	wsDialer := websocket.Dialer{NetDialContext: dial, TLSClientConfig: tlsCfg, HandshakeTimeout: netTimeout}
	ws, _, err := wsDialer.DialContext(ctx, fmt.Sprintf("wss://%s/api/can/%d/ws", c.host, c.channel), nil)
	if err != nil {
		c.http.CloseIdleConnections()
		return fmt.Errorf("cansub: open channel %d: %w", c.channel, err)
	}
	c.ws = ws
	c.readDone = make(chan struct{})
	c.closing = make(chan struct{})
	c.txAck = make(chan struct{}, 1)
	bus.Emit(gocan.Event{Type: gocan.EventTypeInfo, Details: fmt.Sprintf("CANsub %s channel %d open", c.host, c.channel)})
	go c.readLoop(ctx)
	context.AfterFunc(ctx, func() { c.Close() })
	return nil
}

// configure checks the API version and that the channel is free, replaces
// filters and periodic transmissions left by a previous client and sets the
// bit timing.
func (c *CANsub) configure(ctx context.Context) error {
	var version string
	if err := c.api(ctx, http.MethodGet, "/version", nil, &version); err != nil {
		return err
	}
	if version != apiVersion { // major.minor: the API can change between minor versions
		return fmt.Errorf("cansub: unsupported API version %q (need %s)", version, apiVersion)
	}
	ch := fmt.Sprintf("/can/%d", c.channel)
	var status struct{ State string }
	if err := c.api(ctx, http.MethodGet, ch, nil, &status); err != nil {
		return err
	}
	if status.State != "stopped" {
		return fmt.Errorf("cansub: channel %d cannot be opened (state: %s), is another client connected?", c.channel, status.State)
	}

	for _, kind := range []string{"filter", "transmit"} {
		var ids []int
		if err := c.api(ctx, http.MethodGet, ch+"/"+kind, nil, &ids); err != nil {
			return err
		}
		for _, id := range ids {
			if err := c.api(ctx, http.MethodDelete, fmt.Sprintf("%s/%s/%d", ch, kind, id), nil, nil); err != nil {
				return err
			}
		}
	}
	type filter struct {
		Extended bool   `json:"is_extended"`
		Range    bool   `json:"is_range"`
		F1       uint32 `json:"f1"`
		F2       uint32 `json:"f2"`
	}
	filters := []filter{{}, {Extended: true}} // accept all
	if len(c.cfg.CANFilter) > 0 {
		mask := uint32(0x7FF)
		if c.cfg.UseExtendedID {
			mask = 0x1FFFFFFF
		}
		filters = filters[:0]
		for _, id := range c.cfg.CANFilter {
			filters = append(filters, filter{Extended: c.cfg.UseExtendedID, F1: id, F2: mask})
		}
	}
	for _, f := range filters {
		if err := c.api(ctx, http.MethodPost, ch+"/filter", f, nil); err != nil {
			return err
		}
	}

	phy := map[string]any{
		"listen_only":   false,
		"auto_reset":    true,
		"error_frames":  false,
		"tx_ack_frames": true, // Send waits for these
		"timing":        c.nominal,
		"timing_data":   dataTiming,
	}
	return c.api(ctx, http.MethodPut, ch+"/phy", phy, nil)
}

// api performs a REST request under /api, decoding a JSON reply into out.
func (c *CANsub) api(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+c.host+"/api"+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("cansub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("cansub: %s %s: %s", method, path, resp.Status)
	}
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("cansub: %s %s: %w", method, path, err)
	}
	return nil
}

func (c *CANsub) readLoop(ctx context.Context) {
	defer close(c.readDone)
	var dec decoder
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			select {
			case <-c.closing: // our close was confirmed (or aborted)
			default:
				if ctx.Err() == nil {
					c.bus.Fatal(fmt.Errorf("cansub: channel %d: %w", c.channel, err))
				}
			}
			return
		}
		if err := dec.decode(data, c.bus.Deliver, c.acked); err != nil {
			c.bus.Emit(gocan.Event{Type: gocan.EventTypeWarning, Details: err.Error()})
		}
	}
}

// acked records a transmit acknowledgement for Send.
func (c *CANsub) acked() {
	select {
	case c.txAck <- struct{}{}:
	default:
	}
}

// Send writes one frame to the device and returns once the device reports
// it transmitted on the bus. A write failure ends the bus: the connection is
// unusable after it.
func (c *CANsub) Send(ctx context.Context, f gocan.Frame) error {
	select { // drop a stale acknowledgement so we wait for this frame's
	case <-c.txAck:
	default:
	}
	c.ws.SetWriteDeadline(time.Now().Add(netTimeout))
	c.txBuf = appendHDLC(c.txBuf[:0], f)
	if err := c.ws.WriteMessage(websocket.BinaryMessage, c.txBuf); err != nil {
		err = fmt.Errorf("cansub: send: %w", err)
		c.bus.Fatal(err)
		return err
	}
	timer := time.NewTimer(txAckTimeout)
	defer timer.Stop()
	select {
	case <-c.txAck:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-c.readDone:
		return errors.New("cansub: connection closed")
	case <-timer.C:
		return errors.New("cansub: frame not acknowledged on the bus (no other node, or wrong bit rate?)")
	}
}

// Close closes the channel. Send has waited for every frame that went out, so
// frames still queued on the device after closeDrain cannot be transmitted
// (no other node on the bus) and are discarded.
func (c *CANsub) Close() error {
	c.closeOnce.Do(func() {
		if c.ws == nil {
			return
		}
		defer c.http.CloseIdleConnections()
		close(c.closing)
		msg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		if err := c.ws.WriteControl(websocket.CloseMessage, msg, time.Now().Add(netTimeout)); err == nil {
			select {
			case <-c.readDone:
			case <-time.After(closeDrain):
				ctx, cancel := context.WithTimeout(context.Background(), netTimeout)
				c.api(ctx, http.MethodDelete, fmt.Sprintf("/can/%d/ws", c.channel), nil, nil)
				cancel()
				select {
				case <-c.readDone:
				case <-time.After(netTimeout):
				}
			}
		}
		c.ws.Close()
		<-c.readDone
	})
	return nil
}
