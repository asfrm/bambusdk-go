package mqtt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

func TestReportSnapshotsDuringMerge(t *testing.T) {
	client := NewPrinterMQTTClient("", "", "", "", 0, 0, 0, false, false)
	report := map[string]any{"print": map[string]any{
		"ams":         []any{map[string]any{"id": "0"}},
		"gcode_state": "IDLE",
	}}
	client.updateReport(nil, report)
	snapshot := client.Dump()
	report["print"].(map[string]any)["ams"].([]any)[0].(map[string]any)["id"] = "original changed"

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 100 {
			client.updateReport(nil, map[string]any{"print": map[string]any{"mc_percent": i}})
		}
	})
	for range 100 {
		printData := client.getPrintMap()
		printData["ams"].([]any)[0].(map[string]any)["id"] = "getter changed"
		client.getPrintValue("ams", nil).([]any)[0].(map[string]any)["id"] = "value changed"
		client.Dump()["print"].(map[string]any)["ams"].([]any)[0].(map[string]any)["id"] = "dump changed"
		if got := client.Dump()["print"].(map[string]any)["ams"].([]any)[0].(map[string]any)["id"]; got != "0" {
			t.Errorf("stored report changed: %v", got)
			break
		}
	}
	wg.Wait()
	if _, ok := snapshot["print"].(map[string]any)["mc_percent"]; ok {
		t.Error("later merge modified saved snapshot")
	}
}

type publishClient struct {
	paho.Client
	token     paho.Token
	published chan struct{}
}

func (c *publishClient) IsConnectionOpen() bool { return true }
func (c *publishClient) Disconnect(uint)        {}
func (c *publishClient) Publish(string, byte, bool, any) paho.Token {
	close(c.published)
	return c.token
}

type publishToken struct {
	paho.Token
	done chan struct{}
	err  error
}

func (t publishToken) Done() <-chan struct{} { return t.done }
func (t publishToken) Error() error          { return t.err }

func TestPublishOutcome(t *testing.T) {
	immediate := errors.New("publish write failed")
	for _, tc := range []struct {
		name      string
		complete  bool
		err       error
		want      error
		cancelled bool
	}{
		{name: "successful", complete: true},
		{name: "immediate error", complete: true, err: immediate, want: immediate},
		{name: "incomplete", want: context.DeadlineExceeded},
		{name: "before handoff", cancelled: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := publishToken{done: make(chan struct{}), err: tc.err}
			if tc.complete {
				close(token.done)
			}
			transport := &publishClient{token: token, published: make(chan struct{})}
			client := NewPrinterMQTTClientWithOptions("", "", "", "", 0, 0, 0, false, false, WithCommandTimeout(100*time.Millisecond))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			_, stop := context.WithCancel(context.Background())
			defer stop()
			client.session = &mqttSession{client: transport, cancel: stop}
			err := client.StartPrint3MFWithContext(ctx, "test.3mf", 1, false, nil, nil, false, "")
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if got := !client.GetLastCommandSent().IsZero(); got != (tc.want == nil) {
				t.Errorf("recorded successful publication = %v", got)
			}
			if tc.cancelled {
				select {
				case <-transport.published:
					t.Error("published after pre-cancellation")
				default:
				}
			}
			if !tc.complete && !tc.cancelled && !errors.Is(err, ErrPublishUncertain) {
				t.Errorf("incomplete publish must be uncertain: %v", err)
			}
		})
	}
}

func TestConnectClosesStalledMQTTHandshake(t *testing.T) {
	cert := &httptest.Server{Listener: tcpListener(t), Config: &http.Server{ReadHeaderTimeout: time.Second}}
	cert.StartTLS()
	defer cert.Close()
	listener := tls.NewListener(tcpListener(t), cert.TLS)
	port := listener.Addr().(*net.TCPAddr).Port
	received := make(chan struct{})
	closed := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			closed <- err
			return
		}
		defer conn.Close()
		// Withhold CONNACK after reading the beginning of CONNECT.
		if _, err := io.ReadFull(conn, make([]byte, 5)); err != nil {
			closed <- err
			return
		}
		close(received)
		_, err = io.Copy(io.Discard, conn)
		closed <- err
	}()
	client := NewPrinterMQTTClient("127.0.0.1", "", "test", "", port, 5, 0, false, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- client.ConnectWithContext(ctx) }()
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("connection never reached the listener")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("connect did not cancel")
	}
	select {
	case err := <-closed:
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not close the socket")
	}
}

func tcpListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) {
		t.Skip("TCP sockets are unavailable in this sandbox")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func TestConnectRejectsMismatchedDeviceIdentity(t *testing.T) {
	server := &httptest.Server{
		Listener: tcpListener(t),
		Config: &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("unexpected application data after failed verification")
		})},
	}
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	port := server.Listener.Addr().(*net.TCPAddr).Port
	client := NewPrinterMQTTClientWithOptions("127.0.0.1", "", "test", "", port, 2, 0, false, false,
		WithDeviceTrust(roots, "other-printer.invalid"))
	err := client.Connect()
	var verify *tls.CertificateVerificationError
	if !errors.As(err, &verify) {
		t.Fatalf("expected a certificate verification error, got %v", err)
	}
	var identity x509.HostnameError
	if !errors.As(err, &identity) {
		t.Fatalf("expected an identity mismatch, got %v", err)
	}
}

func TestAMSReportFreshness(t *testing.T) {
	c := NewPrinterMQTTClient("", "", "", "", 0, 0, 0, false, false)
	report := func(data map[string]any) { c.updateReport(nil, map[string]any{"print": data}) }
	report(map[string]any{"ams": map[string]any{
		"ams_exist_bits": "4",
		"ams": []any{map[string]any{"id": "2", "tray": []any{
			map[string]any{"id": "1", "n": "PLA", "tray_info_idx": "GFL99"},
		}}},
	}})
	hub, at := c.AMSSnapshot()
	if hub.AMSHub[2] == nil || hub.AMSHub[2].FilamentTrays[1] == nil {
		t.Fatal("snapshot missing reported tray")
	}
	report(map[string]any{"mc_percent": 10})
	if at.IsZero() || c.LastAMSReport() != at {
		t.Fatal("progress refreshed AMS")
	}
	report(map[string]any{"ams": nil})
	report(map[string]any{"mc_percent": 20})
	hub, at = c.AMSSnapshot()
	if !at.IsZero() || len(hub.AMSHub) != 0 {
		t.Fatal("removed AMS remained fresh")
	}
}

func TestManagedSessionDisablesAutoReconnect(t *testing.T) {
	c := NewPrinterMQTTClient("", "", "", "", 0, 0, 0, false, false)
	first := c.newSession()
	defer first.cancel()
	opts := first.client.OptionsReader()
	if !opts.AutoReconnect() {
		t.Fatal("default client no longer reconnects")
	}
	c.SetAutoReconnect(false)
	managed := c.newSession()
	defer managed.cancel()
	opts = managed.client.OptionsReader()
	if opts.AutoReconnect() {
		t.Fatal("managed client can replace its MQTT connection")
	}
}
