package transition

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

type MarkerRoute uint8

const (
	MarkerRouteInvalid MarkerRoute = iota
	MarkerRoutePro
	MarkerRouteEnterprise
)

type Marker struct {
	route MarkerRoute
	nonce [16]byte
	mac   [32]byte
	text  string
}

func markerMAC(key []byte, route MarkerRoute, nonce []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte("\x1dcodex-proxy/thinking/v1\x00"))
	tag := byte('p')
	if route == MarkerRouteEnterprise {
		tag = 'e'
	}
	h.Write([]byte{tag})
	h.Write(nonce)
	return h.Sum(nil)
}
func MintMarker(key []byte, route MarkerRoute, entropy io.Reader) (Marker, error) {
	if len(key) < 32 || (route != MarkerRoutePro && route != MarkerRouteEnterprise) || entropy == nil {
		return Marker{}, errors.New("invalid marker input")
	}
	m := Marker{route: route}
	if _, e := io.ReadFull(entropy, m.nonce[:]); e != nil {
		return Marker{}, errors.New("marker entropy unavailable")
	}
	copy(m.mac[:], markerMAC(key, route, m.nonce[:]))
	tag := "p"
	if route == MarkerRouteEnterprise {
		tag = "e"
	}
	m.text = "cdxp1." + tag + "." + base64.RawURLEncoding.EncodeToString(m.nonce[:]) + "." + base64.RawURLEncoding.EncodeToString(m.mac[:])
	return m, nil
}
func ParseMarker(text string) Marker {
	if len(text) != 74 {
		return Marker{}
	}
	s := strings.Split(text, ".")
	if len(s) != 4 || s[0] != "cdxp1" || (s[1] != "p" && s[1] != "e") || len(s[2]) != 22 || len(s[3]) != 43 {
		return Marker{}
	}
	n, e := base64.RawURLEncoding.Strict().DecodeString(s[2])
	if e != nil || len(n) != 16 || base64.RawURLEncoding.EncodeToString(n) != s[2] {
		return Marker{}
	}
	mac, e := base64.RawURLEncoding.Strict().DecodeString(s[3])
	if e != nil || len(mac) != 32 || base64.RawURLEncoding.EncodeToString(mac) != s[3] {
		return Marker{}
	}
	m := Marker{route: MarkerRoutePro, text: text}
	if s[1] == "e" {
		m.route = MarkerRouteEnterprise
	}
	copy(m.nonce[:], n)
	copy(m.mac[:], mac)
	return m
}
func VerifyMarker(key []byte, text string) Marker {
	m := ParseMarker(text)
	if len(key) < 32 || !m.Valid() || !hmac.Equal(m.mac[:], markerMAC(key, m.route, m.nonce[:])) {
		return Marker{}
	}
	return m
}
func (m Marker) Valid() bool        { return m.route == MarkerRoutePro || m.route == MarkerRouteEnterprise }
func (m Marker) Route() MarkerRoute { return m.route }
func (m Marker) String() string     { return m.text }
