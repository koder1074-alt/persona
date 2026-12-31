package models

import (
	"context"
	"net/url"
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

var codexOptionValueFlags = map[string]bool{
	"-m": true, "--model": true,
	"-c": true, "--config": true,
	"-p": true, "--profile": true,
	"-C": true, "--cd": true,
	"-a": true, "--ask-for-approval": true,
	"-s": true, "--sandbox": true,
	"-i": true, "--image": true,
	"--add-dir": true, "--enable": true, "--disable": true,
	"--local-provider": true, "-o": true, "--output-last-message": true,
	"--output-schema": true, "--color": true,
	"--remote": true, "--remote-auth-token-env": true,
}

func isOfficialOpenAIBaseURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	switch host {
	case "api.openai.com", "chatgpt.com", "chat.openai.com":
		return true
	default:
		return false
	}
}

// codexArgsPickModelOrProvider reports whether managed Codex launcher arguments
// already select a model, profile, local provider, or custom model_provider before "--".
func codexArgsPickModelOrProvider(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return false
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		flag, val, attached := a, "", false
		if strings.HasPrefix(a, "--") {
			flag, val, attached = strings.Cut(a, "=")
		} else if len(a) > 2 {
			flag, val, attached = a[:2], strings.TrimPrefix(a[2:], "="), true
		}
		if !attached && codexOptionValueFlags[flag] && i+1 < len(args) {
			i++
			val = args[i]
		}
		key, _, _ := strings.Cut(val, "=")
		trimmedKey := strings.TrimSpace(key)
		switch {
		case flag == "-m", flag == "--model", flag == "-p", flag == "--profile", flag == "--oss", flag == "--local-provider":
			return true
		case (flag == "-c" || flag == "--config") && (trimmedKey == "model" || trimmedKey == "model_provider" || trimmedKey == "profile"):
			return true
		}
	}
	return false
}

// effectiveCodexBaseURL returns the effective OpenAI-compatible gateway URL for
// l, honoring an explicit OPENAI_BASE_URL override in l's environment over
// l.LaunchBaseURL() (matching node managedEnv/withLauncherEnv).
func (c *Component) effectiveCodexBaseURL(l StoredLauncher) string {
	base := strings.TrimSpace(l.LaunchBaseURL())
	env := l.Env
	if env == "" && l.EnvSealed != "" {
		if opened, err := c.OpenKey(l.EnvSealed); err == nil {
			env = opened
		}
	}
	if env != "" {
		if v, ok := EnvValue(env, "OPENAI_BASE_URL"); ok {
			if l.ChannelAlias == "" || strings.TrimSpace(v) != "" {
				base = strings.TrimSpace(v)
			}
		}
	}
	return base
}

// needsManagedCodexDefaultModel reports whether l is a managed custom-gateway
// Codex launcher whose configuration leaves the default model unset, so letting
// Codex CLI fall back to its compiled-in OpenAI default would send an unknown
// model ID to the custom gateway.
func (c *Component) needsManagedCodexDefaultModel(l StoredLauncher) bool {
	if l.Local || l.Kind == "api" || l.Kind == proto.KindFallback || l.AgentType() != "codex" {
		return false
	}
	if strings.TrimSpace(l.Model) != "" || codexArgsPickModelOrProvider(l.Args) {
		return false
	}
	base := c.effectiveCodexBaseURL(l)
	return base != "" && !isOfficialOpenAIBaseURL(base)
}

// pickManagedCodexCatalogModel dynamically selects the first usable chat model
// from l's catalog. When a synced gateway catalog is present, saved launcher
// models listed in that catalog take precedence, followed by the synced catalog
// order; otherwise the launcher's saved/channel model list is used in order.
func pickManagedCodexCatalogModel(l StoredLauncher) string {
	if l.GatewayCatalog != nil && len(l.GatewayCatalog.Models) > 0 {
		listed := make(map[string]bool, len(l.GatewayCatalog.Models))
		for _, m := range l.GatewayCatalog.Models {
			if id := strings.TrimSpace(m.ID); proto.GatewayChatModelID(id) {
				listed[id] = true
			}
		}
		for _, m := range l.Models {
			if id := strings.TrimSpace(m.ID); listed[id] {
				return id
			}
		}
		for _, m := range l.GatewayCatalog.Models {
			if id := strings.TrimSpace(m.ID); listed[id] {
				return id
			}
		}
		return ""
	}
	for _, m := range l.Models {
		if id := strings.TrimSpace(m.ID); proto.GatewayChatModelID(id) {
			return id
		}
	}
	return ""
}

func (c *Component) isEmptyPassthroughChannel(ctx context.Context, l StoredLauncher) bool {
	if l.ChannelAlias == "" || len(l.Models) > 0 || l.GatewayCatalog != nil {
		return false
	}
	catalog, ok := c.channelCatalog(ctx)
	if !ok {
		return false
	}
	for _, ch := range catalog {
		if ch.Name == l.ChannelAlias {
			return proto.EffectiveModelPolicy(ch.ModelPolicy, ch.Models) == proto.ModelPolicyPassthrough
		}
	}
	return false
}

// resolveManagedCodexDefaultModel picks a concrete model from provider's catalog
// when a caller omits model on a managed custom-gateway Codex launcher. If the
// catalog is known to be empty or holds no usable chat model, it fails fast
// rather than allowing Codex to fall back to an unrecognized built-in model.
// Standalone launchers without saved/synced models intentionally fail fast here
// rather than deferring to a speculative node-side model_catalog_url probe;
// only an empty passthrough channel (which delegates model enumeration to the
// gateway) defers to the node's live model_catalog_url probe (with the node's
// own fail-fast codex_default_model_unavailable guard if the live catalog is
// also empty).
func (c *Component) resolveManagedCodexDefaultModel(ctx context.Context, provider StoredLauncher) (string, error) {
	if !c.needsManagedCodexDefaultModel(provider) {
		return "", nil
	}
	if provider.GatewayCatalog != nil {
		if refreshed := c.refreshExpiredGatewayCatalog(ctx, provider); refreshed.GatewayCatalog != provider.GatewayCatalog {
			provider = refreshed
		}
	}
	if picked := pickManagedCodexCatalogModel(provider); picked != "" {
		return picked, nil
	}
	if c.isEmptyPassthroughChannel(ctx, provider) {
		return "", nil
	}
	return "", i18n.Err("assistant-models.err_codex_default_model_unavailable", i18n.Args{"launcher": provider.Name})
}
