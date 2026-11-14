package transition

import (
	"context"

	"codex-proxy-for-claude/internal/provider"
)

// SessionCoordinator is the bounded transition coordinator. Until Task 14 it
// is a compiling skeleton: both entry points return the fixed not_implemented
// error without dispatching, persisting, allocating, or starting goroutines.
type SessionCoordinator struct{}

func NewSessionCoordinator() *SessionCoordinator { return &SessionCoordinator{} }

func (*SessionCoordinator) PrepareInference(context.Context, PrepareInput) (PreparedRequest, error) {
	return nil, provider.ErrNotImplemented
}

func (*SessionCoordinator) ProjectForCount(context.Context, PrepareInput) (CountProjection, error) {
	return nil, provider.ErrNotImplemented
}
