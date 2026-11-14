package phase0

import (
	"bytes"
	"codex-proxy-for-claude/internal/security"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"net/http"
	"os"
	"os/exec"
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
	if len(args) == 0 && os.Args[0] == "phase0-session-guardian" {
		if runProbeGuardian(ctx) != nil {
			return 1
		}
		return 0
	}
	if len(args) > 0 && (args[0] == "probe-run" || args[0] == "probe-scanner-bind") {
		return runProbeCLI(ctx, args, out, diagnostic)
	}
	if len(args) > 0 && args[0] == "probe-secret-launch" {
		_ = launchClaude(args[1:])
		fmt.Fprintln(diagnostic, "phase0_probe_rejected")
		return 1
	}
	if len(args) > 0 && isLegacyCompatVerb(args[0]) {
		if args[0] == "legacy-compat-stage-discard" || args[0] == "legacy-compat-stage-finalize" {
			return runProbeLifecycle(ctx, args, out, diagnostic)
		}
		return runLegacyCompat(ctx, args, out, diagnostic)
	}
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

// The lifecycle engine remains the sole mutation authority. This composition
// layer adds the retained scanner's last-use/identity contract without changing
// Task 1's unbound historical/test callers.
func runProbeLifecycle(ctx context.Context, args []string, out, diagnostic io.Writer) int {
	reject := func() int { fmt.Fprintln(diagnostic, "legacy compatibility operation rejected"); return 1 }
	r, err := lcParse(args)
	if err != nil || !lcStagePath.MatchString(r.stage) {
		return reject()
	}
	suffix := r.stage[len(r.stage)-6:]
	scannerPath := "/private/tmp/codex-proxy-phase0-scanner." + suffix
	if _, err = os.Lstat(scannerPath); os.IsNotExist(err) {
		// A present R24 journal or tombstone for this exact suffix is never
		// papered over as a historical unbound Task 1 stage, even though the
		// scanner directory itself is gone (the normal shape once
		// TombstoneScanner has renamed it away).
		binary := filepath.Join(scannerPath, "secret-scan")
		repo, rerr := os.Getwd()
		if rerr != nil {
			return reject()
		}
		journal := "/private/tmp/codex-proxy-phase0-lifecycle." + suffix
		tombstone := "/private/tmp/codex-proxy-phase0-scanner-tombstone." + suffix
		_, journalErr := os.Lstat(journal)
		_, tombstoneErr := os.Lstat(tombstone)
		if os.IsNotExist(journalErr) && os.IsNotExist(tombstoneErr) {
			return runLegacyCompat(ctx, args, out, diagnostic)
		}
		if journalErr != nil {
			return reject()
		}
		if _, e := os.Lstat(r.stage); !os.IsNotExist(e) {
			return reject()
		}
		if state, serr := security.ReadScannerLifecycle(repo, r.stage, binary); serr != nil || state != security.ScannerTombstoned {
			return reject()
		}
		if security.FinalizeScannerLifecycle(repo, r.stage, binary) != nil {
			return reject()
		}
		fmt.Fprintln(out, "Legacy compatibility operation verified.")
		return 0
	} else if err != nil {
		return reject()
	}
	dir, err := lcOpenDir(scannerPath)
	if err != nil {
		return reject()
	}
	defer dir.close()
	file, err := dir.read("binding.json", 0600, 1)
	if err != nil {
		return reject()
	}
	defer clear(file.data)
	binary := filepath.Join(scannerPath, "secret-scan")
	repo, err := os.Getwd()
	if err != nil {
		return reject()
	}
	if _, e := os.Lstat(binary); os.IsNotExist(e) {
		if _, e = os.Lstat(r.stage); !os.IsNotExist(e) {
			return reject()
		}
		if security.ValidateScannerTeardownRecord(repo, r.stage, binary) != nil || (&legacyCompatEngine{repo: repo}).run(ctx, args) != nil || security.ValidateScannerTeardownRecord(repo, r.stage, binary) != nil || dir.check() != nil || removeProbeScannerDirectory(dir, []string{"binding.json"}) != nil {
			return reject()
		}
		fmt.Fprintln(out, "Legacy compatibility operation verified.")
		return 0
	}
	fd, err := unix.Openat(dir.fd(), "secret-scan", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return reject()
	}
	held := os.NewFile(uintptr(fd), "bound-scanner")
	defer held.Close()
	info, err := held.Stat()
	if err != nil {
		return reject()
	}
	stagePresent := true
	if _, err = os.Lstat(r.stage); os.IsNotExist(err) {
		stagePresent = false
	} else if err != nil {
		return reject()
	}
	validate := func(present bool) error {
		if dir.check() != nil {
			return ErrProbeRejected
		}
		current, e := dir.read("binding.json", 0600, 1)
		if e != nil {
			return ErrProbeRejected
		}
		defer clear(current.data)
		if !os.SameFile(file.info, current.info) || !bytes.Equal(file.data, current.data) {
			return ErrProbeRejected
		}
		currentInfo, e := os.Lstat(binary)
		if e != nil || !os.SameFile(info, currentInfo) || info.Mode() != currentInfo.Mode() || info.Size() != currentInfo.Size() || !info.ModTime().Equal(currentInfo.ModTime()) {
			return ErrProbeRejected
		}
		if present {
			return security.ValidateScannerBinding(repo, r.stage, binary)
		}
		return security.ValidateRemovedStageScannerBinding(repo, r.stage, binary)
	}
	if validate(stagePresent) != nil {
		return reject()
	}
	scanArgs := []string{"scan", "--repo", repo, "--compat", filepath.Join(repo, lcCompat)}
	if stagePresent {
		scanArgs = append(scanArgs, "--stage", r.stage)
	}
	scanCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(scanCtx, binary, scanArgs...)
	command.Env = []string{"GOTRACEBACK=none"}
	command.Stderr = io.Discard
	output := &ownedOutput{limit: 64}
	defer output.Destroy()
	command.Stdout = output
	command.WaitDelay = time.Second
	if command.Run() != nil || !bytes.Equal(output.bytes, []byte("clean\n")) || validate(stagePresent) != nil {
		return reject()
	}
	// R24 step 1: record scan_passed before any destructive Task 1 mutation.
	if security.MarkScannerScanPassed(repo, r.stage, binary) != nil {
		return reject()
	}
	if (&legacyCompatEngine{repo: repo}).run(ctx, args) != nil || validate(false) != nil {
		return reject()
	}
	// R24 steps 2-7: record stage_removed (MarkScannerStageRemoved itself
	// requires the stage to already be gone), atomically tombstone the whole
	// still-bound scanner directory, then delete the tombstone and journal.
	// This replaces the old two-name Unlinkat teardown entirely.
	if security.MarkScannerStageRemoved(repo, r.stage, binary) != nil {
		return reject()
	}
	if security.TombstoneScanner(repo, r.stage, binary) != nil {
		return reject()
	}
	if security.FinalizeScannerLifecycle(repo, r.stage, binary) != nil {
		return reject()
	}
	fmt.Fprintln(out, "Legacy compatibility operation verified.")
	return 0
}

func removeProbeScannerDirectory(dir *lcDir, names []string) error {
	if dir.check() != nil {
		return ErrProbeRejected
	}
	for _, name := range names {
		if name != "secret-scan" && name != "binding.json" {
			return ErrProbeRejected
		}
		if unix.Unlinkat(dir.fd(), name, 0) != nil {
			return ErrProbeRejected
		}
	}
	if unix.Fsync(dir.fd()) != nil || dir.check() != nil {
		return ErrProbeRejected
	}
	parent, err := lcOpenDir(filepath.Dir(dir.path))
	if err != nil {
		return ErrProbeRejected
	}
	defer parent.close()
	if unix.Unlinkat(parent.fd(), filepath.Base(dir.path), unix.AT_REMOVEDIR) != nil || unix.Fsync(parent.fd()) != nil {
		return ErrProbeRejected
	}
	return nil
}

func runProbeCLI(ctx context.Context, args []string, out, diagnostic io.Writer) (code int) {
	code = 1
	defer func() {
		if recover() != nil {
			fmt.Fprintln(diagnostic, "phase0_probe_rejected")
			code = 1
		}
	}()
	reject := func() int { fmt.Fprintln(diagnostic, "phase0_probe_rejected"); return 1 }
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if args[0] == "probe-scanner-bind" {
		var repo, stage, binary string
		flags.StringVar(&repo, "repo", "", "")
		flags.StringVar(&stage, "stage", "", "")
		flags.StringVar(&binary, "binary", "", "")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || repo == "" || stage == "" || binary == "" || ctx.Err() != nil {
			return reject()
		}
		// The R24 durable lifecycle journal must exist and be held in
		// "preparing" before BindScanner may publish binding.json.
		// PrepareScannerLifecycle refuses to run twice for the same suffix,
		// so a retried call (whether the prior attempt only got as far as
		// preparing, or already completed binding) is unaffected by this
		// failing here; BindScanner's own idempotent replay handles the
		// already-bound case below.
		if security.PrepareScannerLifecycle(repo, stage, binary) != nil {
			state, serr := security.ReadScannerLifecycle(repo, stage, binary)
			if serr != nil || (state != security.ScannerPreparing && state != security.ScannerBound) {
				return reject()
			}
		}
		if security.BindScanner(repo, stage, binary) != nil {
			return reject()
		}
		fmt.Fprintln(out, "bound")
		return 0
	}
	var o ProbeOptions
	flags.StringVar(&o.Listen, "listen", "", "")
	flags.StringVar(&o.Stage, "stage", "", "")
	flags.StringVar(&o.ProAuthFile, "pro-auth-file", "", "")
	flags.DurationVar(&o.Timeout, "timeout", 30*time.Minute, "")
	seen := map[string]bool{}
	for i := 1; i < len(args) && args[i] != "--"; i += 2 {
		if i+1 >= len(args) || seen[args[i]] || strings.Contains(args[i], "=") {
			return reject()
		}
		seen[args[i]] = true
	}
	if flags.Parse(args[1:]) != nil {
		return reject()
	}
	o.Command = flags.Args()
	if len(o.Command) != 1 || o.Command[0] != "claude" || o.Listen == "" || !lcStagePath.MatchString(o.Stage) || !filepath.IsAbs(o.ProAuthFile) || filepath.Clean(o.ProAuthFile) != o.ProAuthFile || o.Timeout <= 0 || o.Timeout > 30*time.Minute {
		return reject()
	}
	if err := RunProbe(ctx, o); err != nil {
		if errors.Is(err, errProbeSourceChanged) {
			fmt.Fprintln(out, "changed")
			return 1
		}
		return reject()
	}
	fmt.Fprintln(out, "unchanged")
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
