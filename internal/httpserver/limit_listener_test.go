package httpserver

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestLimitListenerTokenBeforeAcceptReleaseOnceAndShutdown(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	limited := newLimitListener(inner, 1)
	defer limited.Close()
	client, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	first, err := limited.Accept()
	if err != nil {
		t.Fatal(err)
	}
	// With the single token held, the next Accept must block without taking
	// a second connection into Go.
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := limited.Accept()
		if err == nil {
			accepted <- conn
		}
		close(accepted)
	}()
	second, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	select {
	case <-accepted:
		t.Fatal("accepted beyond the connection limit")
	case <-time.After(150 * time.Millisecond):
	}
	_ = first.Close()
	_ = first.Close() // double close releases the token once
	select {
	case conn := <-accepted:
		if conn == nil {
			t.Fatal("blocked Accept failed after release")
		}
		_ = conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("token was not released on Close")
	}
	if len(limited.tokens) != 0 {
		t.Fatalf("tokens held = %d after double close", len(limited.tokens))
	}

	blocker := newLimitListener(inner, 1)
	blocker.tokens <- struct{}{}
	done := make(chan error, 1)
	go func() { _, err := blocker.Accept(); done <- err }()
	_ = blocker.Close()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after Close = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not unblock a waiting Accept")
	}
}

type failingListener struct{ net.Listener }

func (failingListener) Accept() (net.Conn, error) { return nil, errors.New("accept failed") }

func TestLimitListenerFailedAcceptReleasesToken(t *testing.T) {
	limited := newLimitListener(failingListener{}, 1)
	for range 3 {
		if _, err := limited.Accept(); err == nil {
			t.Fatal("failed Accept returned a connection")
		}
	}
	if len(limited.tokens) != 0 {
		t.Fatal("failed Accept leaked its token")
	}
}

// net/http half-closes (FIN) through CloseWrite before its RST-avoidance wait
// after an early reply that leaves request-body bytes unread. The wrapper must
// forward it to the TCP connection; it used to hide it, so those replies
// ended in a reset instead of an orderly EOF.
func TestLimitConnForwardsCloseWrite(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	limited := newLimitListener(inner, 1)
	defer limited.Close()
	client, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	accepted, err := limited.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	half, ok := accepted.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("accepted connection hides CloseWrite")
	}
	if err := half.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := client.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("client read after CloseWrite = %d, %v; want 0, EOF", n, err)
	}
}
