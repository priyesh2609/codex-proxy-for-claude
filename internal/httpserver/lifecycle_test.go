package httpserver_test

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/httpserver"
)

func TestServeShutsDownWhenContextIsCanceled(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- httpserver.Serve(ctx, listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}), time.Second)
	}()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}

	connection, err := net.DialTimeout("tcp", listener.Addr().String(), 100*time.Millisecond)
	if err == nil {
		_ = connection.Close()
		t.Fatal("listener still accepts connections after shutdown")
	}
	if !errors.Is(err, net.ErrClosed) {
		var opErr *net.OpError
		if !errors.As(err, &opErr) {
			t.Fatalf("dial error = %v", err)
		}
	}
}

func TestRuntimeServerRefusesH2CPriorKnowledge(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = httpserver.ServeWithOptions(ctx, listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}), time.Second, httpserver.ServeOptions{MaxInboundConnections: 4})
	}()
	conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 64)
	n, _ := conn.Read(reply)
	// An HTTP/2 server would answer with a binary SETTINGS frame; an
	// HTTP/1.1-only server answers with an HTTP/1.1 error or closes.
	if n > 0 && !strings.HasPrefix(string(reply[:n]), "HTTP/1.1 ") {
		t.Fatalf("h2c prior-knowledge preface was accepted: %q", reply[:n])
	}
}

// ServeWithOptions installs the inbound connection limit (a token before
// Accept): with a limit of one, a second connection waits in the backlog
// while the first stays open and is served once the first closes. Nothing
// guarded this wiring; without it net/http accepts any number of
// connections, each with a 1 MiB header allowance outside the section 11.1
// envelope.
func TestServeWithOptionsLimitsInboundConnections(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = httpserver.ServeWithOptions(ctx, listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}), time.Second, httpserver.ServeOptions{MaxInboundConnections: 1})
	}()
	request := func(conn net.Conn, wait time.Duration) (string, error) {
		_ = conn.SetDeadline(time.Now().Add(wait))
		if _, err := conn.Write([]byte("GET /health HTTP/1.1\r\nHost: local\r\n\r\n")); err != nil {
			return "", err
		}
		return bufio.NewReader(conn).ReadString('\n')
	}
	first, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if line, err := request(first, 2*time.Second); err != nil || !strings.HasPrefix(line, "HTTP/1.1 204") {
		t.Fatalf("first connection: %q %v", line, err)
	}
	second, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if line, err := request(second, 300*time.Millisecond); err == nil {
		t.Fatalf("second connection served while the only token is held: %q", line)
	}
	_ = first.Close()
	_ = second.SetDeadline(time.Now().Add(2 * time.Second))
	if line, err := bufio.NewReader(second).ReadString('\n'); err != nil || !strings.HasPrefix(line, "HTTP/1.1 204") {
		t.Fatalf("second connection after the first closed: %q %v", line, err)
	}
}
