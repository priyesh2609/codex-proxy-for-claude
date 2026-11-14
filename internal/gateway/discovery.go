package gateway

import (
	"bytes"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
)

// diagnosticModelCollision marks a native model record omitted because an
// exact Codex alias owns its ID.
const diagnosticModelCollision = "discovery_model_collision"

// validListQuery accepts the closed one-page contract: no query (a bare "?"
// included) or exactly one "limit=1000". Duplicate or malformed limit,
// cursors, and every other key are rejected.
func validListQuery(raw string) bool {
	return raw == "" || raw == "limit=1000"
}

// serveModels writes the locally generated model list: the validated native
// catalogue merged with the complete local Codex catalogue, or local-only
// on any discovery failure. It writes nothing when the client went away.
func (h *Handler) serveModels(w http.ResponseWriter, r *http.Request) {
	if !validListQuery(r.URL.RawQuery) {
		writeError(w, http.StatusBadRequest, "invalid_request_error",
			"only an absent limit or limit=1000 is supported; cursors are not supported")
		return
	}
	ctx := r.Context()
	snapshot := h.cfg.Registry.Snapshot()
	defer snapshot.Release()

	result := h.cfg.Discovery.Discover(ctx, r)
	var releaseCatalog func()
	if result.Catalog != nil {
		releaseCatalog = sync.OnceFunc(result.Catalog.Release)
		defer releaseCatalog()
	}
	var list []byte
	switch {
	case !result.Valid():
		h.diagnose(ctx, "discovery_invalid_result")
	case result.Status == provider.DiscoveryCanceled:
		if ctx.Err() != nil {
			return // the client went away: nothing is written
		}
		h.diagnose(ctx, "discovery_canceled_live_request") // live client: local-only

	case result.Status == provider.DiscoveryNative:
		list = h.mergeModels(r, snapshot, result.Catalog)
	}
	if releaseCatalog != nil {
		releaseCatalog() // after the merged buffer is built, before writing
	}
	if list == nil {
		if list = h.mergeModels(r, snapshot, nil); list == nil {
			// The local catalogue alone exceeds the response bound.
			writeError(w, http.StatusInternalServerError, "api_error", "model list exceeds its response limit")
			return
		}
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	header.Set("Content-Length", strconv.Itoa(len(list)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(list)
}

// mergeModels builds the complete list envelope in one bounded buffer. With a
// native catalogue it merge-walks the sorted native spans against the
// snapshot's sorted local records, omitting native records whose ID is an
// exact Codex alias; any invalid native order/ID/record or overflow returns
// nil so the caller serves local-only. Without a catalogue it returns the
// local-only list, or nil when even that exceeds the same bound.
func (h *Handler) mergeModels(r *http.Request, snapshot modelregistry.Snapshot, catalog provider.NativeCatalog) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"data":[`)
	var first, last []byte
	count := 0
	// start separates the next record and tracks the envelope IDs.
	start := func(id []byte) {
		if count > 0 {
			buf.WriteByte(',')
		} else {
			first = append(first[:0], id...)
		}
		last = append(last[:0], id...)
		count++
	}
	limit := h.cfg.MaxModelListBytes
	overflow := func() bool { return buf.Len() > limit }

	// Local views in ascending raw ID order; the records themselves are
	// copied straight from the shared registry encoding into buf.
	var locals []modelregistry.ModelView
	snapshot.Range(nil, func(view modelregistry.ModelView) bool {
		locals = append(locals, view)
		return true
	})
	next := 0
	emitLocal := func(view modelregistry.ModelView) bool {
		start([]byte(view.ID()))
		return view.WriteJSON(&buf) == nil
	}

	ok := true
	if catalog != nil {
		var previous []byte
		havePrevious := false
		catalog.Range(func(id, record []byte) bool {
			if !provider.ValidModelID(string(id)) || len(record) == 0 ||
				havePrevious && bytes.Compare(previous, id) >= 0 {
				ok = false
				return false
			}
			previous, havePrevious = append(previous[:0], id...), true
			if _, alias := snapshot.Resolve(string(id), nil); alias {
				h.diagnose(r.Context(), diagnosticModelCollision)
				return true
			}
			for next < len(locals) && locals[next].ID() < string(id) {
				if !emitLocal(locals[next]) {
					ok = false
					return false
				}
				next++
			}
			if next < len(locals) && locals[next].ID() == string(id) {
				h.diagnose(r.Context(), diagnosticModelCollision)
				return true
			}
			start(id)
			buf.Write(record)
			if overflow() {
				ok = false
				return false
			}
			return true
		})
		if !ok {
			return nil
		}
	}
	for ; next < len(locals); next++ {
		if !emitLocal(locals[next]) || overflow() {
			return nil
		}
	}
	buf.WriteString(`],"has_more":false,"first_id":`)
	appendID(&buf, first, count > 0)
	buf.WriteString(`,"last_id":`)
	appendID(&buf, last, count > 0)
	buf.WriteByte('}')
	if overflow() {
		return nil
	}
	return buf.Bytes()
}

// appendID writes a validated model ID as a JSON string, or null.
func appendID(buf *bytes.Buffer, id []byte, present bool) {
	if !present {
		buf.WriteString("null")
		return
	}
	buf.WriteByte('"')
	for _, c := range id {
		switch {
		case c == '"' || c == '\\':
			buf.WriteByte('\\')
			buf.WriteByte(c)
		case c < 0x20:
			buf.WriteString(`\u00`)
			buf.WriteByte("0123456789abcdef"[c>>4])
			buf.WriteByte("0123456789abcdef"[c&0xf])
		default:
			buf.WriteByte(c)
		}
	}
	buf.WriteByte('"')
}

// serveModelDetail serves local metadata for every ID the registry routes to
// Codex (empty query only) and otherwise relays to Anthropic unchanged. A
// callable hidden spelling (-long, direct [1m], suffixless -extended,
// claude-gpt-*) answers with the advertised record it routes to (F-101). A
// callable ID without a record is never sent to Anthropic: it is a local 404.
func (h *Handler) serveModelDetail(w http.ResponseWriter, r *http.Request, segment string) {
	model, ok := decodeModelSegment(segment)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid model")
		return
	}
	snapshot := h.cfg.Registry.Snapshot()
	defer snapshot.Release()
	if view, ok := snapshot.Detail(model, nil); ok {
		if r.URL.RawQuery != "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "query parameters are not supported")
			return
		}
		var buf bytes.Buffer
		if view.WriteJSON(&buf) != nil {
			writeError(w, http.StatusInternalServerError, "api_error", "internal server error")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())
		return
	}
	if _, ok := snapshot.Resolve(model, nil); ok {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
		return
	}
	if result := h.cfg.Detail.ServeDetail(r.Context(), w, r, model); !result.Valid() {
		h.diagnose(r.Context(), "gateway_invalid_detail_result")
	}
}

// decodeModelSegment percent-decodes one escaped path segment exactly once.
// Invalid escaping, empty/"."/"..", a decoded slash or backslash, NUL or any
// control byte, and any otherwise invalid model ID are rejected.
func decodeModelSegment(segment string) (string, bool) {
	model, err := url.PathUnescape(segment)
	if err != nil || model == "" || model == "." || model == ".." || strings.ContainsAny(model, `/\`) {
		return "", false
	}
	return model, provider.ValidModelID(model)
}
