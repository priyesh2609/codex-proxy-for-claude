package transition_test

import (
	"bytes"
	tr "codex-proxy-for-claude/internal/transition"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type golden struct {
	Input  string `json:"input_hex"`
	Key    string `json:"key_hex"`
	Marker string `json:"marker"`
	Nonce  string `json:"nonce_hex"`
	Route  string `json:"route"`
}

func goldens(t *testing.T) []golden {
	t.Helper()
	b, e := os.ReadFile("testdata/marker_golden.json")
	if e != nil {
		t.Fatal(e)
	}
	var g []golden
	if e = json.Unmarshal(b, &g); e != nil {
		t.Fatal(e)
	}
	return g
}
func TestMarkerGoldenMintParseVerify(t *testing.T) {
	for _, g := range goldens(t) {
		key, _ := hex.DecodeString(g.Key)
		nonce, _ := hex.DecodeString(g.Nonce)
		input, _ := hex.DecodeString(g.Input)
		route := tr.MarkerRoutePro
		if g.Route == "e" {
			route = tr.MarkerRouteEnterprise
		}
		mac := hmac.New(sha256.New, key)
		mac.Write(input)
		if !strings.HasSuffix(g.Marker, base64.RawURLEncoding.EncodeToString(mac.Sum(nil))) {
			t.Fatal("independent golden MAC mismatch")
		}
		m, e := tr.MintMarker(key, route, bytes.NewReader(nonce))
		if e != nil || m.String() != g.Marker || m.Route() != route || !m.Valid() {
			t.Fatalf("canonical marker mint: %q %v", m.String(), e)
		}
		if tr.ParseMarker(g.Marker).String() != g.Marker || tr.VerifyMarker(key, g.Marker).String() != g.Marker {
			t.Fatal("parse/verify mismatch")
		}
		if tr.VerifyMarker(key[:32], g.Marker).Valid() {
			t.Fatal("key truncated")
		}
	}
}
func TestMarkerGoldenRejectsNonCanonicalSegments(t *testing.T) {
	g := goldens(t)[0]
	for _, s := range []string{strings.Replace(g.Marker, "cdxp1", "cdxp2", 1), strings.Replace(g.Marker, ".p.", ".x.", 1), g.Marker + ".", g.Marker + "\n", g.Marker + " ", strings.Replace(g.Marker, "Hw.", "Hx.", 1), strings.Replace(g.Marker, "Hw.", "Hw=.", 1), strings.Replace(g.Marker, "Hw.", "H+.", 1), strings.Replace(g.Marker, "ZHQ", "ZHR", 1), strings.Replace(g.Marker, "ZHQ", "ZHQ=", 1), strings.Replace(g.Marker, "EBES", "", 1), "cdxp1.p..", g.Marker + "A"} {
		if tr.ParseMarker(s).Valid() {
			t.Fatalf("accepted %q", s)
		}
	}
}
func TestMarkerGoldenVerification(t *testing.T) {
	g := goldens(t)[0]
	key, _ := hex.DecodeString(g.Key)
	for i := 6; i < len(g.Marker); i++ {
		if g.Marker[i] == '.' {
			continue
		}
		b := []byte(g.Marker)
		b[i] = 'A'
		if g.Marker[i] == 'A' {
			b[i] = 'B'
		}
		if tr.VerifyMarker(key, string(b)).Valid() {
			t.Fatalf("mutation accepted at %d", i)
		}
	}
	for n := 0; n < 32; n++ {
		if tr.VerifyMarker(make([]byte, n), g.Marker).Valid() {
			t.Fatal("short key")
		}
	}
}
func TestMarkerGoldenEntropy(t *testing.T) {
	key := make([]byte, 32)
	for _, n := range []int{0, 15} {
		if m, e := tr.MintMarker(key, tr.MarkerRoutePro, bytes.NewReader(make([]byte, n))); e == nil || m.Valid() {
			t.Fatal("short entropy")
		}
	}
	if _, e := tr.MintMarker(key, tr.MarkerRouteInvalid, bytes.NewReader(make([]byte, 16))); e == nil {
		t.Fatal("invalid route")
	}
	if _, e := tr.MintMarker(key[:31], tr.MarkerRoutePro, bytes.NewReader(make([]byte, 16))); e == nil {
		t.Fatal("short key")
	}
	if _, e := tr.MintMarker(key, tr.MarkerRoutePro, nil); e == nil {
		t.Fatal("nil entropy")
	}
}

func TestMarkerGoldenMinimumKeyAndExactEntropyConsumption(t *testing.T) {
	source := bytes.NewReader(make([]byte, 17))
	m, err := tr.MintMarker(make([]byte, 32), tr.MarkerRoutePro, source)
	if err != nil || !tr.VerifyMarker(make([]byte, 32), m.String()).Valid() || source.Len() != 1 {
		t.Fatalf("minimum key / exact 16-byte entropy contract: %v remaining %d", err, source.Len())
	}
}
