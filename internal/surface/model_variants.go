package surface

import (
	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/router"
)

// requestedModelSelection adapts one registry Selection to the router inputs
// the Anthropic surface drives. Model selection, generated variants,
// compatibility forms, and denylist/collision rules live in modelregistry.
type requestedModelSelection struct {
	alias           string
	targets         []filteredTarget
	overrideTargets []config.AliasTarget
	serviceTier     canonical.ServiceTier
	oneMillion      bool
}

type filteredTarget struct {
	target router.Target
	id     router.TargetID
	model  codex.Model
	weight int
}

// acquireSnapshot takes exactly one catalogue lookup per subscription for the
// request and returns the matching immutable registry snapshot. The caller
// must defer Release. A rejected refresh keeps the last valid snapshot and is
// reported through Dependencies.RegistryRejected.
func (h *Handler) acquireSnapshot() *modelregistry.CatalogSnapshot {
	snapshot, err := h.registry.Observe(map[credentials.Subscription][]codex.Model{
		credentials.Pro:        h.deps.Catalog(credentials.Pro),
		credentials.Enterprise: h.deps.Catalog(credentials.Enterprise),
	})
	if err != nil && h.deps.RegistryRejected != nil {
		h.deps.RegistryRejected(modelregistry.RejectionCode(err))
	}
	return snapshot
}

func (h *Handler) selectRequestedModel(snapshot *modelregistry.CatalogSnapshot, requested string, pin *credentials.Subscription) (requestedModelSelection, bool) {
	selection, found := snapshot.Resolve(requested, pin)
	if !found {
		return requestedModelSelection{}, false
	}
	separator := h.deps.Config.ModelNamespaceSeparator
	result := requestedModelSelection{
		alias:       selection.CanonicalAlias,
		targets:     make([]filteredTarget, 0, len(selection.Targets)),
		serviceTier: selection.ServiceTier,
		oneMillion:  selection.OneMillion,
	}
	for _, candidate := range selection.Targets {
		model, _ := snapshot.Model(candidate.Subscription, candidate.ModelID)
		target := router.Target{Subscription: candidate.Subscription, Model: candidate.ModelID}
		result.targets = append(result.targets, filteredTarget{target: target, id: target.ID(separator), model: model, weight: candidate.Weight})
	}
	if modelregistry.IsGeneratedID(selection.CanonicalAlias) {
		// Generated variants route through an explicit single-target override
		// under the requested spelling rather than a configured alias.
		result.alias = requested
		for _, target := range result.targets {
			result.overrideTargets = append(result.overrideTargets, config.AliasTarget{Target: string(target.id), Weight: 1})
		}
	}
	return result, true
}

func effortSupported(effort canonical.Effort, model codex.Model) bool {
	if effort == canonical.EffortNone || len(model.SupportedReasoningEfforts) == 0 {
		return true
	}
	for _, supported := range model.SupportedReasoningEfforts {
		if supported == string(effort) {
			return true
		}
	}
	return false
}

func effortCompatibleTargets(targets []filteredTarget, effort canonical.Effort) []filteredTarget {
	compatible := make([]filteredTarget, 0, len(targets))
	for _, target := range targets {
		if effortSupported(effort, target.model) {
			compatible = append(compatible, target)
		}
	}
	return compatible
}

func targetSet(targets []filteredTarget) map[router.TargetID]struct{} {
	result := make(map[router.TargetID]struct{}, len(targets))
	for _, target := range targets {
		result[target.id] = struct{}{}
	}
	return result
}
