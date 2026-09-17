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
}
