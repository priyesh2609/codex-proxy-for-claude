//go:build liveacceptance

package acceptance

import (
	"context"
	"os"
)

// This file, gateway_live_test.go, and live_testmain_test.go are the whole
// liveacceptance-tagged surface. The historical Enterprise/overflow dispatch
// (TestLiveAcceptance) and the Pro-pinned diagnostic that lived here were
// removed, not kept beside the gateway harness: their ledgers are consumed,
// zero Enterprise-bearing inference is authorized, and
// TestGatewayLiveAcceptance is the sole live entry point.

// liveRootContext is the signal-aware root context TestMain creates after the
// shared pre-secret bootstrap; SIGINT, SIGTERM, and SIGQUIT cancel it. It is
// assigned only by TestMain, never by a package initializer.
var liveRootContext context.Context

// liveArmed reports the exact command-scoped arming value; any other value,
// including an empty or padded one, is unarmed.
func liveArmed() bool { return os.Getenv(GatewayArmingEnv) == gatewayArmingValue }
