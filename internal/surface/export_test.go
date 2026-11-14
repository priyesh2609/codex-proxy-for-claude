package surface

import "time"

// SetCodexDownstreamWriteTimeoutForTest shortens the Codex per-write
// deadline and returns the restore function.
func SetCodexDownstreamWriteTimeoutForTest(d time.Duration) (restore func()) {
	previous := codexDownstreamWriteTimeout.Swap(int64(d))
	return func() { codexDownstreamWriteTimeout.Store(previous) }
}
