package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequestIDContextCarriesOnlyTheFreshServerID(t *testing.T) {
	var contextID, downstreamHeader string
	downstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		contextID, ok = RequestIDFromContext(r.Context())
		if !ok {
			t.Error("request ID missing from context")
		}
		downstreamHeader = r.Header.Get(requestIDHeader)
		w.WriteHeader(http.StatusNoContent)
	})
	handler := withRequestID(downstream)
	request := httptest.NewRequest(http.MethodGet, "/anything", nil)
	request.Header.Set(requestIDHeader, "caller-controlled")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	responseID := response.Header().Get(requestIDHeader)
	if contextID == "" || contextID == "caller-controlled" {
		t.Fatalf("context request ID = %q, want fresh server ID", contextID)
	}
	if contextID != responseID || downstreamHeader != responseID {
		t.Fatalf("request ID mismatch: context=%q downstream-header=%q response=%q", contextID, downstreamHeader, responseID)
	}
}
