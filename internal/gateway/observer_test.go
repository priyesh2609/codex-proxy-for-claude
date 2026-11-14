package gateway

import (
	"context"
	"io"
	"net/http"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

func nativeBinding(target transition.Target) provider.Binding {
	return provider.Binding{Provider: provider.KindAnthropic, RequestedModel: target.RequestedModel,
		ActualModel: target.RequestedModel, AccountRoute: provider.RouteActiveOAuth}
}

func commitVia(w http.ResponseWriter) provider.DownstreamCommit {
	committed := false
	return provider.DownstreamCommit{
		WriteHeader: func() { committed = true; w.WriteHeader(http.StatusOK) },
		Committed:   func() bool { return committed },
	}
}

type adapterScript func(ctx context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome

func scripted(script adapterScript) serveFunc {
	return func(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ provider.BodyView,
		target transition.Target, _ *modelregistry.Selection, observer provider.Observer) provider.Outcome {
		return script(ctx, w, target, observer)
	}
}

// TestObserverLifecycleMatrix proves the path-specific terminal sequence of
// every inference exit, with the body and snapshot valid during callbacks
// and PreparedRequest.Release -> Snapshot.Release -> outer body last.
func TestObserverLifecycleMatrix(t *testing.T) {
	releases := []string{"prepared.body.invalidate", "prepared.release", "snapshot.release", "body.invalidate"}
	commitThen := func(outcome provider.Outcome) adapterScript {
		return func(_ context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome {
			if observer.CommitResponse(nativeBinding(target), commitVia(w)) != provider.AcceptCommitted {
				t.Error("fake coordinator did not accept")
			}
			_, _ = io.WriteString(w, "partial")
			return outcome
		}
	}
	rejectWith := func(failure provider.FailureClass, outcome provider.Outcome) adapterScript {
		return func(_ context.Context, w http.ResponseWriter, _ transition.Target, observer provider.Observer) provider.Outcome {
			if observer.Reject(failure) == provider.RejectRecorded {
				w.WriteHeader(http.StatusBadRequest)
			}
			return outcome
		}
	}
	for _, tc := range []struct {
		name       string
		setup      func(*fakeObserver)
		script     adapterScript
		middle     []string
		status     int
		panics     bool
		terminated int
	}{
		{name: "accepted complete", script: commitThen(provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostComplete}),
			middle: []string{"observer.commit", "observer.finished:complete"}, status: 200},
		{name: "post-accept client cancel", script: commitThen(provider.Outcome{Accepted: true, Status: 200, Stream: true, PostCommit: provider.PostClientCanceled}),
			middle: []string{"observer.commit", "observer.finished:client_canceled"}, status: 200},
		{name: "post-accept stream failure", script: commitThen(provider.Outcome{Accepted: true, Status: 200, Stream: true, PostCommit: provider.PostStreamFailure}),
			middle: []string{"observer.commit", "observer.finished:stream_failure"}, status: 200},
		{name: "post-accept downstream stall", script: commitThen(provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostDownstreamStall}),
			middle: []string{"observer.commit", "observer.finished:downstream_stall"}, status: 200},
		{name: "precommit reject recorded", script: rejectWith(provider.FailureUpstreamStatus, provider.Outcome{Status: 400, Failure: provider.FailureUpstreamStatus}),
			middle: []string{"observer.reject:upstream_status"}, status: 400},
		{name: "pre-accept cancel via reject", setup: func(o *fakeObserver) { o.reject = provider.RejectCanceled },
			script: rejectWith(provider.FailureCanceled, provider.Outcome{Failure: provider.FailureCanceled}),
			middle: []string{"observer.reject:canceled"}, status: 200},
		{name: "reject conflict", setup: func(o *fakeObserver) { o.reject = provider.RejectConflict },
			script: func(_ context.Context, w http.ResponseWriter, _ transition.Target, observer provider.Observer) provider.Outcome {
				observer.Reject(provider.FailureTransport)
				w.WriteHeader(http.StatusServiceUnavailable)
				return provider.Outcome{Failure: provider.FailureAcceptanceConflict}
			},
			middle: []string{"observer.reject:transport"}, status: 503},
		{name: "commit canceled", setup: func(o *fakeObserver) { o.accept = provider.AcceptCanceled },
			script: func(_ context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome {
				observer.CommitResponse(nativeBinding(target), commitVia(w))
				return provider.Outcome{Status: 200, Failure: provider.FailureCanceled}
			},
			middle: []string{"observer.commit"}, status: 200},
		{name: "commit conflict", setup: func(o *fakeObserver) { o.accept = provider.AcceptConflict },
			script: func(_ context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome {
				observer.CommitResponse(nativeBinding(target), commitVia(w))
				w.WriteHeader(http.StatusServiceUnavailable)
				return provider.Outcome{Status: 200, Failure: provider.FailureAcceptanceConflict}
			},
			middle: []string{"observer.commit"}, status: 503},
		{name: "commit write failed", setup: func(o *fakeObserver) { o.accept = provider.AcceptWriteFailed },
			script: func(_ context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome {
				observer.CommitResponse(nativeBinding(target), commitVia(w))
				w.WriteHeader(http.StatusInternalServerError)
				return provider.Outcome{Status: 200, Failure: provider.FailureCommitInvariant}
			},
			middle: []string{"observer.commit"}, status: 500},
		{name: "invalid outcome before commit", script: rejectWith(provider.FailureUpstreamStatus, provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostComplete}),
			middle: []string{"observer.reject:upstream_status", "observer.terminate:true"}, status: 400, panics: true, terminated: 1},
		{name: "mismatched failure", script: func(_ context.Context, _ http.ResponseWriter, _ transition.Target, observer provider.Observer) provider.Outcome {
			observer.Reject(provider.FailureTransport)
			return provider.Outcome{Failure: provider.FailureTranslation}
		}, middle: []string{"observer.reject:transport", "observer.terminate:false"}, status: 500, terminated: 1},
		{name: "no observer call", script: func(context.Context, http.ResponseWriter, transition.Target, provider.Observer) provider.Outcome {
			return provider.Outcome{Failure: provider.FailureTransport}
		}, middle: []string{"observer.terminate:false"}, status: 500, terminated: 1},
		{name: "invalid outcome shape", script: func(_ context.Context, _ http.ResponseWriter, _ transition.Target, observer provider.Observer) provider.Outcome {
			observer.Reject(provider.FailureTransport)
			return provider.Outcome{}
		}, middle: []string{"observer.reject:transport", "observer.terminate:false"}, status: 500, terminated: 1},
		{name: "accepted but unaccepted outcome", script: commitThen(provider.Outcome{Status: 200, Failure: provider.FailureTransport}),
			middle: []string{"observer.commit", "observer.terminate:true"}, status: 200, panics: true, terminated: 1},
		{name: "second path forbidden", script: func(_ context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome {
			observer.Reject(provider.FailureTransport)
			if observer.CommitResponse(nativeBinding(target), commitVia(w)) == provider.AcceptCommitted {
				t.Error("second observer path permitted a commit")
			}
			return provider.Outcome{Failure: provider.FailureTransport}
		}, middle: []string{"observer.reject:transport", "observer.terminate:false"}, status: 500, terminated: 1},
		{name: "adapter calls Finished", script: func(_ context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome {
			observer.CommitResponse(nativeBinding(target), commitVia(w))
			observer.Finished(provider.PostComplete)
			return provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostComplete}
		}, middle: []string{"observer.commit", "observer.terminate:true"}, status: 200, panics: true, terminated: 1},
		{name: "adapter calls TerminateInternalPanic", script: func(_ context.Context, _ http.ResponseWriter, _ transition.Target, observer provider.Observer) provider.Outcome {
			observer.TerminateInternalPanic(false)
			return provider.Outcome{Failure: provider.FailureTransport}
		}, middle: []string{"observer.terminate:false"}, status: 500, terminated: 1},
		{name: "callback panic", setup: func(o *fakeObserver) { o.panicOnCommit = true },
			script: commitThen(provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostComplete}),
			middle: []string{"observer.commit", "observer.terminate:false"}, status: 200, panics: true, terminated: 1},
		{name: "adapter panic before commit", script: func(context.Context, http.ResponseWriter, transition.Target, provider.Observer) provider.Outcome {
			panic("adapter")
		}, middle: []string{"observer.terminate:false"}, status: 200, panics: true, terminated: 1},
		{name: "adapter panic after commit", script: func(_ context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome {
			observer.CommitResponse(nativeBinding(target), commitVia(w))
			panic("adapter")
		}, middle: []string{"observer.commit", "observer.terminate:true"}, status: 200, panics: true, terminated: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHarness(t)
			if tc.setup != nil {
				tc.setup(x.observer)
			}
			x.native.serve = scripted(tc.script)
			got := x.post("/anthropic/v1/messages", modelBody("claude-native"))
			want := append(append([]string{"snapshot.acquire", "coordinator.prepare", "adapter.native"}, tc.middle...), releases...)
			assertEvents(t, x.log.list(), want...)
			if (got.panicked != nil) != tc.panics {
				t.Fatalf("panicked=%v want %v", got.panicked, tc.panics)
			}
			if got.Code != tc.status {
				t.Fatalf("status=%d want %d", got.Code, tc.status)
			}
			if x.log.count("observer.terminate") != tc.terminated || x.log.count("adapter.invalid-borrow") != 0 {
				t.Fatalf("terminations=%d events=%q", x.log.count("observer.terminate"), x.log.list())
			}
			if len(x.terminators) != 1 {
				t.Fatalf("registered terminators=%d", len(x.terminators))
			}
		})
	}
}

// raceObserver models the coordinator's pending -> accepted|canceled phase.
type raceObserver struct {
	*fakeObserver
	mu    sync.Mutex
	phase string
}

func (o *raceObserver) cancel() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.phase == "pending" {
		o.phase = "canceled"
		o.log.add("watcher.canceled")
	}
}

// TestObserverCancellationCommitRaceBothOrders drives both orders of the
// cancellation/commit race with barriers and proves the same release
// sequence after each resolved terminal state.
func TestObserverCancellationCommitRaceBothOrders(t *testing.T) {
	for _, cancelFirst := range []bool{true, false} {
		x := newHarness(t)
		race := &raceObserver{fakeObserver: x.observer, phase: "pending"}
		race.commitHook = func() provider.AcceptanceResult {
			race.mu.Lock()
			defer race.mu.Unlock()
			if race.phase == "canceled" {
				return provider.AcceptCanceled
			}
			race.phase = "accepted"
			return provider.AcceptCommitted
		}
		x.coordinator.observer = race.fakeObserver
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		x.native.serve = scripted(func(ctx context.Context, w http.ResponseWriter, target transition.Target, observer provider.Observer) provider.Outcome {
			ready, done := make(chan struct{}), make(chan struct{})
			go func() {
				<-ready
				cancel()
				race.cancel()
				close(done)
			}()
			if cancelFirst {
				close(ready)
				<-done
			}
			result := observer.CommitResponse(nativeBinding(target), commitVia(w))
			if !cancelFirst {
				close(ready)
				<-done
			}
			if result != provider.AcceptCommitted {
				return provider.Outcome{Status: 200, Failure: provider.FailureCanceled}
			}
			return provider.Outcome{Accepted: true, Status: 200, Stream: true, PostCommit: provider.PostClientCanceled}
		})
		body := modelBody("claude-native")
		x.do(ctx, newJSONRequest(http.MethodPost, "/anthropic/v1/messages", body), body)
		middle := []string{"observer.commit", "watcher.canceled"}
		if cancelFirst {
			middle = []string{"watcher.canceled", "observer.commit"}
		} else {
			middle = []string{"observer.commit", "observer.finished:client_canceled"}
		}
		want := append(append([]string{"snapshot.acquire", "coordinator.prepare", "adapter.native"}, middle...),
			"prepared.body.invalidate", "prepared.release", "snapshot.release", "body.invalidate")
		assertEvents(t, x.log.list(), want...)
	}
}

func TestTrackingObserverPairing(t *testing.T) {
	log := &eventLog{}
	for _, tc := range []struct {
		accept  provider.AcceptanceResult
		failure provider.FailureClass
	}{
		{provider.AcceptCanceled, provider.FailureCanceled},
		{provider.AcceptConflict, provider.FailureAcceptanceConflict},
		{provider.AcceptWriteFailed, provider.FailureCommitInvariant},
	} {
		tracker := newTrackingObserver(&fakeObserver{log: log, accept: tc.accept})
		tracker.CommitResponse(provider.Binding{}, provider.DownstreamCommit{WriteHeader: func() {}, Committed: func() bool { return false }})
		tracker.close()
		if !tracker.pairs(provider.Outcome{Failure: tc.failure}) || tracker.pairs(provider.Outcome{Failure: provider.FailureTransport}) {
			t.Errorf("%s pairing wrong", tc.accept)
		}
	}
	for _, tc := range []struct {
		reject  provider.RejectionResult
		failure provider.FailureClass
	}{
		{provider.RejectRecorded, provider.FailureTranslation},
		{provider.RejectCanceled, provider.FailureCanceled},
		{provider.RejectConflict, provider.FailureAcceptanceConflict},
	} {
		tracker := newTrackingObserver(&fakeObserver{log: log, reject: tc.reject})
		tracker.Reject(provider.FailureTranslation)
		tracker.close()
		if !tracker.pairs(provider.Outcome{Failure: tc.failure}) || tracker.pairs(provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostComplete}) {
			t.Errorf("%s pairing wrong", tc.reject)
		}
	}
	// Invalid inputs are violations and never reach the prepared observer.
	tracker := newTrackingObserver(&fakeObserver{log: log})
	if tracker.Reject(provider.FailureInternalPanic) == provider.RejectRecorded || tracker.pairs(provider.Outcome{Failure: provider.FailureInternalPanic}) {
		t.Fatal("internal-panic rejection accepted")
	}
	// Calls after the adapter returned are violations: the wrapper is not retainable.
	tracker = newTrackingObserver(&fakeObserver{log: log, reject: provider.RejectRecorded})
	tracker.close()
	if tracker.Reject(provider.FailureTransport) == provider.RejectRecorded {
		t.Fatal("retained wrapper forwarded a call")
	}
	if log.count("observer.reject:internal_panic") != 0 || log.count("observer.reject:transport") != 0 {
		t.Fatalf("violations reached the prepared observer: %q", log.list())
	}
}

// blockingObserver parks its first callback until released.
type blockingObserver struct {
	*fakeObserver
	entered, release chan struct{}
}

func (o *blockingObserver) CommitResponse(b provider.Binding, c provider.DownstreamCommit) provider.AcceptanceResult {
	close(o.entered)
	<-o.release
	return o.fakeObserver.CommitResponse(b, c)
}

func (o *blockingObserver) Reject(f provider.FailureClass) provider.RejectionResult {
	o.log.add("observer.reject:" + string(f))
	return o.reject
}

// TestTrackingObserverConcurrentPathsClaimAtomically holds CommitResponse
// inside the prepared observer while a concurrent Reject arrives: only the
// first path reaches the inner observer, and pairing while the callback is
// still in flight is a violation.
func TestTrackingObserverConcurrentPathsClaimAtomically(t *testing.T) {
	log := &eventLog{}
	inner := &blockingObserver{fakeObserver: &fakeObserver{log: log, accept: provider.AcceptCommitted, reject: provider.RejectRecorded},
		entered: make(chan struct{}), release: make(chan struct{})}
	tracker := newTrackingObserver(inner)
	done := make(chan provider.AcceptanceResult)
	go func() {
		done <- tracker.CommitResponse(provider.Binding{}, provider.DownstreamCommit{WriteHeader: func() {}, Committed: func() bool { return true }})
	}()
	<-inner.entered
	if tracker.Reject(provider.FailureTransport) == provider.RejectRecorded {
		t.Fatal("concurrent Reject was forwarded")
	}
	tracker.close()
	if tracker.pairs(provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostComplete}) {
		t.Fatal("pairing accepted while the commit was in flight")
	}
	close(inner.release)
	if <-done != provider.AcceptCommitted {
		t.Fatal("in-flight commit lost")
	}
	assertEvents(t, log.list(), "observer.commit")

	// Without the concurrent call, the same sequence pairs once the
	// callback has returned.
	log = &eventLog{}
	inner = &blockingObserver{fakeObserver: &fakeObserver{log: log, accept: provider.AcceptCommitted},
		entered: make(chan struct{}), release: make(chan struct{})}
	tracker = newTrackingObserver(inner)
	go func() {
		<-inner.entered
		close(inner.release)
	}()
	tracker.CommitResponse(provider.Binding{}, provider.DownstreamCommit{WriteHeader: func() {}, Committed: func() bool { return true }})
	tracker.close()
	if !tracker.pairs(provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostComplete}) {
		t.Fatal("completed commit did not pair")
	}
}

// TestObserverTerminalTransportCoversEveryTerminalEvent proves every valid
// terminal observer event maps to one closed section-13 transport outcome
// with the commitment state the observer contract implies, and nothing
// else maps at all.
func TestObserverTerminalTransportCoversEveryTerminalEvent(t *testing.T) {
	failures := map[provider.FailureClass]diagnostics.TransportOutcome{
		provider.FailureUpstreamStatus:     diagnostics.TransportUpstreamError,
		provider.FailureTransport:          diagnostics.TransportConnectError,
		provider.FailureTranslation:        diagnostics.TransportNotDispatched,
		provider.FailureCanceled:           diagnostics.TransportClientCanceled,
		provider.FailureAcceptanceConflict: diagnostics.TransportAcceptanceConflict,
		provider.FailureCommitInvariant:    diagnostics.TransportCommitInvariant,
		provider.FailureInternalPanic:      diagnostics.TransportInternalPanic,
	}
	for failure, want := range failures {
		if !failure.Valid() {
			t.Fatalf("test table has invalid failure %q", failure)
		}
		got, committed, ok := TerminalTransport(transition.TerminalEvent{Failure: failure})
		if !ok || got != want || committed || !got.Valid() {
			t.Errorf("%s -> %q committed=%v ok=%v", failure, got, committed, ok)
		}
	}
	posts := map[provider.PostCommitOutcome]diagnostics.TransportOutcome{
		provider.PostComplete:        diagnostics.TransportComplete,
		provider.PostStreamFailure:   diagnostics.TransportStreamError,
		provider.PostClientCanceled:  diagnostics.TransportClientCanceled,
		provider.PostDownstreamStall: diagnostics.TransportDownstreamStall,
		provider.PostInternalPanic:   diagnostics.TransportInternalPanic,
	}
	for post, want := range posts {
		got, committed, ok := TerminalTransport(transition.TerminalEvent{PostCommit: post})
		if !ok || got != want || !committed || !got.Valid() {
			t.Errorf("%s -> %q committed=%v ok=%v", post, got, committed, ok)
		}
	}
	for _, ev := range []transition.TerminalEvent{
		{}, {Failure: "unknown"}, {PostCommit: "unknown"},
		{Failure: provider.FailureTransport, PostCommit: provider.PostComplete},
	} {
		if got, _, ok := TerminalTransport(ev); ok || got != "" {
			t.Errorf("invalid terminal event %+v mapped to %q", ev, got)
		}
	}
}

func TestObserverHandoffDiagnosticsCoversEveryReport(t *testing.T) {
	directions := []transition.Direction{transition.DirectionNone, transition.DirectionAnthropicToOpenAI, transition.DirectionOpenAIToAnthropic}
	outcomes := []transition.HandoffOutcome{transition.HandoffNotNeeded, transition.HandoffGenerated, transition.HandoffReused,
		transition.HandoffDisabled, transition.HandoffFailedOpen}
	failures := []transition.HandoffFailure{transition.HandoffFailureNone, transition.HandoffFailureTimeout,
		transition.HandoffFailureCapacity, transition.HandoffFailureInvalidOutput, transition.HandoffFailureInvalidRequest, transition.HandoffFailureCredentialMissing,
		transition.HandoffFailureProvider, transition.HandoffFailureAnchorMissing, transition.HandoffFailureAnchorMismatch,
		transition.HandoffFailureEvicted, transition.HandoffFailureCanceled}
	for _, d := range directions {
		for _, o := range outcomes {
			for _, f := range failures {
				gd, gout, gf, ok := HandoffDiagnostics(transition.HandoffReport{Direction: d, Outcome: o, Failure: f})
				if !ok || string(gd) != string(d) || string(gout) != string(o) || string(gf) != string(f) {
					t.Fatalf("%s/%s/%s -> %q/%q/%q ok=%v", d, o, f, gd, gout, gf, ok)
				}
			}
		}
	}
	if _, _, _, ok := HandoffDiagnostics(transition.HandoffReport{Direction: "sideways", Outcome: transition.HandoffGenerated, Failure: transition.HandoffFailureNone}); ok {
		t.Fatal("invalid direction mapped")
	}
}
