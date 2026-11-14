package meter

import "codex-proxy-for-claude/internal/credentials"

// Provider, AccountRoute, and RequestKind are the meter-owned persisted
// vocabularies of schema 12. credentials.Subscription stays Codex-only:
// active-oauth exists only here, never in credential or router enums.
type Provider string

const (
	ProviderOpenAI    Provider = "openai"
	ProviderAnthropic Provider = "anthropic"
)

func (p Provider) Valid() bool { return p == ProviderOpenAI || p == ProviderAnthropic }

type AccountRoute string

const (
	RoutePro         AccountRoute = "pro"
	RouteEnterprise  AccountRoute = "enterprise"
	RouteActiveOAuth AccountRoute = "active-oauth"
)

func (r AccountRoute) Valid() bool {
	return r == RoutePro || r == RouteEnterprise || r == RouteActiveOAuth
}

type RequestKind string

const (
	KindInference RequestKind = "inference"
	KindHandoff   RequestKind = "handoff"
)

func (k RequestKind) Valid() bool { return k == KindInference || k == KindHandoff }

// validAttribution enforces the schema-12 matrix: OpenAI uses a Codex
// subscription equal to its route; Anthropic uses active-oauth with no Codex
// subscription.
func validAttribution(provider Provider, route AccountRoute, subscription *credentials.Subscription) bool {
	switch provider {
	case ProviderOpenAI:
		return (route == RoutePro || route == RouteEnterprise) && subscription != nil &&
			*subscription == credentials.Subscription(route)
	case ProviderAnthropic:
		return route == RouteActiveOAuth && subscription == nil
	default:
		return false
	}
}

// validKindParent enforces the schema-12 rule: inference has no parent; a
// handoff row names the target inference request that initiated it, which is
// never itself.
func validKindParent(kind RequestKind, parent *string, requestID string) bool {
	switch kind {
	case KindInference:
		return parent == nil
	case KindHandoff:
		return parent != nil && requiredStrings(*parent) && *parent != requestID
	default:
		return false
	}
}

// Canonical endpoint vocabularies accepted for new request-log rows. They are
// the values current code emits; the schema additionally tolerates three
// historical hello-preflight paths that no current writer produces.
var canonicalIncomingEndpoints = map[string]bool{}

func init() {
	for _, base := range []string{"/anthropic", "/s/pro/anthropic", "/s/enterprise/anthropic"} {
		for _, tail := range []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/models", "/v1/models/{model}", "/unknown"} {
			canonicalIncomingEndpoints[base+tail] = true
		}
	}
}

var canonicalUpstreamEndpoints = map[string]bool{
	"https://chatgpt.com/backend-api/codex/responses":    true,
	"https://api.anthropic.com/v1/messages":              true,
	"https://api.anthropic.com/v1/messages/count_tokens": true,
	"https://api.anthropic.com/v1/models":                true,
	"https://api.anthropic.com/v1/models/{model}":        true,
}
