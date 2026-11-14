package health

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

type Status struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Plan   string `json:"plan,omitempty"`
}

type Registry struct {
	mu       sync.RWMutex
	statuses map[string]Status
}

func NewRegistry() *Registry {
	return &Registry{statuses: map[string]Status{
		"pro":        {Name: "pro", Status: "pending"},
		"enterprise": {Name: "enterprise", Status: "pending"},
	}}
}

func (r *Registry) Set(name, status, plan string) error {
	if name != "pro" && name != "enterprise" {
		return fmt.Errorf("unknown subscription %q", name)
	}
	if status != "pending" && status != "ok" && status != "needs-reauth" && status != "unknown" {
		return fmt.Errorf("unknown auth status %q", status)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statuses[name] = Status{Name: name, Status: status, Plan: plan}
	return nil
}

func (r *Registry) All() []Status {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return []Status{r.statuses["pro"], r.statuses["enterprise"]}
}

func (r *Registry) Ready() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.statuses["pro"].Status == "ok" || r.statuses["enterprise"].Status == "ok"
}

// Component is one closed local readiness dependency (spec section 11.2).
type Component string

const (
	ComponentStorage            Component = "storage"
	ComponentConfiguration      Component = "configuration"
	ComponentClientKeys         Component = "client_keys"
	ComponentDispatcher         Component = "dispatcher"
	ComponentAnthropicTransport Component = "anthropic_transport"
)

// componentOrder is the fixed order of the local array.
var componentOrder = [...]Component{
	ComponentStorage, ComponentConfiguration, ComponentClientKeys, ComponentDispatcher, ComponentAnthropicTransport,
}

// Check reports whether one local dependency is ready. It must be local and
// bounded: readiness never probes a provider or an incoming credential.
type Check func(context.Context) bool

// checkTimeout bounds one local dependency check.
const checkTimeout = 2 * time.Second

// maxPlanBytes bounds the optional retained plan label.
const maxPlanBytes = 64

// Readiness is the immutable set of local dependency checks behind
// GET /ready. Codex account status is reported but never controls the
// top-level result.
type Readiness struct {
	checks [len(componentOrder)]Check
}

// ErrReadinessIncomplete rejects a readiness set that omits a component or
// names an unknown one.
var ErrReadinessIncomplete = errors.New("readiness_checks_incomplete")

// NewReadiness requires exactly one check per closed component.
func NewReadiness(checks map[Component]Check) (*Readiness, error) {
	if len(checks) != len(componentOrder) {
		return nil, ErrReadinessIncomplete
	}
	r := &Readiness{}
	for i, component := range componentOrder {
		check := checks[component]
		if check == nil {
			return nil, ErrReadinessIncomplete
		}
		r.checks[i] = check
	}
	return r, nil
}

// AnthropicReadiness is the fixed native transport description. The proxy
// never holds or validates the per-request Claude credential.
type AnthropicReadiness struct {
	Status string `json:"status"`
	Auth   string `json:"auth"`
}

// LocalFailure names one failed local component with the literal "error".
type LocalFailure struct {
	Component Component `json:"component"`
	Status    string    `json:"status"`
}

// Report is the GET /ready body. Local is present only on failure.
type Report struct {
	OK        bool               `json:"ok"`
	Anthropic AnthropicReadiness `json:"anthropic"`
	Providers []Status           `json:"providers"`
	Local     []LocalFailure     `json:"local,omitempty"`
}

// Evaluate runs every local check (each bounded and panic-safe) and returns
// the report: ok exactly when every local dependency is ready. The provider
// array always has pro then enterprise, whatever their status.
func (r *Readiness) Evaluate(ctx context.Context, statuses *Registry) Report {
	report := Report{
		OK:        true,
		Anthropic: AnthropicReadiness{Status: "configured", Auth: "per_request"},
		Providers: statuses.readinessStatuses(),
	}
	for i, component := range componentOrder {
		var check Check
		if r != nil {
			check = r.checks[i]
		}
		if !runCheck(ctx, check) {
			report.OK = false
			report.Local = append(report.Local, LocalFailure{Component: component, Status: "error"})
		}
	}
	return report
}

func runCheck(parent context.Context, check Check) (ready bool) {
	if check == nil {
		return false
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, checkTimeout)
	defer cancel()
	defer func() {
		if recover() != nil {
			ready = false
		}
	}()
	return check(ctx)
}

// readinessStatuses returns exactly the two Codex entries in fixed order,
// keeping a plan only when it is visible ASCII of at most 64 bytes. A nil
// registry reports both accounts unknown.
func (r *Registry) readinessStatuses() []Status {
	if r == nil {
		return []Status{{Name: "pro", Status: "unknown"}, {Name: "enterprise", Status: "unknown"}}
	}
	out := r.All()
	for i := range out {
		switch out[i].Status {
		case "pending", "ok", "needs-reauth", "unknown":
		default:
			out[i].Status = "unknown"
		}
		if !visiblePlan(out[i].Plan) {
			out[i].Plan = ""
		}
	}
	return out
}

func visiblePlan(plan string) bool {
	if len(plan) > maxPlanBytes {
		return false
	}
	for i := 0; i < len(plan); i++ {
		if plan[i] < 0x21 || plan[i] > 0x7e {
			return false
		}
	}
	return true
}
