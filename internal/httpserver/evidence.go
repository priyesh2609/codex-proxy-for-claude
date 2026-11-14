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
//
// The runtime constructs it only after the listener is bound, so a process
// that failed to bind never produces a startup ID and the ID a controller
// reads always belongs to a process that is actually serving.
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

// ValidStartupID reports the exact startup-ID form: 16 random bytes as 32
// lowercase hexadecimal characters.
func ValidStartupID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// healthBody is the GET /health liveness body. A loopback peer of a serving
// process also receives the startup ID (the same value as the startup
// header); anyone else, or a handler without evidence, receives only ok.
func (e *RuntimeEvidence) healthBody(remoteAddr string) any {
	if e == nil || !remoteIsLoopback(remoteAddr) {
		return map[string]bool{"ok": true}
	}
	return struct {
		OK        bool   `json:"ok"`
		StartupID string `json:"startup_id"`
	}{OK: true, StartupID: e.startupID}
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
