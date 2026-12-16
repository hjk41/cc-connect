package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// Compile-time capability assertions keeping antigravity aligned with codex/acp.
var (
	_ core.ModelSwitcher                   = (*Agent)(nil)
	_ core.ModelValidator                  = (*Agent)(nil)
	_ core.ReasoningEffortSwitcher         = (*Agent)(nil)
	_ core.ResumeReasoningApplier          = (*Agent)(nil)
	_ core.ModeSwitcher                    = (*Agent)(nil)
	_ core.ModeValidator                   = (*Agent)(nil)
	_ core.ResumeModeApplier               = (*Agent)(nil)
	_ core.HistoryProvider                 = (*Agent)(nil)
	_ core.SessionDeleter                  = (*Agent)(nil)
	_ core.SessionIDValidator              = (*Agent)(nil)
	_ core.SessionTitleProvider            = (*Agent)(nil)
	_ core.ToolAuthorizer                  = (*Agent)(nil)
	_ core.AgentDoctorInfo                 = (*Agent)(nil)
	_ core.WorkspaceAgentOptionSnapshotter = (*Agent)(nil)
	_ core.PlatformPromptInjector          = (*Agent)(nil)
	_ core.SystemPromptSupporter           = (*Agent)(nil)
	_ core.MemoryFileProvider              = (*Agent)(nil)
	_ core.SkillProvider                   = (*Agent)(nil)
	_ core.SkillCatalogProvider            = (*Agent)(nil)
	_ core.CommandProvider                 = (*Agent)(nil)
	_ core.ContextCompressor               = (*Agent)(nil)
	_ core.ProviderSwitcher                = (*Agent)(nil)
	_ core.WorkDirSwitcher                 = (*Agent)(nil)
	_ core.SessionEnvInjector              = (*Agent)(nil)
	_ core.UsageReporter                   = (*Agent)(nil)

	_ core.LiveModeSwitcher         = (*agyACPSession)(nil)
	_ core.LiveReasoningSwitcher    = (*agyACPSession)(nil)
	_ core.UserInputSteerer         = (*agyACPSession)(nil)
	_ core.ContextUsageReporter     = (*agyACPSession)(nil)
	_ core.UsageSourceReporter      = (*agyACPSession)(nil)
	_ core.ModelDisplayNameReporter = (*agyACPSession)(nil)
	_ core.AgentSessionCanceller    = (*agyACPSession)(nil)
)

// -- AgentDoctorInfo --

func (a *Agent) CLIBinaryName() string {
	a.mu.RLock()
	cmd := a.cmd
	a.mu.RUnlock()
	if strings.TrimSpace(cmd) == "" {
		return "agy"
	}
	return filepath.Base(cmd)
}

func (a *Agent) CLIDisplayName() string { return "Antigravity" }

// -- PlatformPromptInjector --

func (a *Agent) SetPlatformPrompt(prompt string) {
	a.mu.Lock()
	a.promptPrefix = strings.TrimSpace(prompt)
	a.mu.Unlock()
}

// -- ToolAuthorizer --

func (a *Agent) AddAllowedTools(tools ...string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	existing := make(map[string]struct{}, len(a.allowedTools))
	for _, t := range a.allowedTools {
		existing[strings.ToLower(t)] = struct{}{}
	}
	for _, raw := range tools {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		key := strings.ToLower(t)
		if _, ok := existing[key]; ok {
			continue
		}
		existing[key] = struct{}{}
		a.allowedTools = append(a.allowedTools, t)
	}
	return nil
}

func (a *Agent) GetAllowedTools() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return append([]string(nil), a.allowedTools...)
}

// -- WorkspaceAgentOptionSnapshotter --

func (a *Agent) WorkspaceAgentOptions() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()
	opts := map[string]any{}
	if a.cmd != "" {
		if len(a.cliExtraArgs) > 0 {
			opts["cmd"] = append([]string{a.cmd}, a.cliExtraArgs...)
		} else {
			opts["cmd"] = a.cmd
		}
	}
	if a.mode != "" {
		opts["mode"] = a.mode
	}
	if a.model != "" {
		opts["model"] = a.model
	}
	if a.effort != "" {
		opts["reasoning_effort"] = a.effort
	}
	if a.timeout > 0 {
		opts["timeout_mins"] = int64(a.timeout.Minutes())
	}
	if len(a.configEnv) > 0 {
		env := make(map[string]string, len(a.configEnv))
		for _, kv := range a.configEnv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
		if len(env) > 0 {
			opts["env"] = env
		}
	}
	if len(a.allowedTools) > 0 {
		opts["allowed_tools"] = append([]string(nil), a.allowedTools...)
	}
	if a.language != "" {
		opts["language"] = a.language
	}
	if a.appendPrompt != "" {
		opts["append_system_prompt"] = a.appendPrompt
	}
	return opts
}

// -- ResumeReasoningApplier --

func (a *Agent) AppliesReasoningOnResume() bool { return true }

func matchAntigravityEffort(input string, allowed []string) string {
	for _, v := range allowed {
		if strings.EqualFold(v, input) {
			return v
		}
	}
	return ""
}

// -- ModelValidator & combined model-effort splitting --

func (a *Agent) ValidateModel(ctx context.Context, model string) (string, error) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return "", fmt.Errorf("antigravity: %w %q", core.ErrUnknownModel, model)
	}
	for _, mode := range a.PermissionModes() {
		if strings.EqualFold(mode.Key, trimmed) {
			return "", fmt.Errorf("antigravity: %w %q", core.ErrUnknownModel, trimmed)
		}
	}
	models := a.AvailableModels(ctx)
	if len(models) == 0 {
		return trimmed, nil
	}
	for _, m := range models {
		if m.Name == trimmed {
			return m.Name, nil
		}
	}
	for _, m := range models {
		if strings.EqualFold(m.Name, trimmed) ||
			(m.Alias != "" && strings.EqualFold(m.Alias, trimmed)) ||
			(m.Desc != "" && strings.EqualFold(m.Desc, trimmed)) {
			return m.Name, nil
		}
	}
	// Accept base model IDs (e.g. "gemini-4-neon") when `agy models` lists
	// effort-suffixed variants (e.g. "gemini-4-neon-high"), and vice versa.
	baseModels := extractBaseModels(models)
	for _, b := range baseModels {
		if strings.EqualFold(b, trimmed) {
			return b, nil
		}
	}
	if base, effort := splitAntigravityModelEffort(trimmed, baseModels); base != "" && effort != "" {
		return trimmed, nil
	}
	return "", fmt.Errorf("antigravity: %w %q", core.ErrUnknownModel, trimmed)
}

func extractBaseModels(models []core.ModelOption) []string {
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, m := range models {
		base, _ := stripEffortSuffix(m.Name)
		if base == "" {
			base = m.Name
		}
		if _, ok := seen[base]; !ok {
			seen[base] = struct{}{}
			out = append(out, base)
		}
	}
	return out
}

func stripEffortSuffix(model string) (base, effort string) {
	lower := strings.ToLower(strings.TrimSpace(model))
	for _, suffix := range []string{"-xhigh", "-high", "-medium", "-low", "-max"} {
		if strings.HasSuffix(lower, suffix) && len(lower) > len(suffix) {
			return model[:len(model)-len(suffix)], strings.TrimPrefix(suffix, "-")
		}
	}
	return model, ""
}

// splitAntigravityModelEffort maps a combined model ID (like
// "gemini-4-neon-high") onto an advertised base configOption value
// ("gemini-4-neon") plus an implied thought_level ("high"). Exact matches
// against baseModels (like "gpt-oss-120b-medium") are returned untouched.
func splitAntigravityModelEffort(model string, baseModels []string) (base, effort string) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return "", ""
	}
	for _, b := range baseModels {
		if strings.EqualFold(b, trimmed) {
			return b, ""
		}
	}
	candBase, candEffort := stripEffortSuffix(trimmed)
	if candEffort == "" {
		return "", ""
	}
	for _, b := range baseModels {
		if strings.EqualFold(b, candBase) {
			return b, candEffort
		}
	}
	return "", ""
}

// -- ModeValidator --

func (a *Agent) ValidateMode(mode string) error {
	trimmed := strings.ToLower(strings.TrimSpace(mode))
	if trimmed == "" {
		return fmt.Errorf("antigravity: permission mode must not be empty")
	}
	switch trimmed {
	case "default", "accept-edits", "acceptedits", "yolo", "auto", "force", "bypass", "bypasspermissions", "plan", "sandbox":
		return nil
	default:
		return fmt.Errorf("antigravity: unknown permission mode %q (available: default, accept-edits, yolo, plan)", mode)
	}
}

// -- Shared ACP Admin operations (session/list, session/load history, title, validation) --

func (a *Agent) processPool() *agyACPProcessPool {
	a.mu.RLock()
	pool := a.acpPool
	a.mu.RUnlock()
	if pool != nil {
		return pool
	}
	return defaultAgyACPPool
}

func (a *Agent) acpProcessSpec() (agyACPProcessSpec, bool) {
	a.mu.RLock()
	cmd := a.cmd
	extraArgs := append([]string(nil), a.cliExtraArgs...)
	mode := a.mode
	workDir := a.workDir
	keyEnv := append([]string(nil), a.configEnv...)
	keyEnv = append(keyEnv, a.providerEnvLocked()...)
	extraEnv := append([]string(nil), keyEnv...)
	extraEnv = append(extraEnv, a.sessionEnv...)
	a.mu.RUnlock()
	if strings.TrimSpace(cmd) == "" {
		return agyACPProcessSpec{}, false
	}
	return agyACPProcessSpec{
		command:   cmd,
		extraArgs: extraArgs,
		mode:      mode,
		workDir:   workDir,
		env:       extraEnv,
		keyEnv:    keyEnv,
		hasKeyEnv: true,
	}, true
}

func (a *Agent) cacheSessionTitles(titles map[string]string) {
	if len(titles) == 0 {
		return
	}
	a.sessionTitlesMu.Lock()
	if a.sessionTitles == nil {
		a.sessionTitles = make(map[string]string, len(titles))
	}
	for id, title := range titles {
		if title != "" {
			a.sessionTitles[id] = title
		}
	}
	a.sessionTitlesMu.Unlock()
}

func (a *Agent) listSessionsSharedACP(ctx context.Context) ([]core.AgentSessionInfo, error) {
	spec, ok := a.acpProcessSpec()
	if !ok {
		return nil, core.ErrNotSupported
	}
	proc, err := a.processPool().acquireForAdmin(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer proc.releaseBorrow()

	sessions, titles, err := proc.listSessions(ctx, spec.workDir)
	if err != nil {
		return nil, err
	}
	a.cacheSessionTitles(titles)
	return sessions, nil
}

func (a *Agent) checkSupportsACP(ctx context.Context) bool {
	if a.activeACP.Load() != nil {
		return true
	}
	a.acpSupportMu.Lock()
	if a.acpSupportChecked {
		ok := a.acpSupportOK
		a.acpSupportMu.Unlock()
		return ok
	}
	a.acpSupportMu.Unlock()

	a.mu.RLock()
	cmd := a.cmd
	extraArgs := append([]string(nil), a.cliExtraArgs...)
	workDir := a.workDir
	extraEnv := append([]string(nil), a.configEnv...)
	extraEnv = append(extraEnv, a.providerEnvLocked()...)
	extraEnv = append(extraEnv, a.sessionEnv...)
	a.mu.RUnlock()
	if strings.TrimSpace(cmd) == "" {
		return false
	}
	ok := supportsAgyACP(ctx, cmd, extraArgs, workDir, extraEnv)
	if ctx.Err() == nil {
		a.acpSupportMu.Lock()
		a.acpSupportChecked = true
		a.acpSupportOK = ok
		a.acpSupportMu.Unlock()
	}
	return ok
}

func (a *Agent) GetSessionHistory(ctx context.Context, sessionID string, limit int) ([]core.HistoryEntry, error) {
	if !a.checkSupportsACP(ctx) {
		return nil, core.ErrNotSupported
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("antigravity: session id is required")
	}
	spec, ok := a.acpProcessSpec()
	if !ok {
		return nil, core.ErrNotSupported
	}
	proc, err := a.processPool().acquireForAdmin(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer proc.releaseBorrow()
	return proc.getSessionHistory(ctx, sessionID, spec.workDir, limit)
}

func (a *Agent) ValidateSessionID(ctx context.Context, sessionID, _ string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	if a.checkSupportsACP(ctx) {
		if sessions, err := a.listSessionsSharedACP(ctx); err == nil {
			for _, s := range sessions {
				if s.ID == sessionID {
					return true
				}
			}
		}
	}
	if cliDir, err := agyCLIDir(); err == nil {
		if sessions, found, err := listAgyConversations(cliDir, a.GetWorkDir()); found && err == nil {
			for _, s := range sessions {
				if s.ID == sessionID {
					return true
				}
			}
			return false
		}
	}
	sessions, err := listAntigravitySessions(a.GetWorkDir())
	if err != nil {
		return false
	}
	for _, s := range sessions {
		if s.ID == sessionID {
			return true
		}
	}
	return false
}

func (a *Agent) GetSessionTitle(sessionID string) string {
	a.sessionTitlesMu.RLock()
	title := a.sessionTitles[sessionID]
	a.sessionTitlesMu.RUnlock()
	return title
}

// -- Elicitation (AskUserQuestion) bridge for agyACPSession --

type agyElicitationOption struct {
	Value string
	Label string
	Desc  string
}

type agyElicitationQuestion struct {
	Key     string
	Prompt  string
	Options []agyElicitationOption
}

type agyElicitationState struct {
	RPCID     json.RawMessage
	Questions []agyElicitationQuestion
}

func parseAgyElicitationParams(params json.RawMessage) (*agyElicitationState, []core.UserQuestion, error) {
	var p struct {
		Mode            string `json:"mode"`
		Message         string `json:"message"`
		RequestedSchema struct {
			Properties map[string]struct {
				Title       string   `json:"title"`
				Description string   `json:"description"`
				Enum        []string `json:"enum"`
				EnumNames   []string `json:"enumNames"`
				OneOf       []struct {
					Const       string `json:"const"`
					Title       string `json:"title"`
					Description string `json:"description"`
				} `json:"oneOf"`
				AnyOf []struct {
					Const       string `json:"const"`
					Title       string `json:"title"`
					Description string `json:"description"`
				} `json:"anyOf"`
			} `json:"properties"`
			Required []string `json:"required"`
		} `json:"requestedSchema"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, nil, err
	}
	if p.Mode != "" && p.Mode != "form" {
		return nil, nil, fmt.Errorf("unsupported elicitation mode %q", p.Mode)
	}
	if len(p.RequestedSchema.Properties) == 0 {
		return nil, nil, fmt.Errorf("empty elicitation schema")
	}

	keys := make([]string, 0, len(p.RequestedSchema.Properties))
	seen := make(map[string]bool)
	for _, k := range p.RequestedSchema.Required {
		if _, ok := p.RequestedSchema.Properties[k]; ok && !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	rest := make([]string, 0, len(p.RequestedSchema.Properties))
	for k := range p.RequestedSchema.Properties {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	keys = append(keys, rest...)

	st := &agyElicitationState{}
	var questions []core.UserQuestion
	for _, key := range keys {
		prop := p.RequestedSchema.Properties[key]
		prompt := strings.TrimSpace(prop.Description)
		if prompt == "" {
			prompt = strings.TrimSpace(prop.Title)
		}
		if prompt == "" {
			prompt = strings.TrimSpace(p.Message)
		}
		if prompt == "" {
			prompt = key
		}
		var opts []agyElicitationOption
		var coreOpts []core.UserQuestionOption
		switch {
		case len(prop.OneOf) > 0:
			for _, o := range prop.OneOf {
				label := firstNonEmptyACP(o.Title, o.Const)
				opts = append(opts, agyElicitationOption{Value: o.Const, Label: label, Desc: o.Description})
				coreOpts = append(coreOpts, core.UserQuestionOption{Label: label, Description: o.Description})
			}
		case len(prop.AnyOf) > 0:
			for _, o := range prop.AnyOf {
				label := firstNonEmptyACP(o.Title, o.Const)
				opts = append(opts, agyElicitationOption{Value: o.Const, Label: label, Desc: o.Description})
				coreOpts = append(coreOpts, core.UserQuestionOption{Label: label, Description: o.Description})
			}
		case len(prop.Enum) > 0:
			for i, val := range prop.Enum {
				label := val
				if i < len(prop.EnumNames) && strings.TrimSpace(prop.EnumNames[i]) != "" {
					label = prop.EnumNames[i]
				}
				opts = append(opts, agyElicitationOption{Value: val, Label: label})
				coreOpts = append(coreOpts, core.UserQuestionOption{Label: label})
			}
		}
		if len(opts) == 0 {
			continue
		}
		st.Questions = append(st.Questions, agyElicitationQuestion{
			Key:     key,
			Prompt:  prompt,
			Options: opts,
		})
		questions = append(questions, core.UserQuestion{
			Question: prompt,
			Header:   strings.TrimSpace(prop.Title),
			Options:  coreOpts,
		})
	}
	if len(questions) == 0 {
		return nil, nil, fmt.Errorf("elicitation schema had no option fields")
	}
	return st, questions, nil
}

func buildAgyElicitationResult(st *agyElicitationState, result core.PermissionResult) map[string]any {
	if result.Behavior != "allow" {
		return map[string]any{"action": "decline"}
	}
	content := make(map[string]any, len(st.Questions))
	var answerMap map[string]any
	if raw, ok := result.UpdatedInput["answers"].(map[string]any); ok {
		answerMap = raw
	}
	for _, q := range st.Questions {
		chosen := ""
		if answerMap != nil {
			if v, ok := answerMap[q.Prompt].(string); ok {
				chosen = strings.TrimSpace(v)
			} else if v, ok := answerMap[q.Key].(string); ok {
				chosen = strings.TrimSpace(v)
			}
		}
		if chosen == "" && len(q.Options) > 0 {
			chosen = q.Options[0].Value
		}
		for _, opt := range q.Options {
			if strings.EqualFold(opt.Label, chosen) || strings.EqualFold(opt.Value, chosen) {
				chosen = opt.Value
				break
			}
		}
		content[q.Key] = chosen
	}
	return map[string]any{
		"action":  "accept",
		"content": content,
	}
}
