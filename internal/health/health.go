package health

import (
	"fmt"
	"sync"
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
