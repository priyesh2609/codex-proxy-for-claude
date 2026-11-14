package httpserver

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"time"
)

const (
	defaultReadHeaderTimeout     = 10 * time.Second
	defaultRequestReadTimeout    = 30 * time.Second
	defaultIdleTimeout           = 2 * time.Minute
	maxInboundHeaderBytes        = 1 << 20
	defaultMaxInboundConnections = 128
)

// newRuntimeServer serves HTTP/1.1 only: inbound HTTP/2 and h2c are disabled
// so one connection cannot carry concurrent pre-admission header blocks.
// There is deliberately no global WriteTimeout; streaming relies on per-write
// deadlines.
func newRuntimeServer(handler http.Handler) *http.Server {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       defaultRequestReadTimeout,
		IdleTimeout:       defaultIdleTimeout,
		MaxHeaderBytes:    maxInboundHeaderBytes,
		Protocols:         &protocols,
		TLSNextProto:      map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:          newServerErrorLogger(nil, nil),
	}
}

// ServeOptions tunes the runtime server; zero values select the defaults.
type ServeOptions struct {
	MaxInboundConnections int
	ServerErrors          ServerErrorSink
}

func Serve(ctx context.Context, listener net.Listener, handler http.Handler, shutdownTimeout time.Duration) error {
	return ServeWithOptions(ctx, listener, handler, shutdownTimeout, ServeOptions{})
}

func ServeWithOptions(ctx context.Context, listener net.Listener, handler http.Handler, shutdownTimeout time.Duration, options ServeOptions) error {
	maxConnections := options.MaxInboundConnections
	if maxConnections <= 0 {
		maxConnections = defaultMaxInboundConnections
	}
	listener = newLimitListener(listener, maxConnections)
	server := newRuntimeServer(handler)
	server.ErrorLog = newServerErrorLogger(options.ServerErrors, nil)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(listener)
	}()

	select {
	case err := <-serveDone:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		// Serve stopped on its own (e.g. a permanent accept error): close
		// every tracked connection so no handler outlives the caller's
		// teardown of the coordinator, transports, and data-dir lock.
		_ = server.Close()
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return err
		}
		err := <-serveDone
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
