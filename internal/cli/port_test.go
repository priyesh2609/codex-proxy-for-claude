package cli

import (
	"bytes"
	"context"
	"net"
	"testing"
)

func TestLoopbackAddressUsesStrictTCPPort(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		set     bool
		want    string
		wantErr bool
	}{
		{name: "unset uses default", want: net.JoinHostPort("127.0.0.1", "10001")},
		{name: "valid minimum", value: "1", set: true, want: net.JoinHostPort("127.0.0.1", "1")},
		{name: "valid maximum", value: "65535", set: true, want: net.JoinHostPort("127.0.0.1", "65535")},
		{name: "zero", value: "0", set: true, wantErr: true},
		{name: "negative", value: "-1", set: true, wantErr: true},
		{name: "above maximum", value: "65536", set: true, wantErr: true},
		{name: "service name", value: "http", set: true, wantErr: true},
		{name: "explicitly empty", value: "", set: true, wantErr: true},
		{name: "signed numeric", value: "+80", set: true, wantErr: true},
		{name: "surrounding whitespace", value: " 80 ", set: true, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			address, err := loopbackAddress(func(name string) (string, bool) {
				if name != "PORT" {
					t.Fatalf("lookup name = %q, want PORT", name)
				}
				return test.value, test.set
			})
			if (err != nil) != test.wantErr {
				t.Fatalf("loopbackAddress() error = %v, wantErr %v", err, test.wantErr)
			}
			if address != test.want {
				t.Fatalf("loopbackAddress() = %q, want %q", address, test.want)
			}
		})
	}
}

func TestServeRejectsInvalidPortBeforeLoadingConfiguration(t *testing.T) {
	for _, port := range []string{"0", "-1", "65536", "http", ""} {
		t.Run(port, func(t *testing.T) {
			t.Setenv("PORT", port)
			var stdout, stderr bytes.Buffer
			code := RunWithOptions(context.Background(), []string{"serve"}, &stdout, &stderr, Options{
				ConfigPath: t.TempDir() + "/missing.yaml",
			})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "codex-proxy: invalid PORT\n" {
				t.Fatalf("serve PORT=%q code=%d stdout=%q stderr=%q", port, code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestSubscriptionsHealthRejectsSameInvalidPorts(t *testing.T) {
	for _, port := range []string{"0", "-1", "65536", "http", ""} {
		t.Run(port, func(t *testing.T) {
			t.Setenv("PORT", port)
			var stdout, stderr bytes.Buffer
			code := RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, Options{})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "subscriptions health: snapshot unavailable\n" {
				t.Fatalf("subscriptions health PORT=%q code=%d stdout=%q stderr=%q", port, code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestPhase0ProbeExternalMarkerDoesNotAuthorizePort(t *testing.T) {
	for _, port := range []string{"10001", "11001"} {
		t.Setenv("PORT", port)
		t.Setenv("CODEX_PROXY_PHASE0_CONTROLLER", "0123456789abcdef0123456789abcdef")
		t.Setenv("CODEX_PROXY_PHASE0_MODE", "native")
		var out, diagnostic bytes.Buffer
		if code := Run(context.Background(), []string{"serve", "--phase0-probe", "--acceptance-no-refresh", "--startup-id-file", "/must-not-open/startup"}, &out, &diagnostic); code != 1 || diagnostic.String() != "phase0_probe_rejected\n" || out.Len() != 0 {
			t.Fatal("external environment marker granted capability")
		}
	}
}
