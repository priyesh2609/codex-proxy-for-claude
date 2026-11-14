package anthropictransport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"unicode/utf8"

	"codex-proxy-for-claude/internal/provider"
)

// Models serves native discovery (its own dedicated capacity pool) and
// native model detail (the native provider pool).
type Models struct {
	client    *Client
	discovery provider.CapacityPool
	native    provider.CapacityPool
}

// NewModels wires the discovery and native pools, which must be distinct;
// NewNative enforces that for the composed runtime. Neither discovery nor
// detail ever forwards a local cdx_ proxy key to Anthropic.
func NewModels(client *Client, discovery, native provider.CapacityPool) *Models {
	return &Models{client: client, discovery: discovery, native: native}
}

// Discover performs one bounded native model-list request through the closed
// internal header builder. It never writes a response.
func (m *Models) Discover(ctx context.Context, r *http.Request) (res provider.DiscoveryResult) {
	reason, requestID := "", ""
	defer func() {
		if m.client != nil {
			m.client.report(Report{Operation: OpDiscovery, Result: string(res.Status), Reason: reason, UpstreamRequestID: requestID})
		}
	}()
	if m.client == nil || m.discovery == nil || r == nil {
		reason = "contract"
		return provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityExhausted}
	}
	token, capacity := m.discovery.Acquire(ctx)
	switch {
	case capacity == provider.CapacityCanceled:
		reason = "capacity"
		return provider.DiscoveryResult{Status: provider.DiscoveryCanceled, Capacity: capacity}
	case capacity != provider.CapacityAcquired || token == nil:
		reason = "capacity"
		return provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityExhausted}
	}
	// The slot is released on every path, including a panic, until its
	// ownership transfers to the returned Catalog.
	owned := true
	defer func() {
		if owned {
			token.Release()
		}
	}()
	catalog, why, id := m.fetch(ctx, r)
	reason, requestID = why, id
	if catalog == nil {
		if ctx.Err() != nil {
			return provider.DiscoveryResult{Status: provider.DiscoveryCanceled, Capacity: capacity}
		}
		return provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: capacity}
	}
	catalog.token, owned = token, false
	return provider.DiscoveryResult{Status: provider.DiscoveryNative, Capacity: capacity, Catalog: catalog}
}

// fetch returns a validated catalogue, or nil with a closed reason.
func (m *Models) fetch(parent context.Context, r *http.Request) (*Catalog, string, string) {
	c := m.client
	header, err := internalRequestHeaders(stripLocalCredentials(r.Header))
	if err != nil {
		return nil, "request_headers", ""
	}
	ctx, cancel := context.WithTimeout(parent, c.opts.DiscoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.upstreamURL("/v1/models", "", "limit=1000").String(), nil)
	if err != nil {
		return nil, "request", ""
	}
	req.Header = header
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "transport", ""
	}
	defer resp.Body.Close()
	requestID := sanitizeRequestID(resp.Header.Get("Request-Id"))
	budget := metadataBudget{limit: MaxResponseMetadataBytes}
	if !budget.addFields(resp.Header) || !budget.addTrailerNames(resp.Trailer) {
		return nil, "metadata", requestID
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "status", requestID
	}
	if !identityEncoded(resp.Header) {
		return nil, "encoding", requestID
	}
	body, why := readBounded(resp.Body, c.opts.DiscoveryMaxBodyBytes, resp.ContentLength)
	if why != "" {
		return nil, why, requestID
	}
	if !budget.addFields(resp.Trailer) {
		zeroed(body)
		return nil, "metadata", requestID
	}
	spans, ok := parseDiscovery(body, c.opts.DiscoveryMaxModels)
	if !ok {
		zeroed(body)
		return nil, "invalid", requestID
	}
	return &Catalog{body: body, spans: spans}, "", requestID
}

// readBounded reads at most limit bytes into one buffer, zeroing every
// abandoned array; it never decodes content encodings.
func readBounded(r io.Reader, limit, hint int64) ([]byte, string) {
	if hint > limit {
		return nil, "overflow"
	}
	size := int64(4096)
	if hint >= 0 {
		size = hint + 1
	}
	if size > limit+1 {
		size = limit + 1
	}
	buf := make([]byte, 0, size)
	for {
		if len(buf) == cap(buf) {
			if int64(cap(buf)) > limit {
				zeroed(buf)
				return nil, "overflow"
			}
			next := min(2*int64(cap(buf)), limit+1)
			nb := make([]byte, len(buf), next)
			copy(nb, buf)
			zeroed(buf)
			buf = nb
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if int64(len(buf)) > limit {
			zeroed(buf)
			return nil, "overflow"
		}
		if err == io.EOF {
			return buf, ""
		}
		if err != nil {
			zeroed(buf)
			return nil, "transport"
		}
	}
}

// ServeDetail relays one native model-detail response unchanged. It
// acquires exactly one native provider slot and no transition observer.
func (m *Models) ServeDetail(ctx context.Context, w http.ResponseWriter, r *http.Request, model string) provider.RelayResult {
	if m.client == nil || m.native == nil || r == nil {
		return contractFailure(w, m.client, OpDetail)
	}
	if !provider.ValidModelID(model) || model == "." || model == ".." {
		writeLocalError(w, http.StatusBadRequest, "invalid_request_error", "invalid model")
		return provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: http.StatusBadRequest}
	}
	return m.client.serveNative(ctx, w, withoutLocalCredentials(r), m.native, relaySpec{
		Operation: OpDetail, Method: http.MethodGet,
		Path: "/v1/models/" + model, RawPath: "/v1/models/" + url.PathEscape(model),
		RawQuery: r.URL.RawQuery,
	})
}

// Catalog is the owned native catalogue returned by Discover: the retained
// discovery body plus sorted offset/length spans into it. It holds the
// discovery slot until Release.
type Catalog struct {
	body  []byte
	spans []span
	token provider.CapacityToken
	once  sync.Once
}

// span locates one record and its ID inside the retained body (16 bytes).
type span struct{ idOff, idLen, recOff, recLen int32 }

func (c *Catalog) Len() int { return len(c.spans) }

// Range yields borrowed ID and raw record spans in ascending raw UTF-8 ID
// order; the spans are capacity-limited and valid only until Release.
func (c *Catalog) Range(yield func(id, record []byte) bool) {
	for _, sp := range c.spans {
		idEnd, recEnd := sp.idOff+sp.idLen, sp.recOff+sp.recLen
		if !yield(c.body[sp.idOff:idEnd:idEnd], c.body[sp.recOff:recEnd:recEnd]) {
			return
		}
	}
}

// Release zeroes the retained body and then releases the discovery slot,
// exactly once.
func (c *Catalog) Release() {
	c.once.Do(func() {
		zeroed(c.body)
		c.body, c.spans = nil, nil
		if c.token != nil {
			c.token.Release()
			c.token = nil
		}
	})
}

// idRef is an optional first_id/last_id member.
type idRef struct {
	present, null bool
	value         []byte
}

// parseDiscovery validates the closed upstream root envelope and returns the
// record spans sorted by raw ID bytes. Any violation rejects the whole body.
func parseDiscovery(b []byte, maxModels int) ([]span, bool) {
	s := &jscan{b: b}
	var spans []span
	var seen [4]bool
	var hasMore bool
	var first, last idRef
	ok := s.object(0, func(key []byte, escaped bool) bool {
		idx := -1
		for i, name := range [...]string{"data", "has_more", "first_id", "last_id"} {
			if keyIs(key, escaped, name) {
				idx = i
			}
		}
		if idx >= 0 {
			if seen[idx] {
				return false
			}
			seen[idx] = true
		}
		switch idx {
		case 0:
			var ok bool
			spans, ok = s.records(maxModels)
			return ok
		case 1:
			if s.literal("false") {
				return true
			}
			hasMore = true
			return s.literal("true")
		case 2:
			var ok bool
			first, ok = s.optionalID()
			return ok
		case 3:
			var ok bool
			last, ok = s.optionalID()
			return ok
		}
		return s.value(1)
	}) && s.end()
	if !ok || !seen[0] || !seen[1] || hasMore {
		return nil, false
	}
	idOf := func(sp span) []byte { return b[sp.idOff : sp.idOff+sp.idLen] }
	if len(spans) == 0 {
		if (first.present && !first.null) || (last.present && !last.null) {
			return nil, false
		}
		return spans, true
	}
	if (first.present && !first.null && !bytes.Equal(first.value, idOf(spans[0]))) ||
		(last.present && !last.null && !bytes.Equal(last.value, idOf(spans[len(spans)-1]))) {
		return nil, false
	}
	slices.SortFunc(spans, func(x, y span) int { return bytes.Compare(idOf(x), idOf(y)) })
	for i := 1; i < len(spans); i++ {
		if bytes.Equal(idOf(spans[i-1]), idOf(spans[i])) {
			return nil, false
		}
	}
	return spans, true
}

func (s *jscan) records(maxModels int) ([]span, bool) {
	s.ws()
	if !s.consume('[') {
		return nil, false
	}
	spans := make([]span, 0, min(maxModels, 64))
	s.ws()
	if s.consume(']') {
		return spans, true
	}
	for {
		if len(spans) >= maxModels {
			return nil, false
		}
		sp, ok := s.record()
		if !ok {
			return nil, false
		}
		spans = append(spans, sp)
		s.ws()
		if s.consume(',') {
			continue
		}
		return spans, s.consume(']')
	}
}

// record scans one native record object with exactly one unescaped,
// valid, nonempty string id; other members stay in place, unparsed.
func (s *jscan) record() (span, bool) {
	s.ws()
	start := s.i
	idStart, idEnd, seenID := 0, 0, false
	ok := s.object(2, func(key []byte, escaped bool) bool {
		if !keyIs(key, escaped, "id") {
			return s.value(3)
		}
		if seenID {
			return false
		}
		seenID = true
		s.ws()
		vs, ve, esc, ok := s.str()
		idStart, idEnd = vs, ve
		return ok && !esc && validIDBytes(s.b[vs:ve])
	})
	if !ok || !seenID {
		return span{}, false
	}
	return span{int32(idStart), int32(idEnd - idStart), int32(start), int32(s.i - start)}, true
}

func (s *jscan) optionalID() (idRef, bool) {
	if s.literal("null") {
		return idRef{present: true, null: true}, true
	}
	s.ws()
	start, end, esc, ok := s.str()
	if !ok {
		return idRef{}, false
	}
	value := s.b[start:end]
	if esc {
		decoded, ok := decodeKey(value)
		if !ok {
			return idRef{}, false
		}
		value = []byte(decoded)
	}
	return idRef{present: true, value: value}, validIDBytes(value)
}

// validIDBytes mirrors provider.ValidModelID without converting to string.
func validIDBytes(id []byte) bool {
	if len(id) == 0 || len(id) > provider.MaxModelIDBytes || !utf8.Valid(id) ||
		len(bytes.TrimSpace(id)) == 0 {
		return false
	}
	for _, r := range string(id) {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
	}
	return true
}

// ---- bounded JSON span scanner ----

const maxJSONDepth = 64

// jscan validates JSON in place without materializing values; only
// escaped object keys are decoded, since they are compared.
type jscan struct {
	b []byte
	i int
}

func (s *jscan) ws() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\n', '\r':
			s.i++
		default:
			return
		}
	}
}

func (s *jscan) consume(c byte) bool {
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

func (s *jscan) end() bool {
	s.ws()
	return s.i == len(s.b)
}

func (s *jscan) literal(lit string) bool {
	s.ws()
	if bytes.HasPrefix(s.b[s.i:], []byte(lit)) {
		s.i += len(lit)
		return true
	}
	return false
}

// str scans one string at the cursor, returning its content span.
func (s *jscan) str() (start, end int, escaped, ok bool) {
	if !s.consume('"') {
		return 0, 0, false, false
	}
	start = s.i
	for s.i < len(s.b) {
		c := s.b[s.i]
		switch {
		case c == '"':
			end = s.i
			s.i++
			return start, end, escaped, true
		case c == '\\':
			escaped = true
			s.i++
			if s.i >= len(s.b) {
				return 0, 0, false, false
			}
			switch s.b[s.i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				s.i++
			case 'u':
				if s.i+4 >= len(s.b) {
					return 0, 0, false, false
				}
				for k := 1; k <= 4; k++ {
					if !isHex(s.b[s.i+k]) {
						return 0, 0, false, false
					}
				}
				s.i += 5
			default:
				return 0, 0, false, false
			}
		case c < 0x20:
			return 0, 0, false, false
		case c < utf8.RuneSelf:
			s.i++
		default:
			r, size := utf8.DecodeRune(s.b[s.i:])
			if r == utf8.RuneError && size <= 1 {
				return 0, 0, false, false
			}
			s.i += size
		}
	}
	return 0, 0, false, false
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func (s *jscan) digits() bool {
	start := s.i
	for s.i < len(s.b) && isDigit(s.b[s.i]) {
		s.i++
	}
	return s.i > start
}

func (s *jscan) number() (start, end int, ok bool) {
	start = s.i
	s.consume('-')
	switch {
	case s.consume('0'):
	case s.i < len(s.b) && s.b[s.i] >= '1' && s.b[s.i] <= '9':
		s.digits()
	default:
		return 0, 0, false
	}
	if s.consume('.') && !s.digits() {
		return 0, 0, false
	}
	if s.consume('e') || s.consume('E') {
		if !s.consume('+') {
			s.consume('-')
		}
		if !s.digits() {
			return 0, 0, false
		}
	}
	return start, s.i, true
}

// object scans one object; member parses each value with the cursor after
// the colon.
func (s *jscan) object(depth int, member func(key []byte, escaped bool) bool) bool {
	if depth > maxJSONDepth {
		return false
	}
	s.ws()
	if !s.consume('{') {
		return false
	}
	s.ws()
	if s.consume('}') {
		return true
	}
	for {
		s.ws()
		start, end, escaped, ok := s.str()
		if !ok {
			return false
		}
		s.ws()
		if !s.consume(':') || !member(s.b[start:end], escaped) {
			return false
		}
		s.ws()
		if s.consume(',') {
			continue
		}
		return s.consume('}')
	}
}

// value validates and skips one value.
func (s *jscan) value(depth int) bool {
	if depth > maxJSONDepth {
		return false
	}
	s.ws()
	if s.i >= len(s.b) {
		return false
	}
	switch s.b[s.i] {
	case '{':
		return s.object(depth, func([]byte, bool) bool { return s.value(depth + 1) })
	case '[':
		s.i++
		s.ws()
		if s.consume(']') {
			return true
		}
		for {
			if !s.value(depth + 1) {
				return false
			}
			s.ws()
			if s.consume(',') {
				continue
			}
			return s.consume(']')
		}
	case '"':
		_, _, _, ok := s.str()
		return ok
	case 't':
		return s.literal("true")
	case 'f':
		return s.literal("false")
	case 'n':
		return s.literal("null")
	}
	_, _, ok := s.number()
	return ok
}

// keyIs compares a scanned key with name, decoding escapes if present.
func keyIs(key []byte, escaped bool, name string) bool {
	if !escaped {
		return string(key) == name
	}
	decoded, ok := decodeKey(key)
	return ok && decoded == name
}

// decodeKey decodes one already-validated escaped string body.
func decodeKey(raw []byte) (string, bool) {
	quoted := make([]byte, 0, len(raw)+2)
	quoted = append(append(append(quoted, '"'), raw...), '"')
	var out string
	if json.Unmarshal(quoted, &out) != nil {
		return "", false
	}
	return out, true
}
