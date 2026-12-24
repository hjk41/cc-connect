package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

func init() {
	core.RegisterAgent("antigravity", New)
}

// Agent drives the Antigravity CLI (agy) in headless mode.
//
// Modes (maps to agy approval and sandbox flags):
//   - "default":   ask for each tool through the cc-connect permission bridge
//   - "yolo":      auto-approve all tools (--dangerously-skip-permissions)
//   - "plan":      read-only plan mode with terminal sandbox constraints (--sandbox)
type Agent struct {
	effort            string // passed as agy --effort
	workDir           string
	model             string
	mode              string
	stepProgress      bool     // opt-in: surface update_steps checklist progress as text
	cmd               string   // CLI binary name, default "agy"
	cliExtraArgs      []string // extra args from cmd after the binary name
	configEnv         []string // env vars from [projects.agent.options.env]
	timeout           time.Duration
	providers         []core.ProviderConfig
	activeIdx         int
	sessionEnv        []string
	allowedTools      []string
	promptPrefix      string
	language          string
	appendPrompt      string
	thoughtLevels     []string
	warmStandby       bool
	warmStandbyTTL    time.Duration
	standby           *agyACPStandbyPool
	mu                sync.RWMutex
	activeACP         atomic.Pointer[agyACPSession]
	acpSupportMu      sync.Mutex
	acpSupportChecked bool
	acpSupportOK      bool
	acpPool           *agyACPProcessPool
	sessionTitlesMu   sync.RWMutex
	sessionTitles     map[string]string
	bgCtx             context.Context
	bgCancel          context.CancelFunc
	modelsMu          sync.Mutex
	cachedModels      []core.ModelOption
	cachedModelsAt    time.Time
	modelsFetching    chan struct{}
	modelsRunner      cliModelsRunner

	// modelCache keeps the list returned by "agy models" keyed by provider so
	// switching providers and opening /model avoid redundant multi-second CLI lookups.
	modelCacheMu sync.Mutex
	modelCache   map[string]modelCacheEntry
}

type modelCacheEntry struct {
	models []core.ModelOption
	at     time.Time
}

func New(opts map[string]any) (core.Agent, error) {
	workDir, _ := opts["work_dir"].(string)
	if workDir == "" {
		workDir = "."
	}
	model, _ := opts["model"].(string)
	effort, _ := opts["reasoning_effort"].(string)
	mode, _ := opts["mode"].(string)
	mode = normalizeMode(mode)
	language, _ := opts["language"].(string)
	appendPrompt, _ := opts["append_system_prompt"].(string)
	stepProgress, _ := opts["step_progress"].(bool)
	cmd, extraArgs := core.ParseCmdOpts(opts, "agy")

	var timeoutMins int64
	switch v := opts["timeout_mins"].(type) {
	case int64:
		timeoutMins = v
	case int:
		timeoutMins = int64(v)
	case float64:
		timeoutMins = int64(v)
	default:
		if v != nil {
			slog.Debug("antigravity: timeout_mins has unexpected type", "type", fmt.Sprintf("%T", v))
		}
	}
	var timeout time.Duration
	if timeoutMins > 0 {
		timeout = time.Duration(timeoutMins) * time.Minute
	}

	warmStandby, err := parseWarmStandbyOption(opts)
	if err != nil {
		return nil, err
	}
	warmStandbyTTL := parseWarmStandbyTTL(opts["agy_warm_standby_ttl_secs"])
	var standby *agyACPStandbyPool
	if warmStandby {
		standby = newAgyACPStandbyPool(warmStandbyTTL)
	}

	if _, err := exec.LookPath(cmd); err != nil {
		return nil, fmt.Errorf("antigravity: %q CLI not found in PATH, install from: https://antigravity.google/docs/cli-overview", cmd)
	}

	var allowedTools []string
	switch raw := opts["allowed_tools"].(type) {
	case []string:
		allowedTools = append(allowedTools, raw...)
	case []any:
		for _, item := range raw {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				allowedTools = append(allowedTools, strings.TrimSpace(s))
			}
		}
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	a := &Agent{
		workDir:        workDir,
		model:          model,
		effort:         normalizeEffort(effort),
		mode:           mode,
		stepProgress:   stepProgress,
		cmd:            cmd,
		cliExtraArgs:   extraArgs,
		configEnv:      core.ParseConfigEnv(opts),
		allowedTools:   allowedTools,
		language:       strings.TrimSpace(language),
		appendPrompt:   strings.TrimSpace(appendPrompt),
		timeout:        timeout,
		activeIdx:      -1,
		warmStandby:    warmStandby,
		warmStandbyTTL: warmStandbyTTL,
		standby:        standby,
		bgCtx:          bgCtx,
		bgCancel:       bgCancel,
	}
	a.refreshCLIModels()
	return a, nil
}

func parseWarmStandbyOption(opts map[string]any) (bool, error) {
	raw, ok := opts["agy_warm_standby"]
	if !ok || raw == nil {
		return false, nil
	}
	switch v := raw.(type) {
	case bool:
		return v, nil
	case string:
		enabled, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return false, fmt.Errorf("antigravity: agy_warm_standby must be a boolean")
		}
		return enabled, nil
	default:
		return false, fmt.Errorf("antigravity: agy_warm_standby must be a boolean")
	}
}

func parseWarmStandbyTTL(raw any) time.Duration {
	if raw == nil {
		return defaultAgyWarmStandbyTTL
	}
	var secs int64
	ok := true
	switch v := raw.(type) {
	case int:
		secs = int64(v)
	case int64:
		secs = v
	case float64:
		secs = int64(v)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		secs, ok = n, err == nil
	default:
		ok = false
	}
	if !ok || secs <= 0 {
		slog.Warn("antigravity: invalid agy_warm_standby_ttl_secs, using default",
			"value_type", fmt.Sprintf("%T", raw), "default_secs", int(defaultAgyWarmStandbyTTL/time.Second))
		return defaultAgyWarmStandbyTTL
	}
	ttl := time.Duration(secs) * time.Second
	if ttl < minAgyWarmStandbyTTL {
		ttl = minAgyWarmStandbyTTL
	} else if ttl > maxAgyWarmStandbyTTL {
		ttl = maxAgyWarmStandbyTTL
	}
	return ttl
}

func normalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yolo", "auto", "force", "bypass", "bypasspermissions":
		return "yolo"
	case "accept-edits", "acceptedits":
		return "accept-edits"
	case "plan", "sandbox":
		return "plan"
	default:
		return "default"
	}
}

func (a *Agent) Name() string { return "antigravity" }

var _ core.WarmStandbyProvider = (*Agent)(nil)

func (a *Agent) WarmStandbyStats() core.WarmStandbyStats {
	a.mu.RLock()
	standby := a.standby
	a.mu.RUnlock()
	if standby == nil {
		return core.WarmStandbyStats{Enabled: false}
	}
	return standby.stats()
}

func (a *Agent) DrainWarmStandby() {
	a.mu.RLock()
	standby := a.standby
	a.mu.RUnlock()
	if standby != nil {
		standby.drain()
	}
}

func (a *Agent) SetWorkDir(dir string) {
	a.mu.Lock()
	a.workDir = dir
	a.mu.Unlock()
	slog.Info("antigravity: work_dir changed", "work_dir", dir)
}

func (a *Agent) GetWorkDir() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.workDir
}

func (a *Agent) SetModel(model string) {
	a.mu.Lock()
	a.model = model
	a.mu.Unlock()
	if model != "" {
		if sess := a.activeACP.Load(); sess != nil {
			sess.SetLiveModel(model)
		}
	}
	slog.Info("antigravity: model changed", "model", model)
}

// GetModel reports the model turns actually run on. When the installed agy
// cannot take --model (or could not be probed), turns drop the configured
// model and agy uses its own default (see supportedModelAndEffort), so the
// configured value is not reported either.
func (a *Agent) GetModel() string {
	a.mu.RLock()
	model, _ := core.ResolveModelForProvider(a.providers, a.activeIdx, a.model)
	a.mu.RUnlock()
	if strings.TrimSpace(model) != "" && a.activeACP.Load() == nil && !a.capabilities().model {
		return ""
	}
	return model
}

// normalizeEffort only canonicalizes the spelling. Whether agy accepts the
// value is decided against the CLI's own help text (see capabilities.go).
func normalizeEffort(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if !agyEffortToken.MatchString(raw) {
		return ""
	}
	return raw
}

// capabilities reports what the configured agy CLI accepts (probed once per
// process and cached).
func (a *Agent) capabilities() agyCapabilities {
	a.mu.RLock()
	cmdName := a.cmd
	extraArgs := append([]string(nil), a.cliExtraArgs...)
	env := core.MergeEnv(os.Environ(), append(append([]string(nil), a.configEnv...), a.providerEnvLocked()...))
	a.mu.RUnlock()
	return agyCapabilitiesFor(context.Background(), cmdName, extraArgs, env)
}

func (a *Agent) SetReasoningEffort(effort string) {
	normalized := normalizeEffort(effort)
	if normalized != "" {
		a.mu.RLock()
		learned := append([]string(nil), a.thoughtLevels...)
		a.mu.RUnlock()
		if len(learned) > 0 {
			if canonical := matchAntigravityEffort(normalized, learned); canonical != "" {
				normalized = canonical
			} else {
				slog.Warn("antigravity: reasoning effort not supported by active ACP session, ignoring",
					"effort", normalized, "supported", learned)
				normalized = ""
			}
		} else if caps := a.capabilities(); caps.probed && !caps.supportsEffort(normalized) {
			// A failed probe says nothing about the CLI: keep the user's choice
			// and let the per-turn gate decide whether it can be passed.
			slog.Warn("antigravity: reasoning effort not supported by this agy, ignoring",
				"effort", normalized, "supported", caps.supportedEfforts())
			normalized = ""
		}
	}
	a.mu.Lock()
	a.effort = normalized
	a.mu.Unlock()
	if normalized != "" {
		if sess := a.activeACP.Load(); sess != nil {
			sess.SetLiveReasoningEffort(normalized)
		}
	}
	slog.Info("antigravity: reasoning effort changed", "effort", normalized)
}

func (a *Agent) GetReasoningEffort() string {
	a.mu.RLock()
	effort := strings.TrimSpace(a.effort)
	a.mu.RUnlock()
	if effort != "" {
		return effort
	}
	if sess := a.activeACP.Load(); sess != nil {
		if live := sess.GetReasoningEffort(); live != "" {
			return live
		}
	}
	return ""
}

// AvailableReasoningEfforts lists the values accepted for reasoning effort:
// ACP-advertised thought levels when known, otherwise values probed from agy --help.
func (a *Agent) AvailableReasoningEfforts() []string {
	a.mu.RLock()
	learned := append([]string(nil), a.thoughtLevels...)
	a.mu.RUnlock()
	if len(learned) > 0 {
		return learned
	}
	return a.capabilities().supportedEfforts()
}

func (a *Agent) configuredModels() []core.ModelOption {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return core.GetProviderModels(a.providers, a.activeIdx)
}

// modelCacheTTL is how long a successful "agy models" result is reused before
// asking the CLI again. The list changes rarely; a stale copy is still served
// when the refresh fails.
const modelCacheTTL = 10 * time.Minute

// antigravityModelListTimeout gives "agy models" enough time to query the
// signed-in account. Other agents keep the engine's shorter default.
const antigravityModelListTimeout = 20 * time.Second

func (a *Agent) ModelListTimeout() time.Duration { return antigravityModelListTimeout }

func (a *Agent) modelCacheKeyLocked() string {
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return ""
	}
	p := a.providers[a.activeIdx]
	return p.Name + "\x00" + p.BaseURL + "\x00" + p.Model
}

func (a *Agent) modelCacheKey() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.modelCacheKeyLocked()
}

func (a *Agent) lookupModelCache(key string) (fresh, stale []core.ModelOption) {
	a.modelCacheMu.Lock()
	defer a.modelCacheMu.Unlock()
	entry, ok := a.modelCache[key]
	if !ok || len(entry.models) == 0 {
		return nil, nil
	}
	if time.Since(entry.at) < modelCacheTTL {
		return entry.models, nil
	}
	return nil, entry.models
}

func (a *Agent) storeModels(key string, models []core.ModelOption) {
	if len(models) == 0 {
		return
	}
	a.modelCacheMu.Lock()
	if a.modelCache == nil {
		a.modelCache = make(map[string]modelCacheEntry)
	}
	a.modelCache[key] = modelCacheEntry{models: models, at: time.Now()}
	a.modelCacheMu.Unlock()
}

func (a *Agent) AvailableModels(ctx context.Context) []core.ModelOption {
	if models := a.configuredModels(); len(models) > 0 {
		return models
	}
	a.mu.RLock()
	hasCustomRunner := a.modelsRunner != nil
	a.mu.RUnlock()

	key := a.modelCacheKey()
	var fresh, stale []core.ModelOption
	if !hasCustomRunner {
		fresh, stale = a.lookupModelCache(key)
		if len(fresh) > 0 {
			return a.collapseCLIModelVariants(ctx, fresh)
		}
	}
	if models := a.cliModels(ctx); len(models) > 0 {
		if !hasCustomRunner {
			a.storeModels(key, models)
		}
		return a.collapseCLIModelVariants(ctx, models)
	}
	if models := a.fetchModelsFromAPI(ctx); len(models) > 0 {
		a.storeModels(a.modelCacheKey(), models)
		return models
	}
	if len(stale) > 0 {
		return stale
	}
	return defaultAntigravityModels()
}

func (a *Agent) collapseCLIModelVariants(ctx context.Context, models []core.ModelOption) []core.ModelOption {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.RLock()
	cmdName := a.cmd
	extraArgs := append([]string(nil), a.cliExtraArgs...)
	current := core.GetProviderModel(a.providers, a.activeIdx, a.model)
	learned := append([]string(nil), a.thoughtLevels...)
	hasCustomRunner := a.modelsRunner != nil
	env := core.MergeEnv(os.Environ(), append(append([]string(nil), a.configEnv...), a.providerEnvLocked()...))
	a.mu.RUnlock()

	efforts := learned
	if len(efforts) == 0 && !hasCustomRunner {
		efforts = agyCapabilitiesFor(ctx, cmdName, extraArgs, env).supportedEfforts()
	}
	return collapseAgyModelVariants(models, efforts, current)
}

func parseAgyModels(out string) []core.ModelOption {
	var models []core.ModelOption
	for _, line := range strings.Split(out, "\n") {
		id, desc, ok := strings.Cut(strings.TrimSpace(line), "\t")
		id = strings.TrimSpace(id)
		if !ok || id == "" || strings.ContainsAny(id, " ") {
			continue
		}
		models = append(models, core.ModelOption{Name: id, Desc: strings.TrimSpace(desc)})
	}
	return models
}

func (a *Agent) fetchModelsFromAPI(ctx context.Context) []core.ModelOption {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("GOOGLE_API_KEY")
	}
	if apiKey == "" {
		return nil
	}

	url := "https://generativelanguage.googleapis.com/v1beta/models?key=" + apiKey
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Debug("antigravity: failed to fetch models", "error", err)
		return nil
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var result struct {
		Models []struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil
	}

	var models []core.ModelOption
	for _, m := range result.Models {
		id := strings.TrimPrefix(m.Name, "models/")
		if !strings.HasPrefix(id, "gemini-") {
			continue
		}
		models = append(models, core.ModelOption{Name: id, Desc: m.DisplayName})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Name > models[j].Name })
	return models
}

func (a *Agent) SetSessionEnv(env []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionEnv = env
}

func (a *Agent) StartSession(ctx context.Context, sessionID string) (core.AgentSession, error) {
	a.mu.Lock()
	standby := a.standby
	model := a.model
	effort := a.effort
	mode := a.mode
	stepProgress := a.stepProgress
	cmd := a.cmd
	extraArgs := append([]string{}, a.cliExtraArgs...)
	workDir := a.workDir
	timeout := a.timeout
	allowedTools := append([]string(nil), a.allowedTools...)
	promptPrefix := a.promptPrefix
	lang := core.NormalizeLanguageString(a.language)
	appendPrompt := a.appendPrompt
	keyEnv := append([]string(nil), a.configEnv...)
	keyEnv = append(keyEnv, a.providerEnvLocked()...)
	extraEnv := append([]string(nil), keyEnv...)
	extraEnv = append(extraEnv, a.sessionEnv...)
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		model, _ = core.ResolveModelForProvider(a.providers, a.activeIdx, model)
	}
	a.mu.Unlock()

	if a.checkSupportsACP(ctx) {
		onCaps := func(levels []string) {
			a.mu.Lock()
			a.thoughtLevels = append([]string(nil), levels...)
			a.mu.Unlock()
		}
		ccProject, ccSessionKey := extractSessionEnvValues(extraEnv)
		sysPrompt := buildAntigravitySystemPromptWithSession(lang, promptPrefix, appendPrompt, ccProject, ccSessionKey)
		var sess *agyACPSession
		var err error
		if standby != nil {
			sess, err = newAgyACPSessionWithStandbyOptions(ctx, cmd, extraArgs, workDir, model, effort, mode, sessionID, extraEnv, timeout, 0, standby, allowedTools, promptPrefix, sysPrompt, onCaps)
		} else {
			sess, err = newAgyACPSessionWithPool(ctx, a.processPool(), cmd, extraArgs, workDir, model, effort, mode, sessionID, extraEnv, keyEnv, true, timeout, 0, allowedTools, promptPrefix, sysPrompt, onCaps)
		}
		if err != nil {
			return nil, err
		}
		a.activeACP.Store(sess)
		if models := sess.AvailableModels(); len(models) > 0 {
			a.recordModels(models)
		}
		return sess, nil
	}
	as, err := newAntigravitySession(ctx, cmd, extraArgs, workDir, model, effort, mode, sessionID, extraEnv, timeout)
	if err != nil {
		return nil, err
	}
	as.stepProgress = stepProgress
	return as, nil
}

func (a *Agent) ListSessions(ctx context.Context) ([]core.AgentSessionInfo, error) {
	if a.checkSupportsACP(ctx) {
		if sessions, err := a.listSessionsSharedACP(ctx); err == nil && len(sessions) > 0 {
			return sessions, nil
		}
	}
	workDir := a.GetWorkDir()
	if cliDir, err := agyCLIDir(); err == nil {
		if sessions, found, err := listAgyConversations(cliDir, workDir); found {
			return sessions, err
		}
	}
	return listAntigravitySessions(workDir)
}

func (a *Agent) DeleteSession(_ context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || sessionID == "." || filepath.Clean(sessionID) == "." ||
		strings.ContainsAny(sessionID, `/\`) || strings.Contains(sessionID, "..") {
		return fmt.Errorf("invalid session id: %q", sessionID)
	}
	if found, err := deleteAgyConversation(sessionID); found {
		return err
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("antigravity: cannot determine home dir: %w", err)
	}
	chatsDir := filepath.Join(homeDir, ".gemini", "tmp", antigravityProjectSlug(a.GetWorkDir()), "chats")
	entries, err := os.ReadDir(chatsDir)
	if err != nil {
		return fmt.Errorf("session file not found: %s", sessionID)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		fpath := filepath.Join(chatsDir, entry.Name())
		file, err := os.Open(fpath)
		if err != nil {
			continue
		}

		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		if scanner.Scan() {
			var sf struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal([]byte(scanner.Text()), &sf) == nil && sf.SessionID == sessionID {
				_ = file.Close()
				return os.Remove(fpath)
			}
		}
		if err := scanner.Err(); err != nil {
			_ = file.Close()
			continue
		}
		_ = file.Close()
	}
	return fmt.Errorf("session file not found: %s", sessionID)
}

func (a *Agent) Stop() error {
	if a.bgCancel != nil {
		a.bgCancel()
	}
	a.mu.RLock()
	standby := a.standby
	a.mu.RUnlock()
	if standby != nil {
		standby.close()
	}
	return nil
}

// AppliesModeOnResume reports that launch settings include the selected mode
// when restoring an existing conversation.
func (a *Agent) AppliesModeOnResume() bool { return true }

func (a *Agent) SetMode(mode string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = normalizeMode(mode)
	slog.Info("antigravity: mode changed", "mode", a.mode)
}

func (a *Agent) GetMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mode
}

func (a *Agent) PermissionModes() []core.PermissionModeInfo {
	return []core.PermissionModeInfo{
		{Key: "default", Name: "Default", NameZh: "默认", Desc: "Ask for approval through cc-connect on each tool use", DescZh: "每次工具调用都通过 cc-connect 请求确认"},
		{Key: "accept-edits", Name: "Accept Edits", NameZh: "自动接受编辑", Desc: "Auto-approve file edits in workspace; ask for shell commands", DescZh: "自动批准工作区文件编辑，命令仍需确认"},
		{Key: "yolo", Name: "YOLO", NameZh: "全自动", Desc: "Auto-approve all tool calls", DescZh: "自动批准所有工具调用"},
		{Key: "plan", Name: "Plan", NameZh: "规划模式", Desc: "Read-only plan mode in sandbox", DescZh: "只读沙箱规划模式"},
	}
}

func (a *Agent) absWorkDir() string {
	dir := a.GetWorkDir()
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return absDir
}

func (a *Agent) CommandDirs() []string {
	dirs := []string{filepath.Join(a.absWorkDir(), ".gemini", "commands")}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".gemini", "commands"))
	}
	return dirs
}

func (a *Agent) SkillDirs() []string {
	absDir := a.absWorkDir()
	candidates := []string{
		filepath.Join(absDir, ".agents", "skills"),
		filepath.Join(absDir, ".gemini", "skills"),
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(home, ".gemini", "skills"),
		)
	}
	seen := make(map[string]bool, len(candidates))
	dirs := make([]string, 0, len(candidates))
	for _, d := range candidates {
		cleaned := filepath.Clean(d)
		if !seen[cleaned] {
			seen[cleaned] = true
			dirs = append(dirs, cleaned)
		}
	}
	return dirs
}

// CompressCommand advertises native /compact support (both ACP and print mode).
func (a *Agent) CompressCommand() string { return "/compact" }

// HasSystemPromptSupport implements core.SystemPromptSupporter. When agy ACP is
// available, cc-connect injects AgentSystemPrompt natively via ACP
// _meta.antigravity.systemPrompt.append instead of mutating GEMINI.md.
func (a *Agent) HasSystemPromptSupport() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return a.checkSupportsACP(ctx)
}

func (a *Agent) ProjectMemoryFile() string {
	return filepath.Join(a.absWorkDir(), "GEMINI.md")
}

func (a *Agent) GlobalMemoryFile() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(homeDir, ".gemini", "GEMINI.md")
}

func (a *Agent) SetProviders(providers []core.ProviderConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.providers = providers
}

func (a *Agent) SetActiveProvider(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if name == "" {
		a.activeIdx = -1
		a.invalidateCLIModelsCacheLocked()
		slog.Info("antigravity: provider cleared")
		return true
	}
	for i, p := range a.providers {
		if p.Name == name {
			a.activeIdx = i
			a.invalidateCLIModelsCacheLocked()
			slog.Info("antigravity: provider switched", "provider", name)
			return true
		}
	}
	return false
}

func (a *Agent) GetActiveProvider() *core.ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return nil
	}
	p := a.providers[a.activeIdx]
	return &p
}

func (a *Agent) ListProviders() []core.ProviderConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	result := make([]core.ProviderConfig, len(a.providers))
	copy(result, a.providers)
	return result
}

func (a *Agent) providerEnvLocked() []string {
	if a.activeIdx < 0 || a.activeIdx >= len(a.providers) {
		return nil
	}
	p := a.providers[a.activeIdx]
	var env []string
	if p.APIKey != "" {
		env = append(env, "GEMINI_API_KEY="+p.APIKey)
	}
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	return env
}

func antigravityProjectSlug(workDir string) string {
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = workDir
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return slugify(filepath.Base(abs))
	}

	data, err := os.ReadFile(filepath.Join(homeDir, ".gemini", "projects.json"))
	if err == nil {
		var registry struct {
			Projects map[string]string `json:"projects"`
		}
		if json.Unmarshal(data, &registry) == nil {
			normalized := filepath.Clean(abs)
			if slug, ok := registry.Projects[normalized]; ok {
				return slug
			}
		}
	}

	return slugify(filepath.Base(abs))
}

func slugify(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	result := b.String()
	for strings.Contains(result, "--") {
		result = strings.ReplaceAll(result, "--", "-")
	}
	result = strings.Trim(result, "-")
	if result == "" {
		result = "project"
	}
	return result
}

type sessionFile struct {
	SessionID   string    `json:"sessionId"`
	ProjectHash string    `json:"projectHash"`
	StartTime   time.Time `json:"startTime"`
	LastUpdated time.Time `json:"lastUpdated"`
	Kind        string    `json:"kind"`
}

type sessionMessagePart struct {
	Text string `json:"text"`
}

type sessionLine struct {
	Type    string               `json:"type"` // "user", "assistant"
	Content []sessionMessagePart `json:"content"`
	Set     *struct {
		LastUpdated time.Time `json:"lastUpdated"`
	} `json:"$set"`
}

func listAntigravitySessions(workDir string) ([]core.AgentSessionInfo, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("antigravity: cannot determine home dir: %w", err)
	}

	slug := antigravityProjectSlug(workDir)
	chatsDir := filepath.Join(homeDir, ".gemini", "tmp", slug, "chats")

	entries, err := os.ReadDir(chatsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("antigravity: read chats dir: %w", err)
	}

	var sessions []core.AgentSessionInfo
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}

		fpath := filepath.Join(chatsDir, entry.Name())
		file, err := os.Open(fpath)
		if err != nil {
			continue
		}

		var sf sessionFile
		var summary string
		msgCount := 0
		hasUserMsg := false

		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		lineNum := 0
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				continue
			}

			if lineNum == 0 {
				if err := json.Unmarshal([]byte(line), &sf); err != nil || sf.SessionID == "" {
					break
				}
				lineNum++
				continue
			}

			var sl sessionLine
			if json.Unmarshal([]byte(line), &sl) == nil {
				if sl.Set != nil && !sl.Set.LastUpdated.IsZero() {
					sf.LastUpdated = sl.Set.LastUpdated
				} else if sl.Type != "" {
					msgCount++
					if sl.Type == "user" {
						hasUserMsg = true
						if summary == "" && len(sl.Content) > 0 {
							text := strings.TrimSpace(sl.Content[0].Text)
							for _, chunk := range strings.Split(text, "\n") {
								chunk = strings.TrimSpace(chunk)
								if chunk != "" {
									summary = chunk
									break
								}
							}
						}
					}
				}
			}
			lineNum++
		}
		if err := scanner.Err(); err != nil {
			_ = file.Close()
			continue
		}
		_ = file.Close()

		if sf.SessionID == "" || sf.Kind == "subagent" || !hasUserMsg {
			continue
		}

		if summary == "" {
			summary = sf.SessionID
		}
		if utf8.RuneCountInString(summary) > 60 {
			summary = string([]rune(summary)[:60]) + "..."
		}

		modTime := sf.LastUpdated
		if modTime.IsZero() {
			modTime = sf.StartTime
		}

		sessions = append(sessions, core.AgentSessionInfo{
			ID:           sf.SessionID,
			Summary:      summary,
			MessageCount: msgCount,
			ModifiedAt:   modTime,
		})
	}

	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].ModifiedAt.After(sessions[j].ModifiedAt)
	})

	return sessions, nil
}
