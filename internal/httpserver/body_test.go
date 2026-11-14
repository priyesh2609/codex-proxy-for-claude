package httpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/provider"
)

type countingReader struct {
	reader    io.Reader
	reads     int
	delivered int
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.reads++
	n, err := c.reader.Read(p)
	c.delivered += n
	return n, err
}

func TestBodyViewSingleReadReadOnlyCloneAndZeroing(t *testing.T) {
	const payload = `{"model":"claude","messages":[]}`
	var retained *Body
	var underlying []byte
	handler := withBodyLimit(1024, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		view, ok := BodyFromContext(r.Context())
		if !ok || view.Len() != len(payload) {
			t.Fatalf("view = %v, %v", view, ok)
		}
		retained = view.(*Body)
		underlying = retained.buf[:cap(retained.buf)]
		first, _ := io.ReadAll(view.Reader())
		second, _ := io.ReadAll(view.Reader())
		if string(first) != payload || string(second) != payload {
			t.Fatalf("readers = %q %q", first, second)
		}
		clone := view.Clone()
		clone[0] = 'X' // a clone is caller-owned; the shared view is unchanged
		again, _ := io.ReadAll(view.Reader())
		if string(again) != payload {
			t.Fatalf("clone mutation reached the view: %q", again)
		}
		// The Task 8 r.Body bridge is gone: the context view is the only
		// source of the already-read body.
		if r.Body != http.NoBody {
			t.Fatalf("r.Body = %T, want http.NoBody", r.Body)
		}
		if leftover, _ := io.ReadAll(r.Body); len(leftover) != 0 {
			t.Fatalf("r.Body still carries %q", leftover)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	source := &countingReader{reader: strings.NewReader(payload)}
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", source)
	handler.ServeHTTP(httptest.NewRecorder(), request)

	// After the handler returns, the original buffer is zeroed and a retained
	// view exposes nothing.
	if !bytes.Equal(underlying, make([]byte, len(underlying))) {
		t.Fatal("original body buffer was not zeroed")
	}
	if retained.Len() != 0 || retained.Clone() != nil {
		t.Fatal("released view still exposes bytes")
	}
	if n, err := retained.Reader().Read(make([]byte, 8)); n != 0 || err != io.EOF {
		t.Fatalf("released reader = %d, %v", n, err)
	}
}

func TestBodyViewOversizeCancelAndPanicStillZero(t *testing.T) {
	var seen *Body
	handler := withBodyLimit(8, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("oversized body reached the handler")
	}))
	for _, declared := range []bool{true, false} {
		request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader("0123456789"))
		if !declared {
			request.ContentLength = -1
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("oversized declared=%v status = %d", declared, response.Code)
		}
	}

	panicking := withBodyLimit(64, nil, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		view, _ := BodyFromContext(r.Context())
		seen = view.(*Body)
		panic("boom")
	}))
	func() {
		defer func() { _ = recover() }()
		panicking.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader("secret")))
	}()
	if seen == nil || seen.Len() != 0 {
		t.Fatal("body view survived a handler panic")
	}
}

func TestBodyViewReadBoundedZeroesGrownBuffers(t *testing.T) {
	payload := bytes.Repeat([]byte("s"), 3000)
	buffer, err := readBounded(bytes.NewReader(payload), 4096, -1)
	if err != nil || !bytes.Equal(buffer, payload) {
		t.Fatalf("readBounded = %d bytes, %v", len(buffer), err)
	}
	if _, err := readBounded(bytes.NewReader(payload), 100, -1); err != errBodyTooLarge {
		t.Fatalf("over-limit error = %v", err)
	}
	exact, err := readBounded(bytes.NewReader(payload), 4096, int64(len(payload)))
	if err != nil || cap(exact) != len(payload)+1 {
		t.Fatalf("declared read allocated cap %d, %v", cap(exact), err)
	}
	// A declared 10 MiB with no bytes sent allocates at most 64 KiB.
	lying, _ := readBounded(bytes.NewReader(nil), 10<<20, 10<<20)
	if cap(lying) > initialBodyCapacity {
		t.Fatalf("declared length allocated %d bytes up front", cap(lying))
	}
}

// TestBodyViewOneOuterReadAndNoSecondFullCopy proves the protected body is
// read from the connection once, reaches the handler only as the context
// view (r.Body is http.NoBody), and that a handler streaming the view adds
// no second body-sized allocation.
func TestBodyViewOneOuterReadAndNoSecondFullCopy(t *testing.T) {
	payload := bytes.Repeat([]byte("p"), 4<<20)
	var viewed int
	var downstreamAllocated uint64
	handler := withBodyLimit(8<<20, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if r.Body != http.NoBody {
			t.Errorf("r.Body = %T", r.Body)
		}
		view, _ := BodyFromContext(r.Context())
		chunk := make([]byte, 32<<10)
		reader := view.Reader()
		for {
			n, err := reader.Read(chunk)
			viewed += n
			if err != nil {
				break
			}
		}
		runtime.ReadMemStats(&after)
		downstreamAllocated = after.TotalAlloc - before.TotalAlloc
		w.WriteHeader(http.StatusNoContent)
	}))
	source := &countingReader{reader: bytes.NewReader(payload)}
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", source)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || viewed != len(payload) {
		t.Fatalf("status=%d viewed=%d", response.Code, viewed)
	}
	if source.delivered != len(payload) {
		t.Fatalf("outer source delivered %d bytes, want exactly one read of %d", source.delivered, len(payload))
	}
	// The downstream side streams the shared view: its allocations stay far
	// below one body copy.
	if downstreamAllocated > uint64(len(payload))/4 {
		t.Fatalf("downstream allocated %d bytes for a %d-byte body: a second full copy exists", downstreamAllocated, len(payload))
	}
}

func TestBodyViewRedactsItsFormattedRepresentation(t *testing.T) {
	body := &Body{buf: []byte(`{"secret":"prompt"}`)}
	for _, formatted := range []string{fmt.Sprint(body), fmt.Sprintf("%v %+v %#v %s", body, body, body, body)} {
		if strings.Contains(formatted, "secret") || strings.Contains(formatted, "prompt") {
			t.Fatalf("body view formatted its content: %q", formatted)
		}
	}
}

// An empty protected POST arrives as http.NoBody with Content-Length 0, so
// withBodyLimit attaches no view. BodyFromContext must then return an untyped
// nil: a nil *Body boxed in the interface passes `view == nil` guards and
// panics on its first Len call.
func TestBodyFromContextWithoutBodyIsUntypedNil(t *testing.T) {
	if view, ok := BodyFromContext(context.Background()); ok || view != nil {
		t.Fatalf("BodyFromContext(no body) = %v, %v; want an untyped nil view", view, ok)
	}
	var seen provider.BodyView
	var seenOK, called bool
	handler := withBodyLimit(1024, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		seen, seenOK = BodyFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", nil)
	request.Body, request.ContentLength = http.NoBody, 0
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if !called || seenOK || seen != nil {
		t.Fatalf("empty POST: called=%v view=%v ok=%v; want an untyped nil view", called, seen, seenOK)
	}
}

// firstBufferReader records the first destination slice it is handed. With
// len(buffer)==0 on the first Read, that slice is the whole first allocation,
// so a test can inspect it after readBounded abandons or releases it.
type firstBufferReader struct {
	reader io.Reader
	first  []byte
}

func (f *firstBufferReader) Read(p []byte) (int, error) {
	if f.first == nil {
		f.first = p
	}
	return f.reader.Read(p)
}

type errAfterReader struct {
	data []byte
	err  error
}

func (e *errAfterReader) Read(p []byte) (int, error) {
	n := copy(p, e.data)
	e.data = e.data[n:]
	return n, e.err
}

// A 3000-byte body without Content-Length grows the buffer 512 -> 1024 ->
// 2048 -> 4096; every abandoned array is zeroed. Only the returned bytes and
// capacities were checked, so dropping the growth zeroing passed every test.
func TestBodyViewReadBoundedZeroesAbandonedBuffer(t *testing.T) {
	payload := bytes.Repeat([]byte("s"), 3000)
	source := &firstBufferReader{reader: bytes.NewReader(payload)}
	buffer, err := readBounded(source, 4096, -1)
	if err != nil || !bytes.Equal(buffer, payload) {
		t.Fatalf("readBounded = %d bytes, %v", len(buffer), err)
	}
	if len(source.first) != 512 {
		t.Fatalf("first buffer = %d bytes, want 512", len(source.first))
	}
	if !bytes.Equal(source.first, make([]byte, len(source.first))) {
		t.Fatalf("abandoned %d-byte buffer still holds body bytes", len(source.first))
	}
}

// Every early return of withBodyLimit zeroes the buffer it read (oversize
// without Content-Length, client cancellation, read error), not only the
// success path, whose zeroing was the only one a test observed.
func TestBodyViewErrorPathsZeroTheReadBuffer(t *testing.T) {
	handler := withBodyLimit(8, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("error path reached the handler")
	}))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name   string
		reader io.Reader
		ctx    context.Context
		status int
	}{
		{"oversize without Content-Length", bytes.NewReader([]byte("0123456789")), context.Background(), http.StatusBadRequest},
		{"canceled", bytes.NewReader([]byte("secret")), canceled, 499},
		{"read error", &errAfterReader{data: []byte("secret"), err: errors.New("connection reset")}, context.Background(), http.StatusBadRequest},
	} {
		source := &firstBufferReader{reader: tc.reader}
		request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", source).WithContext(tc.ctx)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.status || len(source.first) == 0 {
			t.Fatalf("%s: status = %d (want %d), reader called = %v", tc.name, response.Code, tc.status, len(source.first) != 0)
		}
		if !bytes.Equal(source.first, make([]byte, len(source.first))) {
			t.Fatalf("%s: buffer left holding body bytes: %q", tc.name, source.first)
		}
	}
}
