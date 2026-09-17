package router

import (
	"errors"
	"strings"

	"codex-proxy-for-claude/internal/credentials"
)

// TargetID is the stable, configuration-shaped identity of an upstream target.
type TargetID string

// Target identifies a model within exactly one subscription.
type Target struct {
	Subscription credentials.Subscription
	Model        string
}

// ParseTarget parses the first namespace separator and preserves any separators
// that are part of the provider model identifier.
func ParseTarget(value, separator string) (Target, error) {
	if separator == "" {
		return Target{}, errors.New("target separator must not be empty")
	}
	if value == "" || value != strings.TrimSpace(value) {
		return Target{}, errors.New("target must not be blank or padded")
	}
	subscriptionName, model, ok := strings.Cut(value, separator)
	if !ok || model == "" || model != strings.TrimSpace(model) {
		return Target{}, errors.New("target must contain a subscription and model")
	}
	subscription := credentials.Subscription(subscriptionName)
	if subscription != credentials.Pro && subscription != credentials.Enterprise {
		return Target{}, errors.New("target has unsupported subscription")
	}
	return Target{Subscription: subscription, Model: model}, nil
}

// ID returns the canonical target identity for a configuration separator.
func (t Target) ID(separator string) TargetID {
	return TargetID(string(t.Subscription) + separator + t.Model)
}
