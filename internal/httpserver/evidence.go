package httpserver

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"

	"codex-proxy-for-claude/internal/meter"
)

const (
	StartupIDHeader   = "X-Codex-Proxy-Startup-ID"
	ProRPMLimitHeader = "X-Codex-Proxy-Pro-RPM-Limit"
	ProRPMUsedHeader  = "X-Codex-Proxy-Pro-RPM-Used"
)

var errRuntimeEvidenceUnavailable = errors.New("runtime evidence unavailable")

// RuntimeEvidence contains non-secret, process-local facts used to guard the
// explicitly armed live acceptance scenarios. It must never contain account
// identity or credential material.
type RuntimeEvidence struct {
	startupID  string
	proRPMView func() (meter.RPMSnapshot, bool)
}

func NewRuntimeEvidence(proRPMView func() (meter.RPMSnapshot, bool)) (*RuntimeEvidence, error) {
	if proRPMView == nil {
		return nil, errRuntimeEvidenceUnavailable
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, errRuntimeEvidenceUnavailable
	}
	return &RuntimeEvidence{
		startupID:  hex.EncodeToString(raw[:]),
		proRPMView: proRPMView,
	}, nil
}

func (e *RuntimeEvidence) StartupID() string {
	if e == nil {
		return ""
	}
	return e.startupID
}

func withRuntimeEvidence(evidence *RuntimeEvidence, next http.Handler) http.Handler {
	if evidence == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !remoteIsLoopback(r.RemoteAddr) {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/health" {
			w.Header().Set(StartupIDHeader, evidence.startupID)
			if snapshot, ok := evidence.proRPMView(); ok && snapshot.Limit >= 0 && snapshot.Used >= 0 {
				w.Header().Set(ProRPMLimitHeader, strconv.Itoa(snapshot.Limit))
				w.Header().Set(ProRPMUsedHeader, strconv.Itoa(snapshot.Used))
			}
		} else if isProtectedAnthropicPath(r.URL.Path) {
			w.Header().Set(StartupIDHeader, evidence.startupID)
		}
		next.ServeHTTP(w, r)
	})
}

func remoteIsLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
