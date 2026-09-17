package surface

import (
	"sort"
	"strconv"
	"strings"
	"unicode"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/router"
)

type generatedModelVariant struct {
	view         modelView
	subscription credentials.Subscription
	model        codex.Model
	target       config.AliasTarget
	serviceTier  canonical.ServiceTier
	oneMillion   bool
}

type generatedModelCandidate struct {
	subscription credentials.Subscription
	model        codex.Model
	root         string
	targetID     string
}

type generatedTier struct {
	suffix  string
	label   string
	service canonical.ServiceTier
}

type requestedModelSelection struct {
	alias           string
	targets         []filteredTarget
	overrideTargets []config.AliasTarget
	serviceTier     canonical.ServiceTier
	oneMillion      bool
}

func (h *Handler) generatedModelVariants(pin *credentials.Subscription, catalogs map[credentials.Subscription][]codex.Model) []generatedModelVariant {
	denied := make(map[string]struct{}, len(h.deps.Config.Denylist))
	for _, value := range h.deps.Config.Denylist {
		denied[value] = struct{}{}
	}
	candidates := h.generatedModelCandidates(pin, catalogs)
	rootCounts := make(map[string]int)
	for _, item := range candidates {
		rootCounts[item.root]++
	}

	variants := make([]generatedModelVariant, 0, len(candidates)*4)
	for _, item := range candidates {
		if rootCounts[item.root] != 1 {
			continue
		}
		if _, blocked := denied[item.model.ID]; blocked {
			continue
		}
		if _, blocked := denied[item.targetID]; blocked {
			continue
		}
		for _, tier := range generatedModelTiers(item.model) {
			id := item.root + "-" + tier.suffix
			if generatedIDBlocked(id, h.deps.Config.Aliases, denied) {
				continue
			}
			base := generatedModelVariant{
				view: modelView{
					Type:           "model",
					ID:             id,
					DisplayName:    generatedDisplayName(item.subscription, item.model.ID, tier.label, item.model.MaxInputTokens),
					Description:    generatedDescription(item.model.Description, item.subscription, tier.label, item.model.MaxInputTokens),
					CreatedAt:      modelCreatedAt,
					MaxInputTokens: item.model.MaxInputTokens,
					MaxTokens:      modelOutputTokens(item.model),
					Capabilities:   modelCapabilities{ImageInput: item.model.SupportsImage},
				},
				subscription: item.subscription,
				model:        item.model,
				target:       config.AliasTarget{Target: item.targetID, Weight: 1},
				serviceTier:  tier.service,
			}
			variants = append(variants, base)
			if item.model.MaxContextTokens > item.model.MaxInputTokens || item.model.MaxContextTokens >= 1_000_000 {
				extended := base
				extended.view.ID += "-extended[1m]"
				wireID := strings.TrimSuffix(extended.view.ID, "[1m]")
				if generatedIDBlocked(extended.view.ID, h.deps.Config.Aliases, denied) || generatedIDBlocked(wireID, h.deps.Config.Aliases, denied) {
					continue
				}
				if item.model.MaxContextTokens >= 1_000_000 {
					extended.oneMillion = true
					extended.view.DisplayName = generatedDisplayName(item.subscription, item.model.ID, tier.label+" · Extended", 1_000_000)
					extended.view.Description = generatedDescription(item.model.Description, item.subscription, tier.label+" extended", 1_000_000)
					extended.view.MaxInputTokens = 1_000_000
				} else {
					extended.view.DisplayName = generatedDisplayName(item.subscription, item.model.ID, tier.label+" · Extended", item.model.MaxContextTokens)
					extended.view.Description = generatedExtendedDescription(item.model.Description, item.subscription, tier.label, item.model.MaxContextTokens)
					extended.view.MaxInputTokens = item.model.MaxContextTokens
				}
				variants = append(variants, extended)
			}
		}
	}
	sort.Slice(variants, func(i, j int) bool { return variants[i].view.ID < variants[j].view.ID })
	return variants
}

func (h *Handler) generatedModelCandidates(pin *credentials.Subscription, catalogs map[credentials.Subscription][]codex.Model) []generatedModelCandidate {
	configured := configuredModels(h.deps.Config)
	var candidates []generatedModelCandidate
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		if pin != nil && subscription != *pin {
			continue
		}
		allowed, exists := configured[subscription]
		if !exists {
			continue
		}
		for _, model := range catalogs[subscription] {
			if model.Visibility != "list" || model.MaxInputTokens <= 0 || !configuredModelAllowed(allowed, model.ID) {
				continue
			}
			stem, safe := generatedModelStem(model.ID)
			if !safe {
				continue
			}
			candidates = append(candidates, generatedModelCandidate{
				subscription: subscription,
				model:        model,
				root:         "gpt-claude-" + accountID(subscription) + "-" + stem,
				targetID:     string(subscription) + h.deps.Config.ModelNamespaceSeparator + model.ID,
			})
		}
	}
	return candidates
}

func generatedModelTiers(model codex.Model) []generatedTier {
	tiers := []generatedTier{{suffix: "normal", label: "Normal", service: canonical.ServiceTierDefault}}
	if model.HasFastSpeedTier || model.HasPriorityServiceTier {
		tiers = append(tiers, generatedTier{suffix: "fast", label: "Fast", service: canonical.ServiceTierPriority})
	}
	return tiers
}

func (h *Handler) selectRequestedModel(requested string, pin *credentials.Subscription, catalogs map[credentials.Subscription][]codex.Model) (requestedModelSelection, bool) {
	canonicalRequested := canonicalGeneratedModelID(requested)
	if canonicalRequested != requested {
		if _, collides := h.deps.Config.Aliases[requested]; collides || contains(h.deps.Config.Denylist, requested) {
			return requestedModelSelection{}, false
		}
	}
	for _, variant := range h.generatedModelVariants(pin, catalogs) {
		if variant.view.ID != canonicalRequested {
			continue
		}
		target := router.Target{Subscription: variant.subscription, Model: variant.model.ID}
		return requestedModelSelection{
			alias: requested,
			targets: []filteredTarget{{
				target: target,
				id:     target.ID(h.deps.Config.ModelNamespaceSeparator),
				model:  variant.model,
				weight: 1,
			}},
			overrideTargets: []config.AliasTarget{variant.target},
			serviceTier:     variant.serviceTier,
			oneMillion:      variant.oneMillion,
		}, true
	}
	if reservedGeneratedModelID(requested) {
		return requestedModelSelection{}, false
	}

	oneMillion := strings.HasSuffix(requested, "[1m]")
	aliasName := strings.TrimSuffix(requested, "[1m]")
	alias, exists := h.deps.Config.Aliases[aliasName]
	if !exists {
		return requestedModelSelection{}, false
	}
	targets := h.filteredAliasTargets(alias, pin, catalogs)
	models := modelsForTargets(targets)
	if len(targets) == 0 || minimumInput(models) <= 0 || (oneMillion && !everyMillion(models)) {
		return requestedModelSelection{}, false
	}
	return requestedModelSelection{alias: aliasName, targets: targets, oneMillion: oneMillion}, true
}

func reservedGeneratedModelID(id string) bool {
	return strings.HasPrefix(id, "gpt-claude-pro-") ||
		strings.HasPrefix(id, "gpt-claude-ent-") ||
		strings.HasPrefix(id, "claude-gpt-pro-") ||
		strings.HasPrefix(id, "claude-gpt-ent-")
}

// canonicalGeneratedModelID keeps the former claude-gpt-* request IDs callable
// without advertising them. Discoverable IDs deliberately contain "claude"
// without its built-in prefix. Former -long and directly suffixed [1m] IDs map
// to the non-folding extended discovery identity. Claude strips [1m] before a
// Messages request, so the suffixless -extended wire ID maps there as well.
func canonicalGeneratedModelID(id string) string {
	canonical := id
	for _, account := range []string{"pro", "ent"} {
		legacy := "claude-gpt-" + account + "-"
		if strings.HasPrefix(canonical, legacy) {
			canonical = "gpt-claude-" + account + "-" + strings.TrimPrefix(canonical, legacy)
			break
		}
	}
	if !reservedGeneratedModelID(canonical) {
		return canonical
	}
	if strings.HasSuffix(canonical, "-long") {
		canonical = strings.TrimSuffix(canonical, "-long") + "-extended[1m]"
	} else if strings.HasSuffix(canonical, "[1m]") && !strings.HasSuffix(canonical, "-extended[1m]") {
		canonical = strings.TrimSuffix(canonical, "[1m]") + "-extended[1m]"
	} else if strings.HasSuffix(canonical, "-extended") {
		canonical += "[1m]"
	}
	return canonical
}

func generatedModelStem(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	var builder strings.Builder
	lastSeparator := false
	for _, character := range id {
		switch {
		case character >= 'a' && character <= 'z', character >= '0' && character <= '9':
			builder.WriteRune(character)
			lastSeparator = false
		case character >= 'A' && character <= 'Z':
			builder.WriteRune(unicode.ToLower(character))
			lastSeparator = false
		case character == '-', character == '.', character == '_':
			if builder.Len() != 0 && !lastSeparator {
				builder.WriteByte('-')
				lastSeparator = true
			}
		default:
			return "", false
		}
	}
	stem := strings.Trim(builder.String(), "-")
	stem = strings.TrimPrefix(stem, "gpt-")
	if stem == "" {
		return "", false
	}
	return stem, true
}

func generatedIDBlocked(id string, aliases map[string]config.Alias, denied map[string]struct{}) bool {
	if _, exists := aliases[id]; exists {
		return true
	}
	_, blocked := denied[id]
	return blocked
}

func configuredModelAllowed(models config.Models, model string) bool {
	if models.Auto {
		return true
	}
	return contains(models.IDs, model)
}

func accountID(subscription credentials.Subscription) string {
	if subscription == credentials.Enterprise {
		return "ent"
	}
	return "pro"
}

func accountLabel(subscription credentials.Subscription) string {
	if subscription == credentials.Enterprise {
		return "Enterprise"
	}
	return "Pro"
}

func generatedDisplayName(subscription credentials.Subscription, modelID, tier string, inputTokens int) string {
	name := humanModelName(modelID)
	account := accountLabel(subscription)
	if strings.HasPrefix(name, "GPT ") {
		name = "GPT " + account + " " + strings.TrimPrefix(name, "GPT ")
	} else {
		name = "GPT " + account + " " + name
	}
	return name + " · " + tier + " · " + tokenWindowLabel(inputTokens)
}

func humanModelName(id string) string {
	words := strings.FieldsFunc(id, func(character rune) bool { return character == '-' || character == '_' })
	for index, word := range words {
		switch strings.ToLower(word) {
		case "gpt":
			words[index] = "GPT"
		case "codex":
			words[index] = "Codex"
		default:
			runes := []rune(strings.ToLower(word))
			if len(runes) != 0 && unicode.IsLetter(runes[0]) {
				runes[0] = unicode.ToUpper(runes[0])
			}
			words[index] = string(runes)
		}
	}
	return strings.Join(words, " ")
}

func tokenWindowLabel(tokens int) string {
	switch {
	case tokens >= 1_000_000 && tokens%1_000_000 == 0:
		return strconv.Itoa(tokens/1_000_000) + "M"
	case tokens >= 1_000 && tokens%1_000 == 0:
		return strconv.Itoa(tokens/1_000) + "K"
	default:
		return strconv.Itoa(tokens)
	}
}

func generatedDescription(catalogDescription string, subscription credentials.Subscription, tier string, inputTokens int) string {
	description := strings.Join(strings.Fields(catalogDescription), " ")
	routing := "Routes to " + accountLabel(subscription) + " using " + tier + " mode with a " + tokenWindowLabel(inputTokens) + " input window."
	if description == "" {
		return routing
	}
	return description + " " + routing
}

func generatedExtendedDescription(catalogDescription string, subscription credentials.Subscription, tier string, inputTokens int) string {
	description := strings.Join(strings.Fields(catalogDescription), " ")
	routing := "Routes to " + accountLabel(subscription) + " using " + tier + " mode with the live " + tokenWindowLabel(inputTokens) + " context ceiling. [1m] is a Claude Code client hint; the proxy preserves the exact live ceiling."
	if window, trigger, ok := claudeCodeAutoCompactWindow(inputTokens); ok {
		routing += " Claude Code: run /autocompact " + strconv.Itoa(window) + " for an effective " + strconv.Itoa(trigger) +
			"-token trigger (15% reserve after its 20K compaction buffer)."
	}
	if description == "" {
		return routing
	}
	return description + " " + routing
}

func claudeCodeAutoCompactWindow(tokens int) (window int, trigger int, ok bool) {
	const compactionBuffer = 20_000
	trigger = tokens/100*85 + tokens%100*85/100
	window = trigger + compactionBuffer
	return window, trigger, window >= 100_000 && window <= 1_000_000 && window <= tokens
}

func modelOutputTokens(model codex.Model) int {
	if model.MaxOutputTokens > 0 {
		return model.MaxOutputTokens
	}
	return defaultMaxOutputTokens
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
