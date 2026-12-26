package ftp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestUploadCancellationClosesControlAndData(t *testing.T) {
	control := listenLocal(t)
	passive := listenLocal(t)
	cert := &httptest.Server{Listener: listenLocal(t), Config: &http.Server{ReadHeaderTimeout: time.Second}}
	cert.StartTLS()
	defer cert.Close()

	started := make(chan struct{})
	dataDone := make(chan error, 1)
	controlDone := make(chan error, 1)
	go func() {
		conn, err := passive.Accept()
		if err != nil {
			dataDone <- err
			return
		}
		defer conn.Close()
		conn = tls.Server(conn, cert.TLS)
		_, err = io.ReadFull(conn, make([]byte, 3))
		if err != nil {
			dataDone <- err
			return
		}
		close(started)
		_, err = io.Copy(io.Discard, conn)
		dataDone <- err
	}()
	go func() {
		controlDone <- serveUpload(control, cert.TLS, passive.Addr().(*net.TCPAddr).Port)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader := io.MultiReader(strings.NewReader("3mf"), zeroReader{})
	client := NewPrinterFTPClient("127.0.0.1", "", "", control.Addr().(*net.TCPAddr).Port)
	uploadDone := make(chan error, 1)
	go func() {
		_, err := client.UploadFileWithContext(ctx, reader, "test.3mf")
		uploadDone <- err
	}()
	select {
	case <-started:
	case err := <-uploadDone:
		t.Fatalf("upload ended before data transfer: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("data transfer did not begin")
	}
	cancel()
	select {
	case err := <-uploadDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upload did not cancel")
	}
	for name, done := range map[string]<-chan error{"control": controlDone, "data": dataDone} {
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("%s connection: %v", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s connection remained open", name)
		}
	}
}

type zeroReader struct{}

func (zeroReader) Read(buffer []byte) (int, error) {
	clear(buffer)
	return len(buffer), nil
}

func listenLocal(t *testing.T) net.Listener {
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

func serveUpload(listener net.Listener, config *tls.Config, passivePort int) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	conn = tls.Server(conn, config)
	if _, err := fmt.Fprint(conn, "220 test printer\r\n"); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		command, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		var reply string
		switch command {
		case "USER":
			reply = "230 logged in"
		case "FEAT":
			reply = "500 feature listing disabled"
		case "TYPE", "PBSZ", "PROT":
			reply = "200 OK"
		case "EPSV":
			reply = fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", passivePort)
		case "STOR":
			reply = "150 starting transfer"
		default:
			return fmt.Errorf("unexpected FTP command %q", command)
		}
		if _, err := fmt.Fprintf(conn, "%s\r\n", reply); err != nil {
			return err
		}
	}
}
