package httpserver

import (
	"net"
	"sync"
)

// limitListener takes a token before calling the underlying Accept, so at most
// cap(tokens) connections are ever accepted into Go; excess callers wait in
// the OS listen backlog. Each token is released exactly once, on connection
// Close or failed Accept, and Close unblocks a waiting Accept.
type limitListener struct {
	net.Listener
	tokens    chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newLimitListener(listener net.Listener, max int) *limitListener {
	return &limitListener{Listener: listener, tokens: make(chan struct{}, max), done: make(chan struct{})}
}

func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.tokens <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.tokens
		return nil, err
	}
	return &limitConn{Conn: conn, release: func() { <-l.tokens }}, nil
}

func (l *limitListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// CloseWrite forwards the half-close net/http uses for RST avoidance
// (closeWriteAndWait). After an early 401, 429, or 400 that leaves more than
// 256 KiB of request body unread, the server sends FIN and waits 500 ms before
// closing. Embedding only net.Conn hid *net.TCPConn.CloseWrite, so no FIN was
// sent and the close with unread data reset the connection: a client reading
// to EOF saw "connection reset by peer" after the response. It releases no
// token; the later Close still does, exactly once.
func (c *limitConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}
