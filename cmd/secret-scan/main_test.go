package main

import (
	"bytes"
	"codex-proxy-for-claude/internal/security"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestSecretScanCommandClosedSurface(t *testing.T) {
	var out bytes.Buffer
	calls := 0
	scan := func(_ context.Context, o security.ScanOptions) error {
		calls++
		if o.Repo != "/physical/repo" || o.Stage != "/physical/stage" {
			t.Fatal("scanner argument drift")
		}
		return nil
	}
	if code := run(context.Background(), []string{"scan", "--repo", "/physical/repo", "--stage", "/physical/stage"}, &out, scan); code != 0 || calls != 1 || out.String() != "clean\n" {
		t.Fatalf("valid scanner command rejected: code=%d calls=%d output=%q", code, calls, out.String())
	}
	for _, args := range [][]string{nil, {"scan"}, {"scan", "--repo", "."}, {"scan", "--repo", "/tmp/repo"}, {"scan", "--repo", "/repo", "--repo", "/other"}, {"scan", "--repo", "/repo", "--secret", "canary"}} {
		out.Reset()
		if code := run(context.Background(), args, &out, scan); code == 0 || calls != 1 {
			t.Fatal("invalid scanner command reached scanner")
		}
	}
}

func TestSecretScannerFixedRecovery(t *testing.T) {
	for _, scan := range []func(context.Context, security.ScanOptions) error{
		func(context.Context, security.ScanOptions) error { return errors.New("private-canary") },
		func(context.Context, security.ScanOptions) error { panic("private-canary") },
	} {
		var out bytes.Buffer
		if code := run(context.Background(), []string{"scan", "--repo", "/physical/repo"}, &out, scan); code == 0 || strings.Contains(out.String(), "canary") || out.String() != "internal_failure\n" {
			t.Fatal("scanner recovery leaked or returned success")
		}
	}
}
