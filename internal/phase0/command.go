package phase0

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const help = `phase0-capture: direct HTTP, two-turn, redacted Codex contract capture

Required:
  --subscription pro|enterprise
  --auth-file PATH          Existing ChatGPT auth input; read only, never copied
  --catalog-url URL         Observed https://chatgpt.com/backend-api/... catalog URL
  --responses-url URL       Observed https://chatgpt.com/backend-api/... Responses URL
  --request-file PATH       Ordered complete turn-one Responses JSON
  --followup-file PATH      JSON input array appended after turn-one completed output
  --output-dir PATH         New directory for four redacted JSON files; must not exist
  --session-id ID           One session/thread identity for both requests; redacted

Optional:
  --header NAME=VALUE       Repeatable: originator, openai-beta, user-agent, version only
  --timeout DURATION        Total catalog + two-turn deadline (default 2m, maximum 10m)

The tool-result call_id may be "${CALL_ID}"; exactly one completed function call is required.
No refresh, retry, raw persistence, source-auth mutation, or global configuration changes.
`

type headerFlags []string

func (h *headerFlags) String() string     { return "[headers omitted]" }
func (h *headerFlags) Set(v string) error { *h = append(*h, v); return nil }

func RunCLI(ctx context.Context, args []string, out, diagnostic io.Writer) int {
	flags := flag.NewFlagSet("phase0-capture", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	o := Options{Limits: DefaultLimits(), Headers: make(http.Header)}
	var authPath, requestPath, followPath, outputPath string
	var headers headerFlags
	flags.StringVar(&o.Subscription, "subscription", "", "")
	flags.StringVar(&authPath, "auth-file", "", "")
	flags.StringVar(&o.CatalogURL, "catalog-url", "", "")
	flags.StringVar(&o.ResponsesURL, "responses-url", "", "")
	flags.StringVar(&requestPath, "request-file", "", "")
	flags.StringVar(&followPath, "followup-file", "", "")
	flags.StringVar(&outputPath, "output-dir", "", "")
	flags.StringVar(&o.SessionID, "session-id", "", "")
	flags.DurationVar(&o.Timeout, "timeout", 2*time.Minute, "")
	flags.Var(&headers, "header", "")
	fail := func(err error) int { fmt.Fprintln(diagnostic, err); return 1 }
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, help)
			return 0
		}
		return fail(errors.New("invalid capture arguments; use --help"))
	}
	if flags.NArg() != 0 || authPath == "" || requestPath == "" || followPath == "" || outputPath == "" {
		return fail(errors.New("required capture arguments missing; use --help"))
	}
	for _, header := range headers {
		key, value, ok := strings.Cut(header, "=")
		if !ok {
			return fail(errors.New("invalid capture header"))
		}
		key = strings.ToLower(key)
		switch key {
		case "originator", "openai-beta", "user-agent", "version":
		default:
			return fail(errors.New("unsupported custom capture header"))
		}
		if o.Headers.Get(key) != "" {
			return fail(errors.New("duplicate capture header"))
		}
		o.Headers.Set(key, value)
	}
	var err error
	o.Auth, err = ReadAuthFile(authPath)
	if err != nil {
		return fail(err)
	}
	if err := rejectCredentialMaterial(o.Auth, authPath, requestPath, followPath, outputPath); err != nil {
		return fail(err)
	}
	o.Request, err = readInputFile(requestPath, o.Limits.BodyBytes)
	if err != nil {
		return fail(err)
	}
	o.Followup, err = readInputFile(followPath, o.Limits.BodyBytes)
	if err != nil {
		return fail(err)
	}
	if err := validateOptions(o); err != nil {
		return fail(err)
	}
	// Preflight output only after all credential-bearing noncredential inputs have
	// been rejected, and before network activity so unusable output costs no inference.
	root, _, err := outputRoot(outputPath)
	if err != nil {
		return fail(err)
	}
	root.Close()
	result, err := Capture(ctx, o)
	if err != nil {
		return fail(err)
	}
	files, err := result.Files()
	if err != nil {
		return fail(errors.New("cannot serialize redacted capture"))
	}
	if err = writeFiles(outputPath, files); err != nil {
		return fail(err)
	}
	fmt.Fprintln(out, "Captured model catalog and two turns; four redacted fixtures written. Refresh not attempted (source auth immutable).")
	return 0
}

func readInputFile(path string, limit int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("request input must be an accessible regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read request input")
	}
	defer f.Close()
	return readBounded(context.Background(), f, limit)
}

// outputRoot refuses existing destinations and symlink path components, then anchors
// all publication operations beneath an OS directory handle to resist traversal races.
func outputRoot(path string) (*os.Root, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", errors.New("invalid output directory")
	}
	parent, base := filepath.Dir(abs), filepath.Base(abs)
	if parent == abs || base == "." || base == string(filepath.Separator) {
		return nil, "", errors.New("invalid output directory")
	}
	current := string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(parent, current), string(filepath.Separator)) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, e := os.Lstat(current)
		if os.IsNotExist(e) {
			if e = os.Mkdir(current, 0700); e != nil {
				return nil, "", errors.New("cannot create output parent")
			}
			info, e = os.Lstat(current)
		}
		if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, "", errors.New("output path must contain only real directories")
		}
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, "", errors.New("cannot open output parent")
	}
	if _, err := root.Lstat(base); !os.IsNotExist(err) {
		root.Close()
		return nil, "", errors.New("output directory already exists or is inaccessible")
	}
	return root, base, nil
}

func writeFiles(path string, files map[string][]byte) error {
	for name, b := range files {
		if filepath.Base(name) != name || !json.Valid(b) {
			return errors.New("invalid fixture file")
		}
		switch name {
		case "responses-turn1.http.json", "responses-turn2.http.json", "model-catalog.http.json", "capture-summary.json":
		default:
			return errors.New("unexpected fixture filename")
		}
	}
	root, base, err := outputRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return errors.New("cannot allocate output staging name")
	}
	stage := ".phase0-" + hex.EncodeToString(nonce[:])
	if err = root.Mkdir(stage, 0700); err != nil {
		return errors.New("cannot create output staging directory")
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	defer func() {
		for _, name := range names {
			_ = root.Remove(filepath.Join(stage, name))
		}
		_ = root.Remove(stage)
	}()
	for _, name := range names {
		f, e := root.OpenFile(filepath.Join(stage, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return errors.New("cannot create fixture")
		}
		_, writeErr := f.Write(files[name])
		syncErr := f.Sync()
		closeErr := f.Close()
		if writeErr != nil || syncErr != nil || closeErr != nil {
			return errors.New("cannot persist fixture")
		}
	}
	if _, err = root.Lstat(base); !os.IsNotExist(err) {
		return errors.New("output directory appeared during capture")
	}
	if err = root.Rename(stage, base); err != nil {
		return errors.New("cannot publish fixture directory")
	}
	return nil
}
