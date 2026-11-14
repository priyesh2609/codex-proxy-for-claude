package anthropictransport

import (
	"net/http"
	"sort"
	"strings"
)

// localError is a fixed, value-free local rejection written before dispatch.
type localError struct {
	status  int
	errType string
	message string
}

var (
	errAmbiguousHeader = &localError{http.StatusBadRequest, "invalid_request_error", "ambiguous request header"}
	errRequestTrailers = &localError{http.StatusBadRequest, "invalid_request_error", "request trailers are not supported"}
	errContentEncoding = &localError{http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported content encoding"}
)

const maxInternalUserAgentBytes = 512

// requestDenied is the closed request-side strip list (spec §6.3): local
// credentials and IDs, cookies, proxy and forwarding fields, hop-by-hop
// fields, and the inbound Host/Content-Length that Go recalculates.
var requestDenied = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-connection": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true, "host": true, "content-length": true,
	"cookie": true, "set-cookie": true, "set-cookie2": true, "proxy-authorization": true,
	"proxy-authenticate": true, "forwarded": true, "x-real-ip": true, "via": true, "x-request-id": true,
}

// responseDenied is the closed response denylist (spec §7).
var responseDenied = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-authenticate": true, "proxy-authorization": true,
	"te": true, "transfer-encoding": true, "upgrade": true, "set-cookie": true, "set-cookie2": true,
	"forwarded": true, "x-real-ip": true, "via": true, "location": true, "refresh": true,
	"alt-svc": true, "trailer": true, "content-length": true, "x-request-id": true,
}

// headerValues collects every value of name across case variants, in order.
func headerValues(h http.Header, name string) []string {
	var out []string
	for k, v := range h {
		if strings.EqualFold(k, name) {
			out = append(out, v...)
		}
	}
	return out
}

// connectionNominated returns the lower-cased field names listed by every
// Connection header value.
func connectionNominated(h http.Header) map[string]bool {
	vals := headerValues(h, "Connection")
	if len(vals) == 0 {
		return nil
	}
	out := map[string]bool{}
	for _, v := range vals {
		for _, tok := range strings.Split(v, ",") {
			if tok = strings.TrimSpace(tok); tok != "" {
				out[strings.ToLower(tok)] = true
			}
		}
	}
	return out
}

func requestFieldDenied(lower string, nominated map[string]bool) bool {
	return requestDenied[lower] || nominated[lower] || strings.HasPrefix(lower, "x-forwarded-") ||
		strings.HasPrefix(lower, "x-codex-proxy-")
}

func responseFieldDenied(lower string, nominated map[string]bool) bool {
	return responseDenied[lower] || nominated[lower] || strings.HasPrefix(lower, "x-forwarded-") ||
		strings.HasPrefix(lower, "x-codex-proxy-")
}

// nativeRequestHeaders builds the transparent native Anthropic request
// header set. It never mutates in. Unknown end-to-end fields, every
// anthropic-* value in order, x-claude-code-*, and at most one Authorization
// and one x-api-key (both may coexist) are forwarded unchanged.
func nativeRequestHeaders(in, trailer http.Header) (http.Header, *localError) {
	if len(trailer) > 0 {
		return nil, errRequestTrailers
	}
	for _, name := range []string{"Authorization", "X-Api-Key", "Content-Type"} {
		if len(headerValues(in, name)) > 1 {
			return nil, errAmbiguousHeader
		}
	}
	if enc := headerValues(in, "Content-Encoding"); len(enc) > 1 ||
		(len(enc) == 1 && !strings.EqualFold(strings.TrimSpace(enc[0]), "identity")) {
		return nil, errContentEncoding
	}
	nominated := connectionNominated(in)
	out := make(http.Header, len(in))
	for k, vv := range in {
		if requestFieldDenied(strings.ToLower(k), nominated) {
			continue
		}
		ck := http.CanonicalHeaderKey(k)
		out[ck] = append(out[ck], vv...)
	}
	if len(out["User-Agent"]) == 0 {
		// An empty value stops net/http from inventing its own user agent.
		out["User-Agent"] = []string{""}
	}
	return out, nil
}

// internalRequestHeaders is the closed builder for internally consumed
// Anthropic calls (discovery and the Anthropic-source summary).
func internalRequestHeaders(in http.Header) (http.Header, error) {
	out := http.Header{}
	for _, name := range []string{"Authorization", "X-Api-Key"} {
		switch v := headerValues(in, name); len(v) {
		case 0:
		case 1:
			out[name] = []string{v[0]}
		default:
			return nil, errInternalAmbiguous
		}
	}
	for k, vv := range in {
		if strings.HasPrefix(strings.ToLower(k), "anthropic-") {
			ck := http.CanonicalHeaderKey(k)
			out[ck] = append(out[ck], vv...)
		}
	}
	out["User-Agent"] = []string{""}
	if ua := headerValues(in, "User-Agent"); len(ua) == 1 && validInternalUserAgent(ua[0]) {
		out["User-Agent"] = []string{ua[0]}
	}
	out["Content-Type"] = []string{"application/json"}
	out["Accept"] = []string{"application/json"}
	out["Accept-Encoding"] = []string{"identity"}
	return out, nil
}

const errInternalAmbiguous = constError("ambiguous internal credential header")

type constError string

func (e constError) Error() string { return string(e) }

func validInternalUserAgent(ua string) bool {
	if ua == "" || len(ua) > maxInternalUserAgentBytes {
		return false
	}
	for i := 0; i < len(ua); i++ {
		if ua[i] < 0x20 || ua[i] > 0x7e {
			return false
		}
	}
	return true
}

// copyResponseHeaders copies every permitted end-to-end response field into
// dst in per-name order and predeclares only the upstream trailer names that
// survive the same denylist. It returns those surviving names.
func copyResponseHeaders(dst, src, trailer http.Header) []string {
	nominated := connectionNominated(src)
	for k, vv := range src {
		if responseFieldDenied(strings.ToLower(k), nominated) {
			continue
		}
		dst[k] = append([]string(nil), vv...)
	}
	if _, ok := dst["Content-Type"]; !ok {
		dst["Content-Type"] = nil // suppress net/http content sniffing
	}
	var names []string
	for k := range trailer {
		if !responseFieldDenied(strings.ToLower(k), nominated) {
			names = append(names, http.CanonicalHeaderKey(k))
		}
	}
	sort.Strings(names)
	for _, n := range names {
		dst.Add("Trailer", n)
	}
	return names
}

// metadataBudget is the aggregate response-metadata accountant: every field
// occurrence costs len(name)+len(value)+4, across initial headers, declared
// trailer names, and trailer values, including fields later denied. It is
// never reset between blocks.
type metadataBudget struct{ limit, used int64 }

func (b *metadataBudget) add(cost int64) bool {
	b.used += cost
	return b.used <= b.limit
}

func (b *metadataBudget) addFields(h http.Header) bool { return b.add(fieldsCost(h)) }

func (b *metadataBudget) addTrailerNames(t http.Header) bool { return b.add(trailerNamesCost(t)) }

func fieldsCost(h http.Header) int64 {
	var n int64
	for k, vv := range h {
		for _, v := range vv {
			n += int64(len(k) + len(v) + 4)
		}
	}
	return n
}

// trailerNamesCost charges each declared trailer name as one Trailer field.
func trailerNamesCost(t http.Header) int64 {
	var n int64
	for k := range t {
		n += int64(len("Trailer") + len(k) + 4)
	}
	return n
}
