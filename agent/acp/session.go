package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/agent/internal/toolallowlist"
	"github.com/chenhg5/cc-connect/core"
)

// toolInputCacheMaxEntries caps toolInputByID growth; beyond this we evict
// roughly half the map (iteration order is arbitrary) to bound memory.
const toolInputCacheMaxEntries = 1000

var (
	acpBackgroundTextQuietDelay = time.Second
	acpBackgroundTextMaxWindow  = 20 * time.Second
)

type acpSession struct {
	allowedTools []string
	workDir      string
	events       chan core.Event
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	alive        atomic.Bool

	// replaying is true while session/load is in flight. The agent replays the
	// whole history as session/update notifications before answering; those
	// are absorbed for state but not emitted, because nothing drains events
	// until StartSession returns and a long replay would fill the bounded
	// channel and block the transport read loop (deadlocking the load).
	// It currently only guards tryLoadSession (session/load). Any future
	// resume-style call that makes the agent replay history (e.g.
	// session/resume) must set it too.
	replaying atomic.Bool

	cmd *exec.Cmd
	tr  *transport

	acpSessMu sync.RWMutex
	acpSessID string

	sendMu sync.Mutex

	permMu   sync.Mutex
	permByID map[string]permState
	askMu    sync.Mutex
	askByID  map[string]cursorAskQuestionState
	planMu   sync.Mutex
	planByID map[string]json.RawMessage

	toolInputMu   sync.Mutex
	toolInputByID map[string]string // toolCallId -> summarized tool input
	toolNameMu    sync.Mutex
	toolNameByID  map[toolCallKey]string
	// toolResultByID holds the last tool output emitted per toolCallId so the
	// same output repeated by later updates (e.g. Devin's terminal preview and
	// exit update) is not shown twice. A repeat is dropped only when the
	// partial-ness matches, so a final result is kept when it copies the last snapshot.
	toolResultByID map[string]acpToolResultMark

	// modesMu guards availableModes and currentMode. Both fields are
	// populated on handshake (session/new or session/load response) and
	// updated whenever SetLiveMode succeeds or the server announces a
	// mode change via session/update.
	modesMu        sync.RWMutex
	availableModes []acpModeInfo
	currentMode    string

	// promptInFlight tracks active session/prompt RPCs. Text chunks that
	// arrive while no prompt is in flight belong to background work (kimi
	// acp runs /compact asynchronously and reports "Compaction completed"
	// long after the /compact prompt's turn has ended) — they get a
	// synthetic EventResult so the engine's unsolicited reader relays them
	// to the platform instead of buffering them until the next turn.
	promptInFlight atomic.Int32

	outOfTurnTextMu          sync.Mutex
	outOfTurnTextTimer       *time.Timer
	outOfTurnTextSessionID   string
	outOfTurnTextWindowStart time.Time
	outOfTurnTextGeneration  int

	callbacks sessionCallbacks // may be nil (tests, integration harness)

	// promptImages is set from initialize promptCapabilities.image.
	// When true, Send transmits images as ACP image content blocks.
	promptImages bool

	// resumeSupported / closeSupported come from initialize
	// sessionCapabilities. loadSession is passed separately because it is
	// a bool, not an object.
	resumeSupported  bool
	closeSupported   bool
	midTurnSupported atomic.Bool

	// createdFresh is true after session/new. A resumed session does not
	// get promptPrefix, which is only for the first turn of a new session.
	createdFresh    bool
	systemPrompt    string
	sawSystemPrompt atomic.Bool
	promptPrefix    string
	prefixed        atomic.Bool

	softPreemptMidTurn bool
	preemptMu          sync.Mutex
	preemptPrompts     []string

	textFilterMu        sync.Mutex
	textFilter          TextChunkFilter
	vendorNotifyHandler func(method string, params json.RawMessage) []core.Event
	updateMetaHandler   func(sessionID string, params json.RawMessage) []core.Event
	closeOnce           sync.Once

	// modeAliases rewrites user mode names before they are matched
	// against the modes this session advertised. Copied at start.
	modeAliases map[string]string

	configMu      sync.RWMutex
	configOptions []acpConfigOption
	legacyModels  *acpModelsBlock
	reportedModel string

	// modelResolver maps a configured model onto an advertised option.
	modelResolver func(input string, optionValues []string) (value string, impliedEffort string)

	// compactCommand is the agent's compress prompt, in addition to "/compact".
	compactCommand string
	// compactionNotifyMethod is the vendor notification that reports async
	// compaction progress. Empty disables compaction tracking.
	compactionNotifyMethod string
	// showModelDisplayName enables GetModelDisplayName (set by wrappers).
	showModelDisplayName bool
	compactMu            sync.Mutex
	compactStatus        string

	// lastUpdate is the time of the newest session/update for this
	// session. updateNotify wakes a compaction quiet-wait.
	updateMu     sync.Mutex
	lastUpdate   time.Time
	updateNotify chan struct{}

	warnMu          sync.Mutex
	startupWarnings []string

	usageMu sync.Mutex
	usage   *core.ContextUsage
}

type permState struct {
	RPCID   json.RawMessage
	Options []permissionOption
	// Elicitation is non-nil when this pending request arrived via
	// elicitation/create instead of session/request_permission; it carries
	// what RespondPermission needs to build a CreateElicitationResponse.
	Elicitation *elicitationState
}

// acpSessionConfig bundles the inputs newACPSession needs. It's a
// struct rather than a long positional argument list because we keep
// adding optional knobs (initialMode, callbacks) and would otherwise
// break every call site each time.
type acpSessionConfig struct {
	allowedTools           []string
	command                string
	args                   []string
	extraEnv               []string
	workDir                string
	resumeSessionID        string
	authMethod             string
	initialMode            string // if non-empty, applied via session/set_mode after session/new
	initialModel           string // configured model, applied after initialMode
	initialEffort          string // configured reasoning effort, applied after the model
	modelResolver          func(input string, optionValues []string) (value string, impliedEffort string)
	compactCommand         string
	compactionNotifyMethod string
	showModelName          bool
	supportsMidTurnPrompt  bool
	softPreemptMidTurn     bool
	systemPrompt           string
	textFilterFactory      func(workDir string) TextChunkFilter
	vendorNotifyHandler    func(method string, params json.RawMessage) []core.Event
	updateMetaHandler      func(sessionID string, params json.RawMessage) []core.Event
	modeAliases            map[string]string
	promptPrefix           string
	callbacks              sessionCallbacks // may be nil
}

func newACPSession(ctx context.Context, cfg acpSessionConfig) (*acpSession, error) {
	absWorkDir := canonicalCwd(cfg.workDir)

	sessionCtx, cancel := context.WithCancel(ctx)
	s := &acpSession{
		allowedTools:           append([]string(nil), cfg.allowedTools...),
		workDir:                absWorkDir,
		events:                 make(chan core.Event, 128),
		ctx:                    sessionCtx,
		cancel:                 cancel,
		permByID:               make(map[string]permState),
		askByID:                make(map[string]cursorAskQuestionState),
		planByID:               make(map[string]json.RawMessage),
		toolInputByID:          make(map[string]string),
		toolNameByID:           make(map[toolCallKey]string),
		acpSessID:              cfg.resumeSessionID,
		callbacks:              cfg.callbacks,
		modeAliases:            cloneModeAliases(cfg.modeAliases),
		modelResolver:          cfg.modelResolver,
		compactCommand:         cfg.compactCommand,
		compactionNotifyMethod: cfg.compactionNotifyMethod,
		showModelDisplayName:   cfg.showModelName,
		softPreemptMidTurn:     cfg.softPreemptMidTurn,
		systemPrompt:           strings.TrimSpace(cfg.systemPrompt),
		vendorNotifyHandler:    cfg.vendorNotifyHandler,
		updateMetaHandler:      cfg.updateMetaHandler,
		promptPrefix:           strings.TrimSpace(cfg.promptPrefix),
		updateNotify:           make(chan struct{}, 1),
	}
	if cfg.textFilterFactory != nil {
		s.textFilter = cfg.textFilterFactory(absWorkDir)
	}
	s.alive.Store(true)
	s.midTurnSupported.Store(cfg.supportsMidTurnPrompt)

	cmd := exec.CommandContext(sessionCtx, cfg.command, cfg.args...)
	cmd.Dir = absWorkDir
	cmd.Env = core.MergeEnv(os.Environ(), cfg.extraEnv)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("acp: stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(&stderrBuf, os.Stderr)

	s.cmd = cmd
	s.tr = newTransport(stdout, stdin, s.onNotification, s.onServerRequest)

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("acp: start %s: %w", cfg.command, err)
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.tr.readLoop(sessionCtx)
		waitErr := cmd.Wait()
		if waitErr != nil {
			msg := stderrBuf.String()
			if msg != "" {
				slog.Error("acp: process exited", "error", waitErr, "stderr", msg)
				s.emit(core.Event{Type: core.EventError, Error: fmt.Errorf("%s", strings.TrimSpace(msg))})
			} else {
				slog.Debug("acp: process exited", "error", waitErr)
			}
		}
		s.alive.Store(false)
	}()

	if err := s.handshake(cfg.resumeSessionID, cfg.authMethod); err != nil {
		_ = s.Close()
		return nil, err
	}

	// Mode, then model, then thought_level. Failures are surfaced
	// through StartupWarning and do not fail the session.
	s.applyStartupPreferences(cfg.initialMode, cfg.initialModel, cfg.initialEffort)

	if s.callbacks != nil {
		s.callbacks.reportActiveSession(s)
	}

	return s, nil
}

// handshake runs initialize → optional authenticate → session/load or
// session/new, and caches modes, config options, and capabilities.
func (s *acpSession) handshake(resumeSessionID string, authMethod string) error {
	initOut, err := s.rpcInitialize()
	if err != nil {
		return err
	}
	s.applyInitialize(initOut)
	if err := s.maybeAuthenticate(authMethod); err != nil {
		return err
	}
	return s.openOrCreateSession(resumeSessionID, initOut.AgentCapabilities.LoadSession)
}

func (s *acpSession) rpcInitialize() (acpInitializeResult, error) {
	res, err := s.tr.call(s.ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
			// Advertise form-mode elicitation so agents with a structured
			// question bridge (kimi acp routes AskUserQuestion through
			// elicitation/create when this is set) use it instead of
			// degrading to a single-question request_permission prompt.
			"elicitation": map[string]any{
				"form": map[string]any{},
			},
		},
		"clientInfo": map[string]any{
			"name":    "cc-connect",
			"version": "1.0.0",
		},
	})
	if err != nil {
		return acpInitializeResult{}, fmt.Errorf("acp: initialize: %w", err)
	}
	var initOut acpInitializeResult
	if err := json.Unmarshal(res, &initOut); err != nil {
		return acpInitializeResult{}, fmt.Errorf("acp: parse initialize result: %w", err)
	}
	return initOut, nil
}

func (s *acpSession) applyInitialize(initOut acpInitializeResult) {
	listSupported := sessionListSupported(&initOut)
	deleteSupported := sessionDeleteSupported(&initOut)
	s.promptImages = initOut.AgentCapabilities.PromptCapabilities.Image
	s.resumeSupported = sessionResumeSupported(&initOut)
	s.closeSupported = sessionCloseSupported(&initOut)
	if midTurnPromptSupported(&initOut) {
		s.midTurnSupported.Store(true)
	}
	slog.Debug("acp: initialized",
		"protocol", initOut.ProtocolVersion,
		"load_session", initOut.AgentCapabilities.LoadSession,
		"resume_session", s.resumeSupported,
		"close_session", s.closeSupported,
		"list_sessions", listSupported,
		"delete_session", deleteSupported,
		"prompt_images", s.promptImages,
		"mid_turn_prompt", s.midTurnSupported.Load(),
	)
	if s.callbacks != nil {
		s.callbacks.reportListSupported(listSupported)
		s.callbacks.reportDeleteSupported(deleteSupported)
	}
}

func (s *acpSession) maybeAuthenticate(authMethod string) error {
	if strings.TrimSpace(authMethod) == "" {
		return nil
	}
	if _, err := s.tr.call(s.ctx, "authenticate", map[string]any{
		"methodId": authMethod,
	}); err != nil {
		return fmt.Errorf("acp: authenticate (%s): %w", authMethod, err)
	}
	slog.Debug("acp: authenticated", "method_id", authMethod)
	return nil
}

func (s *acpSession) openOrCreateSession(resumeSessionID string, loadSupported bool) error {
	wantResume := resumeSessionID != "" && resumeSessionID != core.ContinueSession
	if wantResume && loadSupported && s.tryLoadSession(resumeSessionID) {
		return nil
	}
	// session/load stays the resume path when it is advertised. Agents that
	// omit loadSession but advertise sessionCapabilities.resume (an object,
	// not a bool) are resumed with session/resume instead of session/new.
	if wantResume && !loadSupported && s.resumeSupported && s.tryResumeSession(resumeSessionID) {
		return nil
	}
	return s.createSession()
}

// tryResumeSession reconnects a persisted session. Like session/load, a
// successful result that omits sessionId keeps the id we asked for.
// replaying is set so a server that replays history cannot fill the event
// channel before StartSession returns. Servers that do not replay are
// unaffected.
func (s *acpSession) tryResumeSession(resumeSessionID string) bool {
	s.replaying.Store(true)
	defer s.replaying.Store(false)
	res, err := s.tr.call(s.ctx, "session/resume", map[string]any{
		"sessionId":  resumeSessionID,
		"cwd":        canonicalCwd(s.workDir),
		"mcpServers": []any{},
	})
	if err != nil {
		slog.Warn("acp: session/resume failed, starting new session", "error", err)
		return false
	}
	if err := s.absorbSessionResult(res, false); err != nil {
		slog.Warn("acp: session/resume parse failed, starting new session", "error", err)
		return false
	}
	if s.currentACPSessionID() == "" {
		s.setACPSessionID(resumeSessionID)
	}
	return true
}

// tryLoadSession resumes an existing session. A successful load that omits
// sessionId is still a success: some agents (Devin) return modes and
// configOptions only, and the id we asked to load stays in effect.
func (s *acpSession) tryLoadSession(resumeSessionID string) bool {
	s.replaying.Store(true)
	defer s.replaying.Store(false)
	loadRes, err := s.tr.call(s.ctx, "session/load", map[string]any{
		"sessionId":  resumeSessionID,
		"cwd":        canonicalCwd(s.workDir),
		"mcpServers": []any{},
	})
	if err != nil {
		slog.Warn("acp: session/load failed, starting new session", "error", err)
		return false
	}
	if err := s.absorbSessionResult(loadRes, false); err != nil {
		slog.Warn("acp: session/load parse failed, starting new session", "error", err)
		return false
	}
	if s.currentACPSessionID() == "" {
		s.setACPSessionID(resumeSessionID)
	}
	return true
}

func (s *acpSession) createSession() error {
	newRes, err := s.tr.call(s.ctx, "session/new", map[string]any{
		"cwd":        canonicalCwd(s.workDir),
		"mcpServers": []any{},
	})
	if err != nil {
		return fmt.Errorf("acp: session/new: %w", err)
	}
	if err := s.absorbSessionResult(newRes, true); err != nil {
		if err == errEmptyACPSessionID {
			return fmt.Errorf("acp: session/new: empty sessionId")
		}
		return fmt.Errorf("acp: parse session/new: %w", err)
	}
	s.createdFresh = true
	return nil
}

// absorbModes copies a modes block into the session's cache and fans
// it out to the parent agent callbacks (if any). Both the session and
// the agent need the information: the session uses it to validate
// SetLiveMode inputs; the agent uses it to render `/mode` menus in IM.
func (s *acpSession) absorbModes(block *acpModesBlock) {
	if block == nil || len(block.AvailableModes) == 0 {
		return
	}
	s.modesMu.Lock()
	s.availableModes = append(s.availableModes[:0], block.AvailableModes...)
	if block.CurrentModeID != "" {
		s.currentMode = block.CurrentModeID
	}
	s.modesMu.Unlock()
	if s.callbacks != nil {
		s.callbacks.reportModes(*block)
	}
}

// SetLiveModel changes the model of the active session via `session/set_config_option`.
func (s *acpSession) SetLiveModel(model string) bool {
	if !s.alive.Load() {
		return false
	}
	sid := s.currentACPSessionID()
	if sid == "" {
		return false
	}
	configID := "model"
	target := strings.TrimSpace(model)
	impliedEffort := ""
	if opt, hasOpt, _, _ := s.snapshotModelControls(); hasOpt {
		if strings.TrimSpace(opt.ID) != "" {
			configID = strings.TrimSpace(opt.ID)
		}
		if resolved, implied := s.resolveModelValue(target, opt); resolved != "" {
			target = resolved
			impliedEffort = implied
		}
	}
	res, err := s.tr.call(s.ctx, "session/set_config_option", map[string]any{
		"sessionId": sid,
		"configId":  configID,
		"value":     target,
	})
	if err != nil {
		slog.Warn("acp: session/set_config_option model failed", "error", err)
		return false
	}
	var resp struct {
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(res, &resp) == nil && len(resp.ConfigOptions) > 0 {
		s.absorbConfigOptions(resp.ConfigOptions)
	}
	if impliedEffort != "" {
		s.SetLiveReasoningEffort(impliedEffort)
	}
	// The model value is intentionally not logged; CodeQL taints it through
	// the generic core.ModelSwitcher path from provider config.
	slog.Info("acp: live model applied", "session_id", sid)
	return true
}

func (s *acpSession) setACPSessionID(id string) {
	s.acpSessMu.Lock()
	s.acpSessID = id
	s.acpSessMu.Unlock()
}

func (s *acpSession) currentACPSessionID() string {
	s.acpSessMu.RLock()
	defer s.acpSessMu.RUnlock()
	return s.acpSessID
}

// CurrentMode returns the ACP modeId most recently applied or reported
// for this session. Empty when the server never sent a modes block.
func (s *acpSession) CurrentMode() string {
	s.modesMu.RLock()
	defer s.modesMu.RUnlock()
	return s.currentMode
}

// SetLiveMode applies a permission mode change to the running session
// via `session/set_mode`. Returns true on success, false if the mode
// is unknown / the call errors / the session is closed.
//
// This is the implementation of core.LiveModeSwitcher for ACP
// sessions; the engine invokes it when the user runs `/mode <x>`,
// `/plan`, `/bypass`, etc. while a session is active.
//
// Client-side validation is important because at least one ACP server
// (devin acp in 2026.4.9) silently accepts unknown modeIds without
// any error, so a server-only check would let typos go undetected.
func (s *acpSession) SetLiveMode(mode string) bool {
	if !s.alive.Load() {
		return false
	}
	sid := s.currentACPSessionID()
	if sid == "" {
		return false
	}
	modeID := s.matchAvailableMode(mode)
	if modeID == "" {
		slog.Debug("acp: SetLiveMode rejected unknown mode",
			"mode", mode,
			"session_id", sid,
		)
		return false
	}
	if _, err := s.tr.call(s.ctx, "session/set_mode", map[string]any{
		"sessionId": sid,
		"modeId":    modeID,
	}); err != nil {
		slog.Warn("acp: session/set_mode failed",
			"mode", modeID,
			"session_id", sid,
			"error", err,
		)
		return false
	}
	s.modesMu.Lock()
	s.currentMode = modeID
	s.modesMu.Unlock()
	if s.callbacks != nil {
		// Re-publish current modeId so Agent.GetMode stays in sync.
		s.modesMu.RLock()
		available := append([]acpModeInfo(nil), s.availableModes...)
		s.modesMu.RUnlock()
		s.callbacks.reportModes(acpModesBlock{
			CurrentModeID:  modeID,
			AvailableModes: available,
		})
	}
	slog.Info("acp: live mode applied", "mode", modeID, "session_id", sid)
	return true
}

// matchAvailableMode resolves a user-typed mode string to a known ACP
// modeId. Aliases are applied first, then id and display name are
// compared case-insensitively. Returns "" when the resolved id is not
// in the modes this session advertised, so a typo is not sent.
func (s *acpSession) matchAvailableMode(input string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	aliased := lookupModeAlias(s.modeAliases, input)
	s.modesMu.RLock()
	modes := append([]acpModeInfo(nil), s.availableModes...)
	s.modesMu.RUnlock()
	if id := matchACPModeID(aliased, modes); id != "" {
		return id
	}
	return matchACPModeID(input, modes)
}

func matchACPModeID(input string, modes []acpModeInfo) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	for _, m := range modes {
		if strings.EqualFold(m.ID, input) || strings.EqualFold(m.Name, input) {
			return m.ID
		}
	}
	return ""
}

func (s *acpSession) onNotification(method string, params json.RawMessage) {
	if notify := strings.TrimSpace(s.compactionNotifyMethod); notify != "" && method == notify {
		s.noteCompaction(params)
		return
	}
	if method != "session/update" {
		if s.vendorNotifyHandler != nil && !s.replaying.Load() {
			for _, ev := range s.vendorNotifyHandler(method, params) {
				s.emit(ev)
			}
			return
		}
		if strings.HasPrefix(method, "_") {
			slog.Debug("acp: ignoring vendor notification", "method", method)
			return
		}
		slog.Debug("acp: notification", "method", method)
		return
	}
	s.noteSessionUpdate(params)
	toolName := s.resolveToolCallName(params)
	s.cacheToolCallInput(params)
	s.maybeAbsorbCurrentModeUpdate(params)
	s.maybeAbsorbConfigOptionUpdate(params)
	s.maybeAbsorbSessionInfoUpdate(params)
	s.maybeAbsorbUsageUpdate(params)
	sid := s.currentACPSessionID()
	slog.Debug("acp: session/update", "session_id", sid, "params_bytes", len(params))
	if s.replaying.Load() {
		s.maybeNoteReplayedSystemPrompt(params)
		return
	}
	if s.promptInFlight.Load() > 0 && isTransientProviderErrorChunk(params) {
		slog.Debug("acp: suppressed transient provider error chunk pending RPC outcome", "session_id", sid)
		return
	}
	events := mapSessionUpdate(sid, params)
	if s.updateMetaHandler != nil {
		if metaEvs := s.updateMetaHandler(sid, params); len(metaEvs) > 0 {
			events = append(metaEvs, events...)
		}
	}
	if kind, update, _ := peekSessionUpdate(params); kind == "tool_call_update" {
		events = s.refineToolUpdateEvents(update, events)
	}
	hasVisible := false
	for _, ev := range events {
		if ev.Type == core.EventToolResult && toolName != "" {
			ev.ToolName = toolName
		}
		if ev.Type == core.EventText {
			ev.Content = s.pushTextFilter(ev.Content)
			if ev.Content == "" {
				continue
			}
			hasVisible = true
		}
		s.emit(ev)
	}
	// Out-of-turn text (background work reporting after its turn ended —
	// e.g. kimi acp's "Compaction completed" chunk) would otherwise sit in
	// the events buffer until the next foreground turn drains and drops it
	// as stale. Close it with a synthetic result so the unsolicited reader
	// relays it immediately.
	if hasVisible && s.promptInFlight.Load() == 0 {
		s.scheduleOutOfTurnTextResult(sid)
	}
}

func (s *acpSession) scheduleOutOfTurnTextResult(sid string) {
	if sid == "" {
		sid = s.currentACPSessionID()
	}
	now := time.Now()
	s.outOfTurnTextMu.Lock()
	if s.outOfTurnTextSessionID != sid {
		s.outOfTurnTextSessionID = sid
		s.outOfTurnTextWindowStart = now
	}
	if s.outOfTurnTextWindowStart.IsZero() {
		s.outOfTurnTextWindowStart = now
	}
	if now.Sub(s.outOfTurnTextWindowStart) >= acpBackgroundTextMaxWindow {
		if s.outOfTurnTextTimer != nil {
			s.outOfTurnTextTimer.Stop()
			s.outOfTurnTextTimer = nil
		}
		s.outOfTurnTextWindowStart = time.Time{}
		s.outOfTurnTextGeneration++
		s.outOfTurnTextMu.Unlock()
		s.emit(core.Event{Type: core.EventResult, SessionID: sid, Done: true})
		return
	}
	s.outOfTurnTextGeneration++
	gen := s.outOfTurnTextGeneration
	if s.outOfTurnTextTimer != nil {
		s.outOfTurnTextTimer.Stop()
	}
	s.outOfTurnTextTimer = time.AfterFunc(acpBackgroundTextQuietDelay, func() {
		s.flushOutOfTurnTextResult(sid, gen)
	})
	s.outOfTurnTextMu.Unlock()
}

func (s *acpSession) flushOutOfTurnTextResult(sid string, generation int) {
	s.outOfTurnTextMu.Lock()
	if s.outOfTurnTextSessionID != sid || s.outOfTurnTextGeneration != generation {
		s.outOfTurnTextMu.Unlock()
		return
	}
	s.outOfTurnTextTimer = nil
	s.outOfTurnTextWindowStart = time.Time{}
	s.outOfTurnTextMu.Unlock()
	if s.promptInFlight.Load() != 0 {
		return
	}
	s.emit(core.Event{Type: core.EventResult, SessionID: sid, Done: true})
}

// maybeAbsorbCurrentModeUpdate watches session/update notifications
// for `current_mode_update` (server-driven mode switch, e.g. when the
// user toggles modes via the Windsurf/IDE UI while cc-connect is
// connected). Keeping currentMode in sync here means the IM `/mode`
// indicator reflects the true server state rather than the last
// client-initiated value.
func (s *acpSession) maybeAbsorbCurrentModeUpdate(params json.RawMessage) {
	var wrap struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil || len(wrap.Update) == 0 {
		return
	}
	var head struct {
		Kind          string `json:"sessionUpdate"`
		CurrentModeID string `json:"currentModeId"`
	}
	if json.Unmarshal(wrap.Update, &head) != nil {
		return
	}
	if head.Kind != "current_mode_update" || head.CurrentModeID == "" {
		return
	}
	s.modesMu.Lock()
	s.currentMode = head.CurrentModeID
	available := append([]acpModeInfo(nil), s.availableModes...)
	s.modesMu.Unlock()
	if s.callbacks != nil {
		s.callbacks.reportModes(acpModesBlock{
			CurrentModeID:  head.CurrentModeID,
			AvailableModes: available,
		})
	}
}

// cacheToolCallInput extracts and caches rawInput from tool_call and
// tool_call_update session updates so that handlePermissionRequest can look it
// up by toolCallId. OpenCode ACP bug (#7370): rawInput is empty in tool_call
// and request_permission, but populated in tool_call_update. We cache from
// both sources.
func (s *acpSession) evictToolInputCacheIfNeededLocked() {
	if len(s.toolInputByID) < toolInputCacheMaxEntries && len(s.toolResultByID) < toolInputCacheMaxEntries {
		return
	}
	target := toolInputCacheMaxEntries / 2
	for k := range s.toolInputByID {
		if len(s.toolInputByID) <= target && len(s.toolResultByID) <= target {
			break
		}
		delete(s.toolInputByID, k)
		delete(s.toolResultByID, k)
	}
	for k := range s.toolResultByID {
		if len(s.toolResultByID) <= target {
			break
		}
		delete(s.toolResultByID, k)
	}
}

func (s *acpSession) cacheToolCallInput(params json.RawMessage) {
	var wrap struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &wrap) != nil || len(wrap.Update) == 0 {
		return
	}
	var head struct {
		SessionUpdate string `json:"sessionUpdate"`
	}
	if json.Unmarshal(wrap.Update, &head) != nil {
		return
	}
	switch head.SessionUpdate {
	case "tool_call", "tool_call_update":
		// Keep the name cache in sync even when the update carries no
		// rawInput; permission requests look the name up by toolCallId.
		s.resolveToolCallName(params)
		var tc struct {
			ToolCallID string          `json:"toolCallId"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		}
		if json.Unmarshal(wrap.Update, &tc) != nil || tc.ToolCallID == "" {
			return
		}
		if len(tc.RawInput) == 0 || string(tc.RawInput) == "null" {
			return
		}
		kind := tc.Kind
		if head.SessionUpdate == "tool_call_update" {
			kind = ""
		}
		input := summarizeACPToolInput(kind, tc.RawInput)
		if input == "" {
			return
		}
		s.toolInputMu.Lock()
		if s.toolInputByID == nil {
			s.toolInputByID = make(map[string]string)
		}
		s.evictToolInputCacheIfNeededLocked()
		s.toolInputByID[tc.ToolCallID] = input
		s.toolInputMu.Unlock()
		slog.Info("acp: cached tool call input", "toolCallId", tc.ToolCallID, "input_bytes", len(input), "update", head.SessionUpdate)
	}
}

func (s *acpSession) cachedTool(id string) (name, input string) {
	s.toolInputMu.Lock()
	input = s.toolInputByID[id]
	s.toolInputMu.Unlock()
	s.toolNameMu.Lock()
	name = s.toolNameByID[toolCallKey{s.currentACPSessionID(), id}]
	s.toolNameMu.Unlock()
	return name, input
}

func (s *acpSession) onServerRequest(method string, id json.RawMessage, params json.RawMessage) {
	switch method {
	case "session/request_permission":
		s.handlePermissionRequest(id, params)
	case "elicitation/create":
		s.handleElicitationRequest(id, params)
	case "cursor/ask_question":
		s.handleCursorAskQuestion(id, params)
	case "cursor/create_plan":
		s.handleCursorCreatePlan(id, params)
	case "cursor/update_todos", "cursor/task", "cursor/generate_image":
		// Non-blocking Cursor extensions need no IM interaction.
		slog.Debug("acp: cursor extension request (no-op ack)", "method", method)
		_ = s.tr.respondSuccess(id, map[string]any{})
	default:
		if strings.HasPrefix(method, "cursor/") {
			slog.Debug("acp: unknown cursor extension, ack empty", "method", method)
			_ = s.tr.respondSuccess(id, map[string]any{})
			return
		}
		slog.Info("acp: unhandled server request", "method", method)
		_ = s.tr.respondError(id, -32601, "method not implemented")
	}
}

func (s *acpSession) handlePermissionRequest(id json.RawMessage, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
			Meta       map[string]any  `json:"_meta"`
		} `json:"toolCall"`
		Options []permissionOption `json:"options"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		_ = s.tr.respondError(id, -32602, "invalid params")
		return
	}
	slog.Debug("acp: permission request", "params_bytes", len(params))
	reqKey := jsonIDKey(id)

	s.permMu.Lock()
	s.permByID[reqKey] = permState{RPCID: id, Options: p.Options}
	s.permMu.Unlock()

	rawTool := map[string]any{}
	_ = json.Unmarshal(params, &rawTool)

	// OpenCode ACP bug (#7370): rawInput in request_permission is always {},
	// but tool_call_update (which arrives right after) has the real input.
	// Emit in a goroutine so we don't block the read loop, and wait briefly
	// for tool_call_update to populate the cache. Devin sends no title and
	// puts the shell command in _meta; that does not need the wait.
	metaCmd := editableCommand(p.ToolCall.Meta)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.waitForPermissionCache(p.ToolCall.ToolCallID, p.ToolCall.Title, p.ToolCall.Kind, metaCmd)
		toolName, toolInput := s.permissionDisplay(p.ToolCall.ToolCallID, p.ToolCall.Title, p.ToolCall.Kind, p.ToolCall.RawInput, metaCmd)
		if toolallowlist.Allows(s.allowedTools, toolName) {
			if err := s.RespondPermission(reqKey, core.PermissionResult{Behavior: "allow"}); err != nil {
				slog.Warn("acp: auto-approve tool", "request_id", reqKey, "tool", toolName, "error", err)
			}
			return
		}

		slog.Info("acp: permission request", "request_id", reqKey, "tool", toolName, "input_bytes", len(toolInput))
		s.emit(core.Event{
			Type:         core.EventPermissionRequest,
			RequestID:    reqKey,
			ToolName:     toolName,
			ToolInput:    toolInput,
			ToolInputRaw: rawTool,
			SessionID:    s.currentACPSessionID(),
		})
	}()
}

func editableCommand(meta map[string]any) string {
	if meta == nil {
		return ""
	}
	cmd, _ := meta["cognition.ai/editableCommand"].(string)
	return strings.TrimSpace(cmd)
}

func (s *acpSession) waitForPermissionCache(id, _, _, metaCmd string) {
	// A shell command in _meta is the display input. Other requests may
	// learn rawInput from a tool_call_update that arrives just after.
	if metaCmd != "" {
		return
	}
	for i := 0; i < 10; i++ {
		_, input := s.cachedTool(id)
		if input != "" {
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s *acpSession) permissionDisplay(id, title, kind string, raw json.RawMessage, metaCmd string) (string, string) {
	cachedName, cachedInput := s.cachedTool(id)
	toolName := strings.TrimSpace(title)
	if toolName == "" {
		toolName = strings.TrimSpace(kind)
	}
	if toolName == "" {
		toolName = cachedName
	}
	if toolName == "" && metaCmd != "" {
		toolName = "Shell"
	}
	if toolName == "" {
		toolName = "permission"
	}
	toolInput := cachedInput
	if toolInput == "" {
		toolInput = summarizeACPToolInput(kind, raw)
	}
	if toolInput == "" {
		toolInput = strings.TrimSpace(title)
	}
	if toolInput == "" {
		toolInput = metaCmd
	}
	if toolInput == "" {
		toolInput = id
	}
	return toolName, toolInput
}

// handleElicitationRequest bridges ACP elicitation/create (form mode) into
// the engine's AskUserQuestion wizard: the form schema becomes
// []core.UserQuestion and the request id is cached so RespondPermission can
// translate the collected answers back into a CreateElicitationResponse.
func (s *acpSession) handleElicitationRequest(id json.RawMessage, params json.RawMessage) {
	st, err := parseElicitationCreateParams(params)
	if err != nil {
		slog.Warn("acp: elicitation/create rejected", "error", err)
		// A JSON-RPC error lets agents like kimi acp fall back to the
		// request_permission question bridge.
		_ = s.tr.respondError(id, -32602, err.Error())
		return
	}
	reqKey := jsonIDKey(id)
	s.permMu.Lock()
	s.permByID[reqKey] = permState{RPCID: id, Elicitation: st}
	s.permMu.Unlock()

	questions := make([]core.UserQuestion, 0, len(st.Questions))
	for _, q := range st.Questions {
		questions = append(questions, q.Question)
	}
	var rawParams map[string]any
	_ = json.Unmarshal(params, &rawParams)
	slog.Info("acp: elicitation request", "request_id", reqKey, "questions", len(questions))
	s.emit(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    reqKey,
		ToolName:     "AskUserQuestion",
		ToolInput:    questions[0].Question,
		ToolInputRaw: rawParams,
		Questions:    questions,
		SessionID:    s.currentACPSessionID(),
	})
}

func (s *acpSession) emit(ev core.Event) {
	if ev.SessionID == "" {
		ev.SessionID = s.currentACPSessionID()
	}
	select {
	case s.events <- ev:
	case <-s.ctx.Done():
	}
}

var _ core.UserInputSteerer = (*acpSession)(nil)

func (s *acpSession) hasPendingInteractiveRequest() bool {
	s.permMu.Lock()
	hasPerm := len(s.permByID) > 0
	s.permMu.Unlock()
	if hasPerm {
		return true
	}
	s.askMu.Lock()
	hasAsk := len(s.askByID) > 0
	s.askMu.Unlock()
	if hasAsk {
		return true
	}
	s.planMu.Lock()
	hasPlan := len(s.planByID) > 0
	s.planMu.Unlock()
	return hasPlan
}

// SteerUserInput delivers mid-turn input concurrently when the server
// supports prompt-while-running (e.g. Factory Droid's _meta.factory.promptWhileRunning
// or Antigravity ACP). When idle or unsupported, returns (false, nil) so the
// engine falls back to the normal Send path.
func (s *acpSession) SteerUserInput(prompt string) (bool, error) {
	if !s.alive.Load() {
		return false, fmt.Errorf("acp: session closed")
	}
	if s.promptInFlight.Load() == 0 {
		return false, nil
	}
	if !s.midTurnSupported.Load() {
		if s.softPreemptMidTurn {
			prepared, _ := s.preparePrompt(prompt, "", nil, nil)
			if err := s.enqueueSoftPreempt(prepared); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, nil
	}
	sid := s.currentACPSessionID()
	if sid == "" {
		return false, fmt.Errorf("acp: no agent session id")
	}
	prepared, blocks := s.preparePrompt(prompt, "", nil, nil)
	if err := s.dispatchMidTurnPrompt(sid, prepared, blocks); err != nil {
		return false, err
	}
	return true, nil
}

func (s *acpSession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !s.alive.Load() {
		return fmt.Errorf("acp: session closed")
	}

	// /ps injects a supplement while a turn is already running. For servers
	// that advertise mid-turn prompt support, send concurrently without waiting
	// for sendMu (which is held by the active outer turn).
	if s.promptInFlight.Load() > 0 {
		if s.midTurnSupported.Load() {
			sid := s.currentACPSessionID()
			if sid == "" {
				return fmt.Errorf("acp: no agent session id")
			}
			prepared, blocks := s.preparePrompt(prompt, messageID, images, files)
			return s.dispatchMidTurnPrompt(sid, prepared, blocks)
		}
		if s.softPreemptMidTurn {
			prepared, _ := s.preparePrompt(prompt, messageID, images, files)
			return s.enqueueSoftPreempt(prepared)
		}
	}

	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	prompt, blocks := s.preparePrompt(prompt, messageID, images, files)
	sid := s.currentACPSessionID()
	if sid == "" {
		return fmt.Errorf("acp: no agent session id")
	}
	return s.dispatchPrompt(sid, prompt, blocks)
}

func (s *acpSession) dispatchMidTurnPrompt(sid, prompt string, blocks []any) error {
	if s.hasPendingInteractiveRequest() {
		return fmt.Errorf("acp: waiting for a permission or question answer")
	}
	params := map[string]any{
		"sessionId": sid,
		"prompt":    blocks,
	}
	slog.Debug("acp: sending mid-turn session/prompt", "session_id", sid, "prompt_len", len(prompt))
	s.promptInFlight.Add(1)
	defer s.promptInFlight.Add(-1)
	if _, err := s.tr.call(s.ctx, "session/prompt", params); err != nil {
		return fmt.Errorf("acp: mid-turn session/prompt: %w", err)
	}
	return nil
}

func (s *acpSession) preparePrompt(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) (string, []any) {
	filePaths := core.SaveFilesToDisk(s.workDir, messageID, files)
	prompt = core.AppendFileRefs(prompt, filePaths)
	if len(images) > 0 && !s.promptImages {
		// Agents that advertise promptCapabilities.image=false cannot take
		// inline image blocks. Save the bytes and reference the path.
		prompt = s.appendImageRefs(prompt, images)
	}
	if s.prefixed.CompareAndSwap(false, true) {
		var prefixes []string
		if s.systemPrompt != "" && (s.createdFresh || !s.sawSystemPrompt.Load()) {
			prefixes = append(prefixes, "<system-reminder>\n"+s.systemPrompt+"\n</system-reminder>")
		}
		if s.createdFresh && s.promptPrefix != "" {
			prefixes = append(prefixes, s.promptPrefix)
		}
		if len(prefixes) > 0 {
			joined := strings.Join(prefixes, "\n\n")
			if strings.TrimSpace(prompt) == "" {
				prompt = joined
			} else {
				prompt = joined + "\n\n" + prompt
			}
		}
	}
	return prompt, buildPromptBlocks(prompt, images, s.promptImages)
}

func (s *acpSession) dispatchPrompt(sid, prompt string, blocks []any) error {
	slog.Debug("acp: sending session/prompt", "session_id", sid, "prompt_len", len(prompt))
	if s.isCompactPrompt(prompt) {
		s.resetCompaction()
	}
	s.promptInFlight.Add(1)
	curPrompt := prompt
	curBlocks := blocks
	var res json.RawMessage
	var err error
	for {
		params := map[string]any{
			"sessionId": sid,
			"prompt":    curBlocks,
		}
		res, err = s.tr.call(s.ctx, "session/prompt", params)
		if nextSupplement := s.takeSoftPreemptPrompt(); nextSupplement != "" && s.alive.Load() && s.ctx.Err() == nil {
			slog.Info("acp: continuing turn with soft-preempted mid-turn prompt", "session_id", sid)
			curPrompt = "[User mid-turn instruction update — incorporate this and continue from your progress so far]:\n" + nextSupplement
			curBlocks = buildPromptBlocks(curPrompt, nil, false)
			continue
		}
		if err != nil && !s.isCompactPrompt(curPrompt) && s.alive.Load() && s.ctx.Err() == nil && isRecoverableProviderUnavailable(err) {
			res, err = s.recoverProviderUnavailable(sid)
			if nextSupplement := s.takeSoftPreemptPrompt(); nextSupplement != "" && s.alive.Load() && s.ctx.Err() == nil {
				curPrompt = "[User mid-turn instruction update — incorporate this and continue from your progress so far]:\n" + nextSupplement
				curBlocks = buildPromptBlocks(curPrompt, nil, false)
				continue
			}
		}
		break
	}
	if err != nil {
		_, _ = s.flushTextFilter()
		s.promptInFlight.Add(-1)
		s.emit(core.Event{Type: core.EventError, Error: err})
		return fmt.Errorf("acp: session/prompt: %w", err)
	}
	slog.Debug("acp: session/prompt response", "session_id", sid, "response_len", len(res), "response", string(res))
	inTok, outTok, cacheRead := s.absorbPromptResult(res)
	s.waitForCompaction(curPrompt)
	tail, attachments := s.flushTextFilter()
	if tail != "" {
		s.emit(core.Event{Type: core.EventText, Content: tail, SessionID: sid})
	}
	// Text was streamed via session/update; engine aggregates EventText.
	// Keep the in-flight mark until after EventResult is queued so a text
	// chunk racing in from the read loop is not mistaken for out-of-turn
	// background output.
	s.emit(core.Event{
		Type:                 core.EventResult,
		SessionID:            sid,
		Done:                 true,
		InputTokens:          inTok,
		OutputTokens:         outTok,
		CacheReadInputTokens: cacheRead,
		AttachmentPaths:      attachments,
	})
	s.promptInFlight.Add(-1)
	return nil
}

func (s *acpSession) appendImageRefs(prompt string, images []core.ImageAttachment) string {
	attachDir := filepath.Join(s.workDir, ".cc-connect", "attachments")
	if err := os.MkdirAll(attachDir, 0o755); err != nil {
		slog.Warn("acp: mkdir attachments failed", "error", err)
		return prompt
	}
	var paths []string
	for i, img := range images {
		ext := ".bin"
		switch img.MimeType {
		case "image/jpeg":
			ext = ".jpg"
		case "image/gif":
			ext = ".gif"
		case "image/webp":
			ext = ".webp"
		case "image/png", "":
			ext = ".png"
		}
		fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixMilli(), i, ext)
		fpath := filepath.Join(attachDir, fname)
		if err := os.WriteFile(fpath, img.Data, 0o644); err != nil {
			slog.Error("acp: save image failed", "error", err)
			continue
		}
		paths = append(paths, fpath)
	}
	if len(paths) == 0 {
		return prompt
	}
	if prompt == "" {
		prompt = "User sent image(s)."
	}
	return prompt + "\n\n(Image files saved locally: " + strings.Join(paths, ", ") + ")"
}

func (s *acpSession) RespondPermission(requestID string, result core.PermissionResult) error {
	if !s.alive.Load() {
		return fmt.Errorf("acp: session closed")
	}

	s.askMu.Lock()
	ask, isAsk := s.askByID[requestID]
	if isAsk {
		delete(s.askByID, requestID)
	}
	s.askMu.Unlock()
	if isAsk {
		outcome := cursorAskQuestionOutcome{Outcome: "skipped"}
		if !strings.EqualFold(result.Behavior, "allow") {
			outcome.Reason = "user declined"
		} else if answers := mapCursorAnswers(ask.Questions, result.UpdatedInput); len(answers) > 0 {
			outcome.Outcome = "answered"
			outcome.Answers = answers
		}
		return s.tr.respondSuccess(ask.RPCID, cursorAskQuestionResponse{Outcome: outcome})
	}

	s.planMu.Lock()
	planID, isPlan := s.planByID[requestID]
	if isPlan {
		delete(s.planByID, requestID)
	}
	s.planMu.Unlock()
	if isPlan {
		outcome := "rejected"
		if strings.EqualFold(result.Behavior, "allow") {
			outcome = "accepted"
		}
		return s.tr.respondSuccess(planID, cursorCreatePlanResponse{Outcome: cursorCreatePlanOutcome{Outcome: outcome}})
	}

	s.permMu.Lock()
	st, ok := s.permByID[requestID]
	if ok {
		delete(s.permByID, requestID)
	}
	s.permMu.Unlock()
	if !ok {
		return fmt.Errorf("acp: unknown permission request %q", requestID)
	}

	if st.Elicitation != nil {
		res := buildElicitationResponse(st.Elicitation, result)
		slog.Debug("acp: elicitation response", "request_id", requestID, "action", res["action"])
		return s.tr.respondSuccess(st.RPCID, res)
	}

	allow := strings.EqualFold(result.Behavior, "allow")
	optID := pickPermissionOptionID(allow, st.Options)
	if allow && optID == "" {
		slog.Warn("acp: allow requested but agent sent no options", "request_id", requestID)
		return s.tr.respondError(st.RPCID, -32603, "no permission options from agent")
	}
	res := buildPermissionResult(allow, optID)

	slog.Debug("acp: permission response", "request_id", requestID, "allow", allow, "option_id", optID)
	return s.tr.respondSuccess(st.RPCID, res)
}

func (s *acpSession) Events() <-chan core.Event {
	return s.events
}

func (s *acpSession) CurrentSessionID() string {
	return s.currentACPSessionID()
}

// CancelTurn sends an ACP session/cancel notification to abort the current
// turn while keeping the session alive. The agent should cancel the active
// LLM request and persist state, then wait for the next user message on the
// same connection. This is used by /stop instead of Close().
func (s *acpSession) CancelTurn() error {
	sid := s.currentACPSessionID()
	if sid == "" {
		return fmt.Errorf("acp: no active session to cancel")
	}
	if s.tr == nil {
		return fmt.Errorf("acp: transport not available")
	}
	slog.Debug("acp: cancelling current turn", "session_id", sid)
	return s.tr.sendNotification("session/cancel", map[string]any{
		"sessionId": sid,
	})
}

func (s *acpSession) Alive() bool {
	return s.alive.Load()
}

// requestSessionClose asks the agent to flush and dispose the session
// before the process is killed. It runs only when initialize advertised
// sessionCapabilities.close. Failures are logged; Close still tears down
// the process.
func (s *acpSession) requestSessionClose() {
	if s == nil || !s.closeSupported || s.tr == nil {
		return
	}
	sid := s.currentACPSessionID()
	if sid == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := s.tr.call(ctx, "session/close", map[string]any{"sessionId": sid}); err != nil {
		slog.Debug("acp: session/close failed", "session_id", sid, "error", err)
	}
}

func (s *acpSession) Close() error {
	s.closeOnce.Do(func() {
		s.requestSessionClose()
		s.alive.Store(false)
		s.cancel()
		s.outOfTurnTextMu.Lock()
		if s.outOfTurnTextTimer != nil {
			s.outOfTurnTextTimer.Stop()
			s.outOfTurnTextTimer = nil
		}
		s.outOfTurnTextGeneration++
		s.outOfTurnTextMu.Unlock()
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
			close(s.events)
		case <-time.After(8 * time.Second):
			slog.Warn("acp: close timed out waiting for I/O loop")
		}
	})
	return nil
}

// summarizeACPToolInput extracts a human-readable summary from ACP tool rawInput.
// A shell command is the first line so a renderer that keeps only that line
// still shows the command. A description, when present, follows as a comment.
func summarizeACPToolInput(kind string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return string(raw)
	}
	if len(m) == 0 {
		return ""
	}
	cmd := firstStringField(m, "command", "CommandLine", "Command", "cmd", "script", "Script")
	path := firstStringField(m, "file_path", "filePath", "FilePath", "path", "Path", "AbsolutePath", "absolute_path")
	switch strings.ToLower(kind) {
	case "bash", "shell", "terminal", "execute":
		if cmd != "" {
			return withCommandDescription(m, cmd)
		}
	case "read", "write", "edit":
		if path != "" {
			return path
		}
	}
	// Fallback: try extracting command with description before formatting JSON.
	if cmd != "" {
		return withCommandDescription(m, cmd)
	}
	if path != "" {
		return path
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return string(b)
}

// firstStringField returns the first non-empty string value among keys.
// ACP agents are free to shape rawInput, and some (for example Antigravity's
// CLI) use PascalCase keys such as CommandLine and Path.
func firstStringField(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func withCommandDescription(m map[string]any, cmd string) string {
	if desc := strings.TrimSpace(firstStringField(m, "description", "Description")); desc != "" {
		return cmd + "\n# " + desc
	}
	return cmd
}

// acpToolResultMark is the last tool output emitted for one tool call.
type acpToolResultMark struct {
	content string
	partial bool
}

func (s *acpSession) cachedToolName(id string) string {
	s.toolNameMu.Lock()
	defer s.toolNameMu.Unlock()
	return s.toolNameByID[toolCallKey{s.currentACPSessionID(), id}]
}

// refineToolUpdateEvents names tool results from tool_call_update with the
// title cached from the originating tool_call (updates usually omit it, which
// made the raw toolCallId show up as the tool name) and drops a result whose
// output repeats the last one emitted for the same tool call with the same
// partial-ness. A final result that copies the last snapshot is kept so
// non-card render paths, which ignore partials, still show the output.
func (s *acpSession) refineToolUpdateEvents(update json.RawMessage, events []core.Event) []core.Event {
	var u struct {
		ToolCallID string `json:"toolCallId"`
	}
	if json.Unmarshal(update, &u) != nil || u.ToolCallID == "" {
		return events
	}
	name := s.cachedToolName(u.ToolCallID)
	s.toolInputMu.Lock()
	defer s.toolInputMu.Unlock()
	if s.toolResultByID == nil {
		s.toolResultByID = make(map[string]acpToolResultMark)
	}
	out := events[:0]
	for _, ev := range events {
		if ev.Type == core.EventToolResult {
			if name != "" && (ev.ToolName == u.ToolCallID || ev.ToolName == "tool") {
				ev.ToolName = name
			}
			if ev.ToolCallID == "" {
				ev.ToolCallID = u.ToolCallID
			}
			prev, seen := s.toolResultByID[u.ToolCallID]
			if seen && prev.content == ev.Content && prev.partial == ev.Partial {
				continue
			}
			s.toolResultByID[u.ToolCallID] = acpToolResultMark{content: ev.Content, partial: ev.Partial}
		}
		out = append(out, ev)
	}
	return out
}
