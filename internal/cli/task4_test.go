package cli_test

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/httpserver"
)

func TestPhase0ProbeProductionCannotReachDIBypass(t *testing.T) {
	for _, root := range []string{"../../cmd", "../"} {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RunWithOptions" {
					t.Fatal("production DI bypass call")
				}
				return true
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	file, err := parser.ParseFile(token.NewFileSet(), "cli.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok || id.Name != "dispatch" {
				return true
			}
			if fn.Name.Name != "Run" && fn.Name.Name != "RunWithOptions" {
				t.Fatal("third dispatcher caller")
			}
			mode, ok := call.Args[len(call.Args)-1].(*ast.Ident)
			want := "true"
			if fn.Name.Name == "RunWithOptions" {
				want = "false"
			}
			if !ok || mode.Name != want {
				t.Fatal("production enforcement mode drift")
			}
			seen[fn.Name.Name] = true
			return true
		})
	}
	if !seen["Run"] || !seen["RunWithOptions"] {
		t.Fatal("dispatcher coverage missing")
	}
}

func TestServeBootProbesImportedSubscriptionEvenWhenKeepaliveDisabled(t *testing.T) {
	dataDir := secureDataDir(t)
	document, secrets := cliAuthDocument(t, "pro")
	source := filepath.Join(t.TempDir(), "pro.json")
	if err := os.WriteFile(source, document, 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	configBody := `model_namespace_separator: ":"
subscriptions:
  - name: pro
    type: chatgpt_codex
    plan: pro
    models: auto
    concurrency_limit: 0
    rpm_limit: 1
aliases:
  gpt-pro:
    display_name: GPT Pro
    targets: ["pro:gpt-5.5"]
    surfaces: [anthropic]
denylist: []
settings:
  keepalive_interval: "0"
  models_refresh: "0"
`
	if err := os.WriteFile(configPath, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	baseOptions := cli.Options{DataDir: dataDir, ConfigPath: configPath}
	if code := cli.RunWithOptions(context.Background(), []string{"auth", "import", "--subscription", "pro", "--auth-file", source}, &stdout, &stderr, baseOptions); code != 0 {
		t.Fatalf("auth import failed: code=%d stderr=%q", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := cli.RunWithOptions(context.Background(), []string{"keys", "issue", "--user", "operator", "--device", "laptop", "--application", "claude-code"}, &stdout, &stderr, baseOptions); code != 0 {
		t.Fatalf("key issue failed: code=%d stderr=%q", code, stderr.String())
	}
	var clientKey string
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if value, ok := strings.CutPrefix(line, "key="); ok {
			clientKey = value
		}
	}
	if !strings.HasPrefix(clientKey, "cdx_") {
		t.Fatal("test key missing")
	}
	stdout.Reset()
	stderr.Reset()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bootCalled := make(chan struct{})
	upstream := &http.Client{Transport: cliRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		select {
		case <-bootCalled:
		default:
			close(bootCalled)
		}
		if request.Method != http.MethodGet || request.URL.String() != "https://chatgpt.com/backend-api/codex/models?client_version=0.152.1" {
			t.Fatalf("boot probe request = %s %s", request.Method, request.URL)
		}
		if request.Header.Get("Authorization") != "Bearer "+secrets[0] {
			t.Fatal("boot probe did not use imported Pro credential")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-5.5","context_window":272000,"max_context_window":272000}]}`)),
		}, nil
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithOptions(ctx, []string{"serve"}, &stdout, &stderr, cli.Options{
			DataDir: dataDir, ConfigPath: configPath, Listener: listener,
			UpstreamClients: map[credentials.Subscription]*http.Client{credentials.Pro: upstream},
		})
	}()
	select {
	case <-bootCalled:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("serve did not run immediate boot probe")
	}
	response, err := http.Get("http://" + listener.Addr().String() + "/ready")
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("ready status = %d, want 200", response.StatusCode)
	}
	healthResponse, err := http.Get("http://" + listener.Addr().String() + "/health")
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	_ = healthResponse.Body.Close()
	if len(healthResponse.Header.Get(httpserver.StartupIDHeader)) != 32 ||
		healthResponse.Header.Get(httpserver.ProRPMLimitHeader) != "1" ||
		healthResponse.Header.Get(httpserver.ProRPMUsedHeader) != "0" {
		cancel()
		t.Fatalf("serve health evidence = %#v", healthResponse.Header)
	}
	request, err := http.NewRequest(http.MethodGet, "http://"+listener.Addr().String()+"/anthropic/v1/models/gpt-pro", nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	// The unpinned route reads the local key only from its own header;
	// x-api-key there belongs to the native Anthropic credential.
	request.Header.Set(httpserver.LocalKeyHeader, clientKey)
	modelsResponse, err := http.DefaultClient.Do(request)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	modelBody, _ := io.ReadAll(modelsResponse.Body)
	_ = modelsResponse.Body.Close()
	if modelsResponse.StatusCode != http.StatusOK || !strings.Contains(string(modelBody), `"id":"gpt-pro"`) || !strings.Contains(string(modelBody), `"max_tokens":16384`) {
		cancel()
		t.Fatalf("serve did not mount live catalog surface: status=%d body=%s", modelsResponse.StatusCode, modelBody)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve code=%d stderr=%q", code, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve lifecycle did not stop after cancellation")
	}
}

func TestServeRejectsInvalidRuntimeConfigBeforeUpstreamBootProbe(t *testing.T) {
	dataDir := secureDataDir(t)
	document, _ := cliAuthDocument(t, "pro")
	source := filepath.Join(t.TempDir(), "pro.json")
	if err := os.WriteFile(source, document, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	baseOptions := cli.Options{DataDir: dataDir}
	if code := cli.RunWithOptions(context.Background(), []string{"auth", "import", "--subscription", "pro", "--auth-file", source}, &stdout, &stderr, baseOptions); code != 0 {
		t.Fatalf("auth import failed: code=%d stderr=%q", code, stderr.String())
	}

	configPath := filepath.Join(t.TempDir(), "invalid-config.yaml")
	if err := os.WriteFile(configPath, []byte(`model_namespace_separator: ":"
subscriptions:
  - name: pro
    type: chatgpt_codex
    models: auto
    concurrency_limit: 0
    rpm_limit: 0
aliases: {}
denylist: []
settings:
  circuit_backoff_factor: 0.5
`), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	upstreamCalls := 0
	upstream := &http.Client{Transport: cliRoundTripFunc(func(*http.Request) (*http.Response, error) {
		upstreamCalls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"models":[]}`)),
		}, nil
	})}
	stdout.Reset()
	stderr.Reset()
	code := cli.RunWithOptions(context.Background(), []string{"serve"}, &stdout, &stderr, cli.Options{
		DataDir: dataDir, ConfigPath: configPath, Listener: listener,
		UpstreamClients: map[credentials.Subscription]*http.Client{credentials.Pro: upstream},
	})
	if code != 1 || upstreamCalls != 0 || !strings.Contains(stderr.String(), "settings.circuit_backoff_factor") {
		t.Fatalf("serve code=%d upstreamCalls=%d stdout=%q stderr=%q", code, upstreamCalls, stdout.String(), stderr.String())
	}
}
