//go:build !darwin

package settingsbackup

import "context"

// The protected offline settings-mutation helper is Darwin-only in v1: every
// other platform reports the fixed unavailable result before any read.
type unavailableInspector struct{}

// NewProcessInspector returns the fixed-unavailable inspector.
func NewProcessInspector() ProcessInspector { return unavailableInspector{} }

func (unavailableInspector) Inspect(context.Context) error { return ErrPreflightUnavailable }

func renameNoReplace(int, string, int, string) error { return ErrPreflightUnavailable }
