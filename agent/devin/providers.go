package devin

import (
	"log/slog"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

func (a *Agent) SetProviders(providers []core.ProviderConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.providers = cloneProviderConfigs(providers)
	if a.activeIdx >= len(a.providers) {
		a.activeIdx = -1
	}
}

func (a *Agent) SetActiveProvider(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	name = strings.TrimSpace(name)
	if name == "" {
		a.activeIdx = -1
		slog.Info("devin: provider cleared")
		return true
	}
	for i, p := range a.providers {
		if p.Name == name || strings.EqualFold(p.Name, name) {
			a.activeIdx = i
			slog.Info("devin: provider switched", "provider", p.Name)
			return true
		}
	}
	return false
}

func (a *Agent) GetActiveProvider() *core.ProviderConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return nil
	}
	cp := cloneProviderConfig(a.providers[a.activeIdx])
	return &cp
}

func (a *Agent) ListProviders() []core.ProviderConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return cloneProviderConfigs(a.providers)
}

func (a *Agent) SetModel(model string) {
	model = strings.TrimSpace(model)
	a.mu.Lock()
	a.modelPinned = model != ""
	a.mu.Unlock()
	if a.Agent != nil {
		a.Agent.SetModel(model)
	}
}

func (a *Agent) GetModel() string {
	if a == nil || a.Agent == nil {
		return ""
	}
	a.mu.RLock()
	pinned := a.modelPinned
	providerModel := core.GetProviderModel(a.providers, a.activeIdx, "")
	a.mu.RUnlock()

	if pinned {
		return a.Agent.GetModel()
	}
	if providerModel != "" {
		return providerModel
	}
	return a.Agent.GetModel()
}

func (a *Agent) spawnEnv() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.providerAndFallbackEnvLocked()
}

func (a *Agent) providerAndFallbackEnvLocked() []string {
	var env []string
	if len(a.refusalFallback) > 0 {
		env = append(env, "DEVIN_REFUSAL_FALLBACK="+strings.Join(a.refusalFallback, ","))
	}
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		p := a.providers[a.activeIdx]
		if strings.TrimSpace(p.APIKey) != "" {
			env = append(env, "WINDSURF_API_KEY="+strings.TrimSpace(p.APIKey))
		}
		if !a.modelPinned && strings.TrimSpace(p.Model) != "" {
			env = append(env, "DEVIN_MODEL="+strings.TrimSpace(p.Model))
		}
		for k, v := range p.Env {
			if strings.TrimSpace(k) != "" {
				env = append(env, k+"="+v)
			}
		}
	}
	return env
}

func parseRefusalFallback(v any) []string {
	var raw []string
	switch x := v.(type) {
	case string:
		raw = strings.Split(x, ",")
	case []string:
		raw = x
	case []any:
		for _, item := range x {
			if s, ok := item.(string); ok {
				raw = append(raw, strings.Split(s, ",")...)
			}
		}
	}
	seen := make(map[string]struct{}, len(raw))
	var out []string
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func parseProvidersOpt(v any) []core.ProviderConfig {
	switch x := v.(type) {
	case []core.ProviderConfig:
		return cloneProviderConfigs(x)
	case []any:
		var out []core.ProviderConfig
		for _, item := range x {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			pc := core.ProviderConfig{
				Name:    strings.TrimSpace(stringOpt(m["name"])),
				APIKey:  strings.TrimSpace(stringOpt(m["api_key"])),
				BaseURL: strings.TrimSpace(stringOpt(m["base_url"])),
				Model:   strings.TrimSpace(stringOpt(m["model"])),
				Env:     envMap(m["env"]),
			}
			if pc.Name != "" {
				out = append(out, pc)
			}
		}
		return out
	default:
		return nil
	}
}

func cloneProviderConfigs(in []core.ProviderConfig) []core.ProviderConfig {
	if len(in) == 0 {
		return nil
	}
	out := make([]core.ProviderConfig, len(in))
	for i, p := range in {
		out[i] = cloneProviderConfig(p)
	}
	return out
}

func cloneProviderConfig(p core.ProviderConfig) core.ProviderConfig {
	cp := p
	if len(p.Models) > 0 {
		cp.Models = append([]core.ModelOption(nil), p.Models...)
	}
	if len(p.Env) > 0 {
		cp.Env = make(map[string]string, len(p.Env))
		for k, v := range p.Env {
			cp.Env[k] = v
		}
	}

	return cp
}
