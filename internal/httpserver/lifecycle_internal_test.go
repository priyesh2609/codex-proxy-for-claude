package httpserver

import (
	"net/http"
	"testing"
	"time"
)

func TestRuntimeServerBoundsRequestReadsWithoutBoundingStreamingWrites(t *testing.T) {
	server := newRuntimeServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if server.ReadHeaderTimeout <= 0 || server.ReadTimeout <= server.ReadHeaderTimeout {
		t.Fatalf("read timeouts header=%s body=%s", server.ReadHeaderTimeout, server.ReadTimeout)
	}
	if server.ReadTimeout > time.Minute {
		t.Fatalf("request read timeout is not tightly bounded: %s", server.ReadTimeout)
	}
	if server.WriteTimeout != 0 {
		t.Fatalf("streaming response writes are bounded: %s", server.WriteTimeout)
	}
	if server.ReadHeaderTimeout != 10*time.Second || server.ReadTimeout != 30*time.Second || server.IdleTimeout != 2*time.Minute {
		t.Fatalf("timeouts = %s/%s/%s", server.ReadHeaderTimeout, server.ReadTimeout, server.IdleTimeout)
	}
	if server.MaxHeaderBytes != 1<<20 {
		t.Fatalf("MaxHeaderBytes = %d", server.MaxHeaderBytes)
	}
	if server.Protocols == nil || !server.Protocols.HTTP1() || server.Protocols.HTTP2() || server.Protocols.UnencryptedHTTP2() {
		t.Fatalf("protocols = %v, want HTTP/1.1 only", server.Protocols)
	}
	if server.TLSNextProto == nil || len(server.TLSNextProto) != 0 {
		t.Fatal("TLS ALPN HTTP/2 upgrade is not disabled")
	}
	if server.ErrorLog == nil {
		t.Fatal("server uses the unbounded default error log")
	}
}
