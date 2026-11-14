package gateway_test

import (
	"reflect"
	"testing"

	"codex-proxy-for-claude/internal/gateway"
)

// Every gateway operation contract must be satisfiable without importing the
// gateway, so its signatures may reference only these packages.
var neutralPackages = map[string]bool{
	"":               true, // builtin and unnamed types
	"context":        true,
	"io":             true,
	"net/http":       true,
	"net/url":        true,
	"crypto/tls":     true,
	"mime/multipart": true,
	"codex-proxy-for-claude/internal/provider":      true,
	"codex-proxy-for-claude/internal/modelregistry": true,
	"codex-proxy-for-claude/internal/transition":    true,
	"codex-proxy-for-claude/internal/credentials":   true,
	"codex-proxy-for-claude/internal/canonical":     true,
}

func TestContractsGatewayOperationsAreProviderNeutral(t *testing.T) {
	for _, iface := range []any{
		(*gateway.Adapter)(nil), (*gateway.NativeDiscovery)(nil),
		(*gateway.NativeModelDetail)(nil), (*gateway.ProviderCounter)(nil),
	} {
		typ := reflect.TypeOf(iface).Elem()
		if typ.NumMethod() != 1 {
			t.Errorf("%s has %d methods, want 1", typ, typ.NumMethod())
		}
		for i := range typ.NumMethod() {
			method := typ.Method(i)
			seen := map[reflect.Type]bool{}
			for j := range method.Type.NumIn() {
				checkNeutral(t, typ.Name()+"."+method.Name, method.Type.In(j), seen)
			}
			for j := range method.Type.NumOut() {
				checkNeutral(t, typ.Name()+"."+method.Name, method.Type.Out(j), seen)
			}
		}
	}
}

func checkNeutral(t *testing.T, where string, typ reflect.Type, seen map[reflect.Type]bool) {
	t.Helper()
	if seen[typ] {
		return
	}
	seen[typ] = true
	if typ.Name() != "" && !neutralPackages[typ.PkgPath()] {
		t.Errorf("%s references %s from %q", where, typ, typ.PkgPath())
		return
	}
	if typ.PkgPath() == "net/http" || typ.PkgPath() == "context" {
		return // standard-library graphs are neutral by definition
	}
	switch typ.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		checkNeutral(t, where, typ.Elem(), seen)
	case reflect.Map:
		checkNeutral(t, where, typ.Key(), seen)
		checkNeutral(t, where, typ.Elem(), seen)
	case reflect.Struct:
		for i := range typ.NumField() {
			checkNeutral(t, where, typ.Field(i).Type, seen)
		}
	case reflect.Func:
		for i := range typ.NumIn() {
			checkNeutral(t, where, typ.In(i), seen)
		}
		for i := range typ.NumOut() {
			checkNeutral(t, where, typ.Out(i), seen)
		}
	case reflect.Interface:
		for i := range typ.NumMethod() {
			checkNeutral(t, where, typ.Method(i).Type, seen)
		}
	}
}
