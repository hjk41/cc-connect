package antigravity

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// agy 1.5.13 fixed ACP's session working directory and attached file context.
// Earlier CLIs and wrappers without a version surface retain the print adapter.
func supportsAgyACP(ctx context.Context, command string, extraArgs []string, workDir string, env []string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, command, append(append([]string{}, extraArgs...), "--version")...)
	cmd.Dir = workDir
	cmd.Env = core.MergeEnv(os.Environ(), env)
	prepareCmdForKill(cmd)
	cmd.Cancel = func() error { return forceKillCmd(cmd) }
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return false
	}
	var major, minor, patch int
	version := strings.TrimSpace(string(output))
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		return false
	}
	return major > 1 || major == 1 && (minor > 5 || minor == 5 && patch >= 13)
}

type agyACPReply struct {
	result json.RawMessage
	err    error
}

type agyACPPrompt struct {
	// Resolve the send from this prompt's own reply, or once it becomes the
	// sole pending prompt after a predecessor finishes (`turnTerminalPending`
	// and `len(prompts) == 1`) and emits qualifying turn activity
	// (`agent_thought_chunk`, `agent_message_chunk`, `tool_call`, non-empty
	// `plan`, or matching-session `permissionACP`), never from predecessor or
	// session-scoped updates (`usage_update`, `tool_call_update`).
	handover chan error
}

func resolveACPPromptHandover(p *agyACPPrompt, err error) {
	if p.handover != nil {
		p.handover <- err
		p.handover = nil
	}
}

type agyACPRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *agyACPRPCError) Error() string {
	return fmt.Sprintf("%d: %s", e.Code, e.Message)
}

var (
	// Align with core's defaultEventIdleTimeout (2h): Antigravity turns often
	// wait silently on background shell tasks, subagents, or CI watches for
	// 15–45+ minutes without emitting intermediate ACP session/update events.
	// Explicit timeout_mins still enforces a hard wall-clock cap.
	agyACPDefaultTurnTimeout = 2 * time.Hour
	agyACPSettlementTimeout  = 45 * time.Second
	agyACPIdleFlushDelay     = 1500 * time.Millisecond
)

type agyACPPermission struct {
	id      json.RawMessage
	options []struct {
		ID   string `json:"optionId"`
		Kind string `json:"kind"`
	}
}

type agyACPSession struct {
	*antigravitySession
	effort                string
	ctxWindowOverride     int
	allowedTools          []string
	promptPrefix          string
	systemPrompt          string
	nativeSystemPrompt    bool
	prefixed              atomic.Bool
	createdFresh          bool
	usageMu               sync.Mutex
	lastUsage             *core.ContextUsage
	shared                *agyACPProcess
	sharedBorrowActive    bool
	sharedDetached        bool
	inboxMu               sync.Mutex
	inbox                 []func()
	inboxClosed           bool
	inboxWake             chan struct{}
	inboxStop             chan struct{}
	inboxStopOnce         sync.Once
	inboxWg               sync.WaitGroup
	cmd                   *exec.Cmd
	stdin                 io.WriteCloser
	writeMu               sync.Mutex
	stateMu               sync.Mutex
	nextID                int64
	waiters               map[string]chan agyACPReply
	prompts               map[string]*agyACPPrompt
	permissions           map[string]agyACPPermission
	elicitations          map[string]*agyElicitationState
	baseModels            []string
	modelDisplayNames     map[string]string
	availableModels       []core.ModelOption
	thoughtLevels         []string
	reportedModel         string
	reportedEffort        string
	currentMode           string
	onCapabilities        func(thoughtLevels []string)
	ready                 bool
	thought               strings.Builder
	text                  strings.Builder
	usage                 agyACPTokenUsage
	turnError             error
	turnTimer             *time.Timer
	turnSequence          uint64
	turnCancelledSeq      uint64
	turnDeadline          time.Time
	turnSettling          bool
	turnTerminalPending   bool
	usageIncomplete       bool
	contextPrompt         int64
	reportedContextWindow int
	turnContextUsed       int
	idleFlushDelay        time.Duration
	idleTimer             *time.Timer
	idleTimerGen          uint64
	idleActive            bool
	idleTools             map[string]struct{}
	idleAnonymousTools    int
	idleContextStop       func() bool
	standby               *agyACPStandbyPool
	standbySpec           agyACPStandbySpec
	procCancel            context.CancelFunc
	supportsClose         bool
}

func buildAgyACPArgs(extraArgs []string, mode string) []string {
	args := append(append([]string{}, extraArgs...), "acp")
	switch mode {
	case "yolo":
		args = append(args, "--dangerously-skip-permissions")
	case "plan":
		args = append(args, "--sandbox")
	}
	return args
}

func newAgyACPSession(ctx context.Context, command string, extraArgs []string, workDir, model, effort, mode, resumeID string, env []string, timeout time.Duration, window int) (*agyACPSession, error) {
	return newAgyACPSessionWithOptions(ctx, command, extraArgs, workDir, model, effort, mode, resumeID, env, timeout, window, nil, "", "", nil)
}

func newAgyACPSessionWithOptions(ctx context.Context, command string, extraArgs []string, workDir, model, effort, mode, resumeID string, env []string, timeout time.Duration, window int, allowedTools []string, promptPrefix, systemPrompt string, onCapabilities func(thoughtLevels []string)) (*agyACPSession, error) {
	return newAgyACPSessionWithPool(ctx, defaultAgyACPPool, command, extraArgs, workDir, model, effort, mode, resumeID, env, nil, false, timeout, window, allowedTools, promptPrefix, systemPrompt, onCapabilities)
}

func newAgyACPSessionWithStandby(ctx context.Context, command string, extraArgs []string, workDir, model, effort, mode, resumeID string, env []string, timeout time.Duration, window int, standby *agyACPStandbyPool) (*agyACPSession, error) {
	return newAgyACPSessionWithStandbyOptions(ctx, command, extraArgs, workDir, model, effort, mode, resumeID, env, timeout, window, standby, nil, "", "", nil)
}

func newAgyACPSessionWithStandbyOptions(ctx context.Context, command string, extraArgs []string, workDir, model, effort, mode, resumeID string, env []string, timeout time.Duration, window int, standby *agyACPStandbyPool, allowedTools []string, promptPrefix, systemPrompt string, onCapabilities func(thoughtLevels []string)) (*agyACPSession, error) {
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	args := buildAgyACPArgs(extraArgs, mode)
	s := &agyACPSession{
		antigravitySession: newAntigravitySessionState(ctx, command, extraArgs, absDir, model, mode, resumeID, env, timeout),
		effort:             effort,
		ctxWindowOverride:  window,
		allowedTools:       append([]string(nil), allowedTools...),
		promptPrefix:       strings.TrimSpace(promptPrefix),
		systemPrompt:       strings.TrimSpace(systemPrompt),
		waiters:            make(map[string]chan agyACPReply),
		prompts:            make(map[string]*agyACPPrompt),
		permissions:        make(map[string]agyACPPermission),
		elicitations:       make(map[string]*agyElicitationState),
		modelDisplayNames:  make(map[string]string),
		currentMode:        mode,
		onCapabilities:     onCapabilities,
		idleTools:          make(map[string]struct{}),
		standby:            standby,
	}
	if standby != nil {
		s.standbySpec = buildAgyACPStandbySpec(command, args, absDir, env)
		if slot := standby.claim(s.standbySpec); slot != nil {
			if lines, ok := slot.attach(); ok {
				s.cmd = slot.cmd
				s.stdin = slot.stdin
				s.nextID = slot.nextID
				stopWatch := context.AfterFunc(s.ctx, slot.terminate)
				s.procCancel = func() {
					stopWatch()
					slot.terminate()
				}
				s.supportsClose = slot.supportsClose
				s.wg.Add(1)
				go s.readACPClaimed(slot, lines)
				if err := s.initializeACPSession(resumeID, true); err != nil {
					_ = s.Close()
					return nil, err
				}
				s.stateMu.Lock()
				s.ready = true
				s.stateMu.Unlock()
				s.idleContextStop = context.AfterFunc(s.ctx, s.cancelIdleWakeOnContext)
				return s, nil
			}
			slot.stop()
		}
	}

	cmd := exec.CommandContext(s.ctx, command, args...)
	cmd.Dir = absDir
	cmd.Env = core.MergeEnv(os.Environ(), env)
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.cancel()
		return nil, err
	}
	s.stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		s.cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		s.cancel()
		return nil, fmt.Errorf("antigravity ACP start: %w", err)
	}
	s.cmd = cmd
	s.wg.Add(1)
	go s.readACP(cmd, stdout)
	if err := s.initializeACPSession(resumeID, false); err != nil {
		_ = s.Close()
		return nil, err
	}
	s.stateMu.Lock()
	s.ready = true
	s.stateMu.Unlock()
	s.idleContextStop = context.AfterFunc(s.ctx, s.cancelIdleWakeOnContext)
	return s, nil
}

func newAgyACPSessionWithPool(ctx context.Context, pool *agyACPProcessPool, command string, extraArgs []string, workDir, model, effort, mode, resumeID string, env, keyEnv []string, hasKeyEnv bool, timeout time.Duration, window int, allowedTools []string, promptPrefix, systemPrompt string, onCapabilities func(thoughtLevels []string)) (*agyACPSession, error) {
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	if pool == nil {
		pool = defaultAgyACPPool
	}
	proc, err := pool.acquire(ctx, agyACPProcessSpec{
		command:   command,
		extraArgs: extraArgs,
		mode:      mode,
		workDir:   absDir,
		env:       env,
		keyEnv:    keyEnv,
		hasKeyEnv: hasKeyEnv,
	})
	if err != nil {
		return nil, err
	}

	s := &agyACPSession{
		antigravitySession: newAntigravitySessionState(ctx, command, extraArgs, absDir, model, mode, resumeID, env, timeout),
		effort:             effort,
		ctxWindowOverride:  window,
		allowedTools:       append([]string(nil), allowedTools...),
		promptPrefix:       strings.TrimSpace(promptPrefix),
		systemPrompt:       strings.TrimSpace(systemPrompt),
		shared:             proc,
		sharedBorrowActive: true,
		waiters:            make(map[string]chan agyACPReply),
		prompts:            make(map[string]*agyACPPrompt),
		permissions:        make(map[string]agyACPPermission),
		elicitations:       make(map[string]*agyElicitationState),
		modelDisplayNames:  make(map[string]string),
		currentMode:        mode,
		onCapabilities:     onCapabilities,
		idleTools:          make(map[string]struct{}),
	}
	s.startSharedInbox()
	if err := s.initializeACP(resumeID); err != nil {
		_ = s.Close()
		return nil, err
	}
	s.stateMu.Lock()
	s.ready = true
	s.stateMu.Unlock()
	s.idleContextStop = context.AfterFunc(s.ctx, s.cancelIdleWakeOnContext)
	return s, nil
}

func (s *agyACPSession) startSharedInbox() {
	s.inboxWake = make(chan struct{}, 1)
	s.inboxStop = make(chan struct{})
	s.inboxWg.Add(1)
	go func() {
		defer s.inboxWg.Done()
		for {
			select {
			case <-s.inboxStop:
				return
			case <-s.inboxWake:
				for {
					s.inboxMu.Lock()
					if len(s.inbox) == 0 {
						s.inboxMu.Unlock()
						break
					}
					fn := s.inbox[0]
					s.inbox[0] = nil
					s.inbox = s.inbox[1:]
					if len(s.inbox) == 0 {
						s.inbox = nil
					}
					s.inboxMu.Unlock()
					fn()
				}
			}
		}
	}()
}

func (s *agyACPSession) enqueueShared(fn func()) {
	s.inboxMu.Lock()
	if s.inboxClosed || s.inboxWake == nil {
		s.inboxMu.Unlock()
		return
	}
	s.inbox = append(s.inbox, fn)
	s.inboxMu.Unlock()
	select {
	case s.inboxWake <- struct{}{}:
	default:
	}
}

func (s *agyACPSession) stopSharedInbox() {
	s.inboxStopOnce.Do(func() {
		s.inboxMu.Lock()
		s.inboxClosed = true
		s.inbox = nil
		s.inboxMu.Unlock()
		if s.inboxStop != nil {
			close(s.inboxStop)
		}
	})
	s.inboxWg.Wait()
}

func (s *agyACPSession) initializeACP(resumeID string) error {
	return s.initializeACPSession(resumeID, false)
}

func (s *agyACPSession) initializeACPSession(resumeID string, skipInitialize bool) error {
	var supportsSystemPromptAppend bool
	if s.shared != nil {
		s.shared.mu.Lock()
		supportsSystemPromptAppend = s.shared.supportsSysPrompt
		s.supportsClose = s.shared.supportsClose
		s.shared.mu.Unlock()
	} else if !skipInitialize {
		initReply, err := s.callACP("initialize", map[string]any{
			"protocolVersion": 1,
			"clientCapabilities": map[string]any{
				"elicitation": map[string]any{
					"form": map[string]any{},
				},
			},
			"clientInfo": map[string]any{"name": "cc-connect", "version": "1"},
		})
		if err != nil {
			return err
		}
		supportsSystemPromptAppend = acpSupportsSystemPromptAppend(initReply)
		s.supportsClose = parseInitSupportsSessionClose(initReply)
	}

	method := "session/new"
	params := map[string]any{"cwd": s.workDir, "mcpServers": []any{}}
	if supportsSystemPromptAppend && s.systemPrompt != "" {
		params["_meta"] = map[string]any{
			"antigravity": map[string]any{
				"systemPrompt": map[string]any{
					"append": s.systemPrompt,
				},
			},
		}
		s.nativeSystemPrompt = true
	}
	if resumeID != "" && resumeID != core.ContinueSession {
		method = "session/resume"
		params["sessionId"] = resumeID
	} else {
		s.createdFresh = true
	}
	reply, err := s.callACP(method, params)
	if err != nil {
		return err
	}
	var created struct {
		SessionID string `json:"sessionId"`
		Modes     *struct {
			CurrentModeID string `json:"currentModeId"`
		} `json:"modes"`
		Models *struct {
			CurrentModelID  string `json:"currentModelId"`
			AvailableModels []struct {
				ModelID string `json:"modelId"`
				Name    string `json:"name"`
			} `json:"availableModels"`
		} `json:"models"`
		ConfigOptions []agyACPConfigOption `json:"configOptions"`
	}
	if err := json.Unmarshal(reply, &created); err != nil || created.SessionID == "" {
		return fmt.Errorf("antigravity ACP %s returned no session id", method)
	}
	s.chatID.Store(created.SessionID)
	if s.shared != nil {
		if err := s.shared.attachSession(s, created.SessionID); err != nil {
			s.stateMu.Lock()
			s.sharedBorrowActive = false
			s.stateMu.Unlock()
			return err
		}
		s.stateMu.Lock()
		s.sharedBorrowActive = false
		s.stateMu.Unlock()
	}
	s.absorbInitMetadata(created.Models, created.ConfigOptions, created.Modes)

	effectiveEffort := strings.TrimSpace(s.effort)
	if s.model != "" {
		s.stateMu.Lock()
		baseModels := append([]string(nil), s.baseModels...)
		s.stateMu.Unlock()
		if base, implied := splitAntigravityModelEffort(s.model, baseModels); base != "" && len(baseModels) > 0 {
			if err := s.setACPOption("session/set_config_option", map[string]any{"sessionId": created.SessionID, "configId": "model", "value": base}, true); err != nil {
				return err
			}
			s.stateMu.Lock()
			s.reportedModel = base
			s.stateMu.Unlock()
			if effectiveEffort == "" && implied != "" {
				effectiveEffort = implied
			}
		} else {
			if err := s.setACPOption("session/set_model", map[string]any{"sessionId": created.SessionID, "modelId": s.model}, true); err != nil {
				return err
			}
			s.stateMu.Lock()
			s.reportedModel = s.model
			s.stateMu.Unlock()
		}
	}
	if effectiveEffort != "" {
		if err := s.setACPOption("session/set_config_option", map[string]any{"sessionId": created.SessionID, "configId": "thought_level", "value": effectiveEffort}, true); err != nil {
			return err
		}
		s.stateMu.Lock()
		s.reportedEffort = effectiveEffort
		s.stateMu.Unlock()
	}
	if s.mode != "yolo" {
		if err := s.setACPOption("session/set_mode", map[string]any{"sessionId": created.SessionID, "modeId": s.mode}, s.mode == "" || s.mode == "default"); err != nil {
			return err
		}
		if s.mode != "" {
			s.stateMu.Lock()
			s.currentMode = s.mode
			s.stateMu.Unlock()
		}
	}
	return nil
}

type agyACPConfigOption struct {
	ID           string `json:"id"`
	Category     string `json:"category"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	} `json:"options"`
}

func (s *agyACPSession) absorbInitMetadata(
	models *struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ModelID string `json:"modelId"`
			Name    string `json:"name"`
		} `json:"availableModels"`
	},
	configOptions []agyACPConfigOption,
	modes *struct {
		CurrentModeID string `json:"currentModeId"`
	},
) {
	s.stateMu.Lock()
	if s.modelDisplayNames == nil {
		s.modelDisplayNames = make(map[string]string)
	}
	var learnedModels []core.ModelOption
	seenModels := make(map[string]struct{})
	if models != nil {
		if models.CurrentModelID != "" && s.reportedModel == "" {
			s.reportedModel = models.CurrentModelID
		}
		for _, m := range models.AvailableModels {
			id := strings.TrimSpace(m.ModelID)
			if id == "" {
				continue
			}
			name := strings.TrimSpace(m.Name)
			if name != "" {
				s.modelDisplayNames[id] = name
			}
			if _, dup := seenModels[id]; !dup {
				seenModels[id] = struct{}{}
				learnedModels = append(learnedModels, core.ModelOption{Name: id, Desc: name})
			}
		}
	}
	if modes != nil && modes.CurrentModeID != "" && s.currentMode == "" {
		s.currentMode = modes.CurrentModeID
	}
	var learnedLevels []string
	var configModels []core.ModelOption
	for _, opt := range configOptions {
		switch {
		case opt.Category == "model" || opt.ID == "model":
			if opt.CurrentValue != "" {
				s.reportedModel = opt.CurrentValue
			}
			var bases []string
			for _, choice := range opt.Options {
				val := strings.TrimSpace(choice.Value)
				if val != "" {
					bases = append(bases, val)
					name := strings.TrimSpace(choice.Name)
					if name != "" {
						s.modelDisplayNames[val] = name
					}
					configModels = append(configModels, core.ModelOption{Name: val, Desc: name})
				}
			}
			if len(bases) > 0 {
				s.baseModels = bases
			}
		case opt.Category == "thought_level" || opt.ID == "thought_level":
			if opt.CurrentValue != "" {
				s.reportedEffort = opt.CurrentValue
			}
			var levels []string
			for _, choice := range opt.Options {
				if choice.Value != "" {
					levels = append(levels, choice.Value)
				}
			}
			if len(levels) > 0 {
				s.thoughtLevels = levels
				learnedLevels = append([]string(nil), levels...)
			}
		case opt.Category == "mode" || opt.ID == "mode":
			if opt.CurrentValue != "" && s.mode != "yolo" {
				s.currentMode = opt.CurrentValue
			}
		}
	}
	if len(learnedModels) > 0 {
		s.availableModels = learnedModels
	} else if len(configModels) > 0 {
		s.availableModels = configModels
	}
	cb := s.onCapabilities
	s.stateMu.Unlock()
	if cb != nil && len(learnedLevels) > 0 {
		cb(learnedLevels)
	}
}

func (s *agyACPSession) AvailableModels() []core.ModelOption {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return cloneModelOptions(s.availableModels)
}

func (s *agyACPSession) setACPOption(method string, params map[string]any, optional bool) error {
	_, err := s.callACP(method, params)
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var rpcErr *agyACPRPCError
	if optional && errors.As(err, &rpcErr) &&
		(rpcErr.Code == -32601 || rpcErr.Code == -32603 &&
			strings.EqualFold(strings.TrimSpace(rpcErr.Message), "method not supported by this agent")) {
		slog.Warn("antigravity ACP option unsupported, using agent default", "method", method)
		return nil
	}
	return err
}

// ACP agents may echo a numeric request ID as a JSON string.
func agyACPResponseID(raw json.RawMessage) string {
	value := string(raw)
	if len(raw) > 0 && raw[0] == '"' {
		if json.Unmarshal(raw, &value) != nil {
			return ""
		}
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func (s *agyACPSession) writeACP(value any) error {
	if s.shared != nil {
		return s.shared.write(value)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return json.NewEncoder(s.stdin).Encode(value)
}

func (s *agyACPSession) requestACP(method string, params any) (string, map[string]any) {
	s.nextID++
	id := strconv.FormatInt(s.nextID, 10)
	return id, map[string]any{"jsonrpc": "2.0", "id": s.nextID, "method": method, "params": params}
}

func (s *agyACPSession) callACP(method string, params any) (json.RawMessage, error) {
	return s.callACPWithTimeout(method, params, 45*time.Second)
}

func (s *agyACPSession) callACPWithTimeout(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if s.shared != nil {
		ctx := s.ctx
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(s.ctx, timeout)
			defer cancel()
		}
		return s.shared.call(ctx, method, params)
	}
	s.stateMu.Lock()
	id, request := s.requestACP(method, params)
	ch := make(chan agyACPReply, 1)
	s.waiters[id] = ch
	err := s.writeACP(request)
	s.stateMu.Unlock()
	defer func() { s.stateMu.Lock(); delete(s.waiters, id); s.stateMu.Unlock() }()
	if err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case reply := <-ch:
		if reply.err != nil {
			return nil, fmt.Errorf("antigravity ACP %s: %w", method, reply.err)
		}
		return reply.result, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("antigravity ACP %s timed out", method)
	}
}

func (s *agyACPSession) Send(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	return s.sendACPPrompt(prompt, messageID, images, files, false)
}

// SpawnsProcessPerTurn overrides the embedded print-mode session: every
// prompt goes to the one long-lived `agy acp` process.
func (s *agyACPSession) SpawnsProcessPerTurn() bool {
	return false
}

func (s *agyACPSession) SendMidTurn(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	return s.sendACPPrompt(prompt, messageID, images, files, true)
}

func (s *agyACPSession) sendACPPrompt(prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment, midTurn bool) error {
	s.stateMu.Lock()
	if !s.Alive() || !s.ready {
		s.stateMu.Unlock()
		return fmt.Errorf("antigravity ACP session is closed")
	}
	if midTurn && len(s.prompts) == 0 {
		s.stateMu.Unlock()
		return fmt.Errorf("antigravity ACP active turn changed")
	}
	if len(s.prompts) == 0 {
		// A foreground prompt claims the event stream. Cancel idle settlement
		// and drop events the idle wakeup already left on the shared channel:
		// the unsolicited reader may have stopped before this Send, so a
		// debounced result would otherwise be mistaken for the foreground turn.
		s.cancelIdleWakeLocked()
		s.discardBufferedEventsLocked()
		s.cancelPendingPermissionsLocked()
	}
	// /ps uses the normal Send entry point to supplement a live turn.
	midTurn = len(s.prompts) > 0
	if midTurn && (len(s.permissions) > 0 || len(s.elicitations) > 0) {
		s.stateMu.Unlock()
		return fmt.Errorf("antigravity ACP is waiting for a permission or question answer")
	}
	paths := core.SaveFilesToDisk(s.workDir, messageID, files)
	prompt = core.AppendFileRefs(prompt, paths)
	if !midTurn && !s.nativeSystemPrompt && s.createdFresh && s.promptPrefix != "" && s.prefixed.CompareAndSwap(false, true) {
		if strings.TrimSpace(prompt) == "" {
			prompt = s.promptPrefix
		} else {
			prompt = s.promptPrefix + "\n\n" + prompt
		}
	}
	blocks := []any{map[string]any{"type": "text", "text": prompt}}
	for _, img := range images {
		mime := img.MimeType
		if mime == "" {
			mime = "image/png"
		}
		blocks = append(blocks, map[string]any{"type": "image", "mimeType": mime, "data": base64.StdEncoding.EncodeToString(img.Data)})
	}
	promptParams := map[string]any{"sessionId": s.CurrentSessionID(), "prompt": blocks}
	pending := &agyACPPrompt{}
	if midTurn {
		pending.handover = make(chan error, 1)
	}
	handover := pending.handover
	var id string
	if s.shared != nil {
		var err error
		id, err = s.shared.sendPrompt(s, promptParams)
		if err != nil {
			s.stateMu.Unlock()
			return err
		}
		s.prompts[id] = pending
	} else {
		var request map[string]any
		id, request = s.requestACP("session/prompt", promptParams)
		s.prompts[id] = pending
		if err := s.writeACP(request); err != nil {
			delete(s.prompts, id)
			s.stateMu.Unlock()
			return err
		}
	}
	if !midTurn {
		s.turnSequence++
		s.turnSettling = false
		s.turnTerminalPending = false
		s.turnContextUsed = 0
		s.resetACPTurnTimeoutLocked(s.acpTurnTimeout())
	}
	s.stateMu.Unlock()
	if handover != nil {
		select {
		case err := <-handover:
			return err
		case <-s.ctx.Done():
			// Timeout may have delivered the definitive outcome before
			// stopping the process; prefer that result over context cancellation.
			select {
			case err := <-handover:
				return err
			default:
				return s.ctx.Err()
			}
		}
	}
	return nil
}

func (s *agyACPSession) acpTurnTimeout() time.Duration {
	if s.timeout > 0 {
		return s.timeout
	}
	return agyACPDefaultTurnTimeout
}

// Called with stateMu held. Replaces any active timer (including shortening or
// restoring a longer deadline after a handover is confirmed).
func (s *agyACPSession) resetACPTurnTimeoutLocked(timeout time.Duration) {
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	s.armACPTurnTimeout(timeout)
}

// Called with stateMu held. When a preceding prompt already ended the turn and
// this mid-turn prompt is the only remaining entry in s.prompts, qualifying turn
// activity proves agy has handed over execution to it, even though agy keeps its
// session/prompt RPC open until this new turn ends.
func (s *agyACPSession) confirmSoleMidTurnHandoverLocked() {
	if !s.turnTerminalPending || len(s.prompts) != 1 || s.ctx.Err() != nil {
		return
	}
	if s.turnCancelledSeq > 0 && s.turnCancelledSeq >= s.turnSequence {
		return
	}
	for _, p := range s.prompts {
		if p.handover != nil {
			resolveACPPromptHandover(p, nil)
			s.turnSettling = false
			s.resetACPTurnTimeoutLocked(s.acpTurnTimeout())
		}
	}
}

// Called with stateMu held. Tightening a deadline never extends the turn.
func (s *agyACPSession) armACPTurnTimeout(timeout time.Duration) {
	s.setACPTurnDeadline(time.Now().Add(timeout), false)
}

// Called with stateMu held. When no explicit timeout_mins was configured and
// the turn is not settling/cancelling, progress updates slide the idle
// watchdog forward so long-running active turns are not killed mid-work.
func (s *agyACPSession) refreshACPIdleTimeout() {
	if s.timeout > 0 || s.turnSettling || len(s.prompts) == 0 || s.ctx.Err() != nil {
		return
	}
	s.setACPTurnDeadline(time.Now().Add(agyACPDefaultTurnTimeout), true)
}

func (s *agyACPSession) setACPTurnDeadline(deadline time.Time, allowExtend bool) {
	if s.turnTimer != nil {
		if !allowExtend && !deadline.Before(s.turnDeadline) {
			return
		}
		s.turnTimer.Stop()
	}
	s.turnDeadline = deadline
	sequence := s.turnSequence
	s.turnTimer = time.AfterFunc(time.Until(deadline), func() {
		s.stateMu.Lock()
		if sequence != s.turnSequence || s.turnDeadline != deadline || len(s.prompts) == 0 || s.ctx.Err() != nil {
			s.stateMu.Unlock()
			return
		}
		err := errors.New("antigravity ACP prompt timed out before a terminal response")
		// Fence this session: late responses or updates must not contaminate
		// the next turn. Flush buffered text and counters before stopping it.
		s.alive.Store(false)
		for _, pending := range s.prompts {
			resolveACPPromptHandover(pending, err)
		}
		clear(s.prompts)
		s.turnError = err
		s.usageIncomplete = true
		s.finishACPTurn()
		shared := s.shared
		shouldDetach := shared != nil && !s.sharedDetached
		s.sharedDetached = true
		s.sharedBorrowActive = false
		sid := s.CurrentSessionID()
		s.cancel()
		s.stateMu.Unlock()
		if shouldDetach {
			shared.detachSession(s, sid, true)
		}
	})
}

func (s *agyACPSession) emitACP(event core.Event) {
	event.SessionID = s.CurrentSessionID()
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

func (s *agyACPSession) flushACPThought() {
	if s.thought.Len() == 0 {
		return
	}
	if content := strings.TrimRight(s.thought.String(), "\r\n"); strings.TrimSpace(content) != "" {
		s.emitACP(core.Event{Type: core.EventThinking, Content: content})
	}
	s.thought.Reset()
}

func (s *agyACPSession) flushACPText(kind core.EventType) {
	if s.text.Len() == 0 {
		return
	}
	content := s.text.String()
	s.text.Reset()
	if kind == core.EventThinking {
		content = strings.TrimRight(content, "\r\n")
		if strings.TrimSpace(content) == "" {
			return
		}
	}
	s.emitACP(core.Event{Type: kind, Content: content})
}

func (s *agyACPSession) idleFlushDelayValue() time.Duration {
	if s.idleFlushDelay > 0 {
		return s.idleFlushDelay
	}
	return agyACPIdleFlushDelay
}

func (s *agyACPSession) cancelIdleWakeOnContext() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.cancelIdleWakeLocked()
}

func (s *agyACPSession) stopIdleTimerLocked() {
	s.idleTimerGen++
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
}

func (s *agyACPSession) cancelIdleWakeLocked() {
	s.stopIdleTimerLocked()
	s.thought.Reset()
	s.text.Reset()
	s.idleActive = false
	clear(s.idleTools)
	s.idleAnonymousTools = 0
	s.usageIncomplete = false
}

// discardBufferedEventsLocked drops events queued on the shared channel.
// Idle wakeups emit directly to that channel, and without a reader a
// debounced EventResult (with any text flushed alongside it) can sit there
// until the next foreground Send. Callers hold stateMu, so no emitACP can
// interleave with the drain.
func (s *agyACPSession) discardBufferedEventsLocked() {
	for {
		select {
		case _, ok := <-s.events:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

// cancelPendingPermissionsLocked answers permission requests whose events were
// dropped at the foreground handoff. Leaving the agent waiting on one would
// stall the new turn even though its request can no longer reach the user.
func (s *agyACPSession) cancelPendingPermissionsLocked() {
	for key, request := range s.permissions {
		if s.stdin != nil {
			_ = s.writeACP(map[string]any{
				"jsonrpc": "2.0", "id": request.id,
				"result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
			})
		}
		delete(s.permissions, key)
	}
}

func (s *agyACPSession) hasPendingIdleWorkLocked() bool {
	return len(s.idleTools) > 0 || s.idleAnonymousTools > 0 || len(s.permissions) > 0
}

func (s *agyACPSession) noteIdleActivityLocked() {
	s.idleActive = true
	delay := s.idleFlushDelayValue()
	if s.hasPendingIdleWorkLocked() {
		delay = s.timeout
		if delay <= 0 {
			delay = agyACPDefaultTurnTimeout
		}
	}
	s.stopIdleTimerLocked()
	gen := s.idleTimerGen
	s.idleTimer = time.AfterFunc(delay, func() {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		if gen != s.idleTimerGen || s.ctx.Err() != nil || len(s.prompts) != 0 ||
			!s.idleActive {
			return
		}
		s.idleTimer = nil
		if s.hasPendingIdleWorkLocked() {
			s.alive.Store(false)
			s.finishACPIdleWakeLocked(errors.New("antigravity ACP idle wakeup timed out waiting for tool completion"))
			s.cancel()
			return
		}
		s.finishACPIdleWakeLocked(nil)
	})
}

func (s *agyACPSession) finishACPIdleWakeLocked(turnErr error) {
	s.idleTimer = nil
	s.flushACPThought()
	s.flushACPText(core.EventText)
	if turnErr != nil {
		s.emitACP(core.Event{Type: core.EventError, Error: turnErr})
	}
	s.emitACP(core.Event{
		Type: core.EventResult, Done: true,
		Metadata: map[string]any{"agy_usage_incomplete": true},
	})
	s.idleActive = false
	clear(s.idleTools)
	s.idleAnonymousTools = 0
	s.usageIncomplete = false
}

func (s *agyACPSession) acpContextWindow() int {
	if s.ctxWindowOverride > 0 {
		return s.ctxWindowOverride
	}
	if s.reportedContextWindow > 0 {
		return s.reportedContextWindow
	}
	return antigravityContextWindow(s.model, 0)
}

func (s *agyACPSession) readACP(cmd *exec.Cmd, stdout io.ReadCloser) {
	defer s.wg.Done()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		s.dispatchACP(scanner.Bytes())
	}
	err := cmd.Wait()
	if err == nil {
		err = io.EOF
	}
	s.finishACPRead(err)
}

func (s *agyACPSession) readACPClaimed(slot *agyACPStandbySlot, lines <-chan []byte) {
	defer s.wg.Done()
	for line := range lines {
		s.dispatchACP(line)
	}
	s.alive.Store(false)
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	timer := time.NewTimer(agyACPReadEOFWaitGrace)
	exited := false
	var err error
	select {
	case <-slot.exited:
		exited = true
		err = slot.exitError()
	case <-timer.C:
	case <-s.ctx.Done():
		err = s.ctx.Err()
	}
	timer.Stop()
	if !exited {
		slot.terminate()
		if slot.cmd != nil && slot.cmd.Process != nil {
			_ = slot.cmd.Process.Kill()
		}
		<-slot.exited
		if err == nil {
			err = slot.exitError()
		}
	}
	if err == nil {
		err = io.EOF
	}
	s.finishACPRead(err)
}

func (s *agyACPSession) finishACPRead(err error) {
	s.stateMu.Lock()
	s.alive.Store(false)
	for _, ch := range s.waiters {
		ch <- agyACPReply{err: err}
	}
	for _, pending := range s.prompts {
		resolveACPPromptHandover(pending, err)
	}
	if len(s.prompts) > 0 && s.ctx.Err() == nil {
		s.turnError = fmt.Errorf("antigravity ACP stream closed before turn completion: %w", err)
		s.usageIncomplete = true
		clear(s.prompts)
		s.finishACPTurn()
	}
	if len(s.prompts) == 0 {
		if s.idleActive && s.ctx.Err() == nil {
			s.stopIdleTimerLocked()
			s.finishACPIdleWakeLocked(fmt.Errorf("antigravity ACP stream closed during idle wakeup: %w", err))
		} else {
			s.cancelIdleWakeLocked()
		}
	}
	s.stateMu.Unlock()
}

func (s *agyACPSession) handleSharedUpdate(params json.RawMessage) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.ctx.Err() != nil || !s.ready {
		return
	}
	s.refreshACPIdleTimeout()
	s.updateACP(params)
}

func (s *agyACPSession) handleSharedPermission(id json.RawMessage, params json.RawMessage) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.ctx.Err() != nil {
		_ = s.writeACP(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}})
		return
	}
	s.refreshACPIdleTimeout()
	s.permissionACP(id, params)
}

func (s *agyACPSession) handleSharedElicitation(id json.RawMessage, params json.RawMessage) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.ctx.Err() != nil {
		_ = s.writeACP(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"action": "decline"}})
		return
	}
	s.refreshACPIdleTimeout()
	s.elicitationACP(id, params)
}

func (s *agyACPSession) handleSharedPromptReply(id string, result json.RawMessage, rpcErr error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	s.completePromptLocked(id, result, rpcErr)
}

func (s *agyACPSession) handleSharedProcessExit(err error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.alive.Store(false)
	s.sharedDetached = true
	s.sharedBorrowActive = false
	for _, pending := range s.prompts {
		resolveACPPromptHandover(pending, err)
	}
	if len(s.prompts) > 0 && s.ctx.Err() == nil {
		s.turnError = fmt.Errorf("antigravity ACP stream closed before turn completion: %w", err)
		s.usageIncomplete = true
		clear(s.prompts)
		s.finishACPTurn()
	}
	if len(s.prompts) == 0 {
		if s.idleActive && s.ctx.Err() == nil {
			s.stopIdleTimerLocked()
			s.finishACPIdleWakeLocked(fmt.Errorf("antigravity ACP stream closed during idle wakeup: %w", err))
		} else {
			s.cancelIdleWakeLocked()
		}
	}
}

func (s *agyACPSession) dispatchACP(line []byte) {
	var message struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *agyACPRPCError `json:"error"`
	}
	if json.Unmarshal(line, &message) != nil {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	if message.Method != "" {
		if message.Method == "session/update" && s.ready {
			s.refreshACPIdleTimeout()
			s.updateACP(message.Params)
		}
		if message.Method == "session/request_permission" {
			s.refreshACPIdleTimeout()
			s.permissionACP(message.ID, message.Params)
		}
		if message.Method == "elicitation/create" {
			s.refreshACPIdleTimeout()
			s.elicitationACP(message.ID, message.Params)
		}
		if message.Method != "session/request_permission" && message.Method != "elicitation/create" && len(message.ID) > 0 && string(message.ID) != "null" {
			_ = s.writeACP(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": map[string]any{"code": -32601, "message": "Method not supported"}})
		}
		return
	}
	id := agyACPResponseID(message.ID)
	if id == "" {
		return
	}
	var rpcErr error
	if message.Error != nil {
		rpcErr = message.Error
	}
	if ch, ok := s.waiters[id]; ok {
		delete(s.waiters, id)
		ch <- agyACPReply{result: message.Result, err: rpcErr}
		return
	}
	s.completePromptLocked(id, message.Result, rpcErr)
}

func (s *agyACPSession) completePromptLocked(id string, result json.RawMessage, rpcErr error) {
	pending, ok := s.prompts[id]
	if !ok {
		return
	}
	delete(s.prompts, id)
	var response struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			Input      int `json:"inputTokens"`
			Output     int `json:"outputTokens"`
			Cache      int `json:"cachedReadTokens"`
			CacheWrite int `json:"cachedWriteTokens"`
			Thought    int `json:"thoughtTokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(result, &response); rpcErr == nil && (err != nil || response.StopReason == "") {
		rpcErr = fmt.Errorf("antigravity ACP prompt returned no valid stopReason")
	}
	if pending.handover != nil {
		resolveACPPromptHandover(pending, rpcErr)
		if rpcErr != nil {
			// No prior completion can acknowledge this send. A rejected supplement
			// never replaces the original turn's result, regardless of reply order.
			if len(s.prompts) == 0 {
				s.finishACPTurn()
			}
			return
		}
	}
	if rpcErr != nil {
		s.turnError = rpcErr
	}
	if response.Usage != nil {
		u := response.Usage
		s.usage.Add(agyACPTokenUsage{InputTokens: u.Input, OutputTokens: u.Output, CacheReadInputTokens: u.Cache, CacheCreationInputTokens: u.CacheWrite, ReasoningOutputTokens: u.Thought})
		promptID, _ := strconv.ParseInt(id, 10, 64)
		if promptID >= s.contextPrompt {
			s.contextPrompt = promptID
			usedTokens := u.Input + u.Cache + u.CacheWrite
			if s.turnContextUsed > 0 {
				// usage_update reports the authoritative current context window
				// occupancy for the latest step, whereas session/prompt
				// response.Usage sums input/cache tokens across all tool-call
				// iterations in the turn.
				usedTokens = s.turnContextUsed
			}
			s.usageMu.Lock()
			s.lastUsage = &core.ContextUsage{
				UsedTokens:               usedTokens,
				TotalTokens:              u.Input + u.Cache + u.CacheWrite + u.Output,
				InputTokens:              u.Input,
				CachedInputTokens:        u.Cache,
				CacheCreationInputTokens: u.CacheWrite,
				OutputTokens:             u.Output,
				ReasoningOutputTokens:    u.Thought,
				ContextWindow:            s.acpContextWindow(),
			}
			s.usageMu.Unlock()
		}
	} else {
		s.usageIncomplete = true
	}
	// A superseded prompt answers end_turn immediately. Its reply must not
	// finish the engine turn, cancel its permissions, or drain queued input.
	if len(s.prompts) == 0 {
		s.finishACPTurn()
	} else {
		s.turnSettling = true
		s.turnTerminalPending = true
		s.armACPTurnTimeout(agyACPSettlementTimeout)
	}
}

func (s *agyACPSession) finishACPTurn() {
	s.turnTerminalPending = false
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	s.turnSettling = false
	s.flushACPThought()
	var attachments []string
	if s.text.Len() > 0 {
		rawText := s.text.String()
		s.text.Reset()
		var cleanText string
		cleanText, attachments = extractAntigravityAttachments(rawText, s.workDir)
		if cleanText != "" {
			s.emitACP(core.Event{Type: core.EventText, Content: cleanText})
		}
	}
	if s.turnError != nil {
		ev := core.Event{Type: core.EventError, Error: s.turnError}
		if isAgyQuotaExhaustion(s.turnError.Error()) {
			ev.Error = fmt.Errorf("quota exhausted")
			ev.Metadata = map[string]any{"quota_exhausted": true}
		}
		s.emitACP(ev)
	}
	event := core.Event{
		Type:            core.EventResult,
		Done:            true,
		Metadata:        map[string]any{"agy_usage_incomplete": s.usageIncomplete},
		AttachmentPaths: attachments,
	}
	s.usage.Apply(&event)
	s.emitACP(event)
	s.usage = agyACPTokenUsage{}
	s.turnContextUsed = 0
	s.turnError = nil
	s.usageIncomplete = false
	clear(s.permissions)
}

type acpPlanEntry struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

func (s *agyACPSession) updateACP(params json.RawMessage) {
	var notification struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind      string          `json:"sessionUpdate"`
			ID        string          `json:"toolCallId"`
			Name      string          `json:"name"`
			Title     string          `json:"title"`
			Status    string          `json:"status"`
			RawInput  json.RawMessage `json:"rawInput"`
			RawOutput json.RawMessage `json:"rawOutput"`
			Content   json.RawMessage `json:"content"`
			Entries   json.RawMessage `json:"entries"`
			Used      json.RawMessage `json:"used"`
			Size      json.RawMessage `json:"size"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &notification) != nil || notification.SessionID != s.CurrentSessionID() {
		return
	}
	u := notification.Update
	idle := len(s.prompts) == 0
	idleActivity := false
	if idle {
		switch u.Kind {
		case "agent_thought_chunk", "agent_message_chunk", "tool_call", "tool_call_update", "plan":
		case "usage_update":
		default:
			return
		}
	}
	switch u.Kind {
	case "agent_thought_chunk":
		if text, ok := extractACPTextBlock(u.Content); ok {
			if text != "" {
				s.confirmSoleMidTurnHandoverLocked()
			}
			s.thought.WriteString(text)
			idleActivity = idle && text != "" && (strings.TrimSpace(text) != "" || s.idleActive)
		}
	case "agent_message_chunk":
		s.flushACPThought()
		if text, ok := extractACPTextBlock(u.Content); ok {
			if idle {
				// The background reader must own text before a foreground claim
				// cancels it; only the settlement result waits for the debounce.
				s.emitACP(core.Event{Type: core.EventText, Content: text})
				idleActivity = text != ""
			} else {
				if text != "" {
					s.confirmSoleMidTurnHandoverLocked()
				}
				s.text.WriteString(text)
			}
		}
	case "tool_call":
		s.confirmSoleMidTurnHandoverLocked()
		s.flushACPThought()
		s.flushACPText(core.EventThinking)
		toolName := firstNonEmptyACP(u.Name, u.Title)
		if toolName == "invoke_subagent" || toolName == "manage_subagents" || toolName == "swarm" {
			s.usageIncomplete = true
		}
		toolInput, rawInputMap := formatACPToolInput(u.RawInput)
		s.emitACP(core.Event{
			Type:         core.EventToolUse,
			ToolName:     toolName,
			ToolInput:    toolInput,
			ToolInputRaw: rawInputMap,
		})
		if idle {
			if u.ID == "" {
				s.idleAnonymousTools++
			} else {
				if s.idleTools == nil {
					s.idleTools = make(map[string]struct{})
				}
				s.idleTools[u.ID] = struct{}{}
			}
		}
		idleActivity = idle
	case "tool_call_update":
		if u.Status != "completed" && u.Status != "failed" {
			if idle {
				if !s.idleActive {
					return
				}
				s.noteIdleActivityLocked()
			}
			return
		}
		s.flushACPThought()
		// ACP rawOutput can be any JSON value, not just an object.
		outputFields := decodeACPObject(u.RawOutput)
		exitCode := extractACPExitCode(outputFields)
		success := u.Status == "completed" && (exitCode == nil || *exitCode == 0)
		s.emitACP(core.Event{
			Type:         core.EventToolResult,
			ToolName:     firstNonEmptyACP(u.Name, u.Title),
			ToolStatus:   u.Status,
			ToolResult:   extractACPToolResult(u.Content, u.RawOutput, outputFields),
			ToolExitCode: exitCode,
			ToolSuccess:  &success,
		})
		if idle {
			if u.ID == "" {
				if s.idleAnonymousTools > 0 {
					s.idleAnonymousTools--
				}
			} else {
				delete(s.idleTools, u.ID)
			}
		}
		idleActivity = idle
	case "plan":
		var entries []acpPlanEntry
		if json.Unmarshal(u.Entries, &entries) == nil {
			if formatted := formatACPPlan(entries); formatted != "" {
				s.confirmSoleMidTurnHandoverLocked()
				s.flushACPThought()
				s.emitACP(core.Event{Type: core.EventThinking, Content: formatted})
				idleActivity = idle
			}
		}
	case "usage_update":
		size, hasSize := parseACPInt(u.Size)
		if hasSize && size > 0 {
			s.reportedContextWindow = size
		}
		used, hasUsed := parseACPInt(u.Used)
		if hasUsed && used > 0 && len(s.prompts) > 0 {
			s.turnContextUsed = used
		}
		ctxWin := s.acpContextWindow()
		s.usageMu.Lock()
		if hasUsed && used > 0 {
			if s.lastUsage == nil {
				s.lastUsage = &core.ContextUsage{
					UsedTokens:    used,
					TotalTokens:   used,
					ContextWindow: ctxWin,
				}
			} else {
				updated := *s.lastUsage
				updated.UsedTokens = used
				if used > updated.TotalTokens {
					updated.TotalTokens = used
				}
				updated.ContextWindow = ctxWin
				s.lastUsage = &updated
			}
		} else if hasSize && size > 0 && s.lastUsage != nil {
			updated := *s.lastUsage
			updated.ContextWindow = ctxWin
			s.lastUsage = &updated
		}
		s.usageMu.Unlock()
	}
	if idleActivity {
		s.noteIdleActivityLocked()
	}
}

func (s *agyACPSession) permissionACP(id json.RawMessage, params json.RawMessage) {
	var request struct {
		SessionID string `json:"sessionId"`
		Tool      struct {
			Name     string          `json:"name"`
			Title    string          `json:"title"`
			RawInput json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &request) != nil || request.SessionID != s.CurrentSessionID() {
		_ = s.writeACP(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}})
		return
	}
	toolName := firstNonEmptyACP(request.Tool.Name, request.Tool.Title)
	s.confirmSoleMidTurnHandoverLocked()
	if s.isToolAllowed(toolName) {
		outcome := map[string]any{"outcome": "cancelled"}
		for _, option := range request.Options {
			if option.Kind == "allow_once" || option.Kind == "allow_always" {
				outcome = map[string]any{"outcome": "selected", "optionId": option.ID}
				break
			}
		}
		_ = s.writeACP(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"outcome": outcome}})
		return
	}
	s.flushACPThought()
	s.flushACPText(core.EventThinking)
	key := string(id)
	s.permissions[key] = agyACPPermission{id: id, options: request.Options}
	toolInput, rawInputMap := formatACPToolInput(request.Tool.RawInput)
	s.emitACP(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    key,
		ToolName:     toolName,
		ToolInput:    toolInput,
		ToolInputRaw: rawInputMap,
	})
	if len(s.prompts) == 0 && s.ready {
		s.noteIdleActivityLocked()
	}
}

func (s *agyACPSession) isToolAllowed(toolName string) bool {
	if toolName == "" || len(s.allowedTools) == 0 {
		return false
	}
	for _, allowed := range s.allowedTools {
		if strings.EqualFold(strings.TrimSpace(allowed), toolName) {
			return true
		}
	}
	return false
}

func (s *agyACPSession) elicitationACP(id json.RawMessage, params json.RawMessage) {
	st, questions, err := parseAgyElicitationParams(params)
	if err != nil {
		slog.Warn("antigravity ACP: elicitation/create rejected", "error", err)
		_ = s.writeACP(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"action": "decline"}})
		return
	}
	st.RPCID = id
	s.flushACPThought()
	s.flushACPText(core.EventThinking)
	key := string(id)
	if s.elicitations == nil {
		s.elicitations = make(map[string]*agyElicitationState)
	}
	s.elicitations[key] = st
	s.emitACP(core.Event{
		Type:      core.EventPermissionRequest,
		RequestID: key,
		ToolName:  "AskUserQuestion",
		Questions: questions,
	})
}

var acpToolInputKeys = []string{
	"CommandLine",
	"command",
	"Path",
	"path",
	"TargetFile",
	"file_path",
	"Query",
	"query",
	"Pattern",
	"pattern",
	"SearchPath",
	"SearchDirectory",
	"DirectoryPath",
	"AbsolutePath",
	"Url",
	"url",
}

func firstNonEmptyACP(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func decodeACPObject(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	return obj
}

func parseACPInt(raw json.RawMessage) (int, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	var n float64
	if err := json.Unmarshal([]byte(trimmed), &n); err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return int(n), true
}

func extractACPTextBlock(raw json.RawMessage) (string, bool) {
	var block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &block) == nil && block.Type == "text" {
		return block.Text, true
	}
	return "", false
}

func formatACPToolInput(raw json.RawMessage) (string, map[string]any) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil
	}
	if obj := decodeACPObject(raw); obj != nil {
		return formatACPToolInputMap(obj), obj
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), nil
	}
	if trimmed == "{}" || trimmed == "[]" {
		return "", nil
	}
	return trimmed, nil
}

func formatACPToolInputMap(input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	var queryVal, pathVal string
	for _, k := range []string{"Query", "query", "Pattern", "pattern"} {
		if val, ok := input[k].(string); ok && strings.TrimSpace(val) != "" {
			queryVal = val
			break
		}
	}
	for _, k := range []string{"SearchPath", "SearchDirectory", "DirectoryPath"} {
		if val, ok := input[k].(string); ok && strings.TrimSpace(val) != "" {
			pathVal = val
			break
		}
	}
	if queryVal != "" && pathVal != "" {
		return queryVal + " @ " + pathVal
	}
	for _, key := range acpToolInputKeys {
		if val, ok := input[key].(string); ok && strings.TrimSpace(val) != "" {
			return val
		}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return string(raw)
}

func extractACPToolContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	type contentItem struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	extractItem := func(item contentItem) string {
		if item.Type == "text" && item.Text != "" {
			return item.Text
		}
		if item.Type == "content" && len(item.Content) > 0 {
			if text, ok := extractACPTextBlock(item.Content); ok {
				return text
			}
		}
		return ""
	}
	var items []contentItem
	if json.Unmarshal(raw, &items) == nil {
		var parts []string
		for _, item := range items {
			if text := extractItem(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	var single contentItem
	if json.Unmarshal(raw, &single) == nil {
		if text := extractItem(single); text != "" {
			return text
		}
	}
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return plain
	}
	return ""
}

func extractACPToolResult(content, rawOutput json.RawMessage, outputFields map[string]any) string {
	if text := extractACPToolContentText(content); text != "" {
		return text
	}
	if len(outputFields) == 0 {
		var plain string
		_ = json.Unmarshal(rawOutput, &plain)
		return plain
	}
	var parts []string
	for _, key := range []string{"output", "stdout", "stderr", "error", "message", "result"} {
		if val, ok := outputFields[key].(string); ok && val != "" {
			parts = append(parts, val)
		}
	}
	return strings.Join(parts, "\n")
}

func extractACPExitCode(rawOutput map[string]any) *int {
	for _, key := range []string{"exit_code", "exitCode"} {
		val, ok := rawOutput[key]
		if !ok || val == nil {
			continue
		}
		switch n := val.(type) {
		case float64:
			code := int(n)
			return &code
		case int:
			code := n
			return &code
		case int64:
			code := int(n)
			return &code
		}
	}
	return nil
}

func formatACPPlan(entries []acpPlanEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var lines []string
	for _, entry := range entries {
		content := strings.TrimSpace(entry.Content)
		if content == "" {
			continue
		}
		status := strings.TrimSpace(entry.Status)
		if status != "" {
			lines = append(lines, "["+status+"] "+content)
		} else {
			lines = append(lines, content)
		}
	}
	return strings.Join(lines, "\n")
}

func (s *agyACPSession) RespondPermission(id string, result core.PermissionResult) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if elicit, ok := s.elicitations[id]; ok {
		resp := buildAgyElicitationResult(elicit, result)
		if err := s.writeACP(map[string]any{"jsonrpc": "2.0", "id": elicit.RPCID, "result": resp}); err != nil {
			return err
		}
		delete(s.elicitations, id)
		return nil
	}
	request, ok := s.permissions[id]
	if !ok {
		return fmt.Errorf("antigravity ACP unknown permission %q", id)
	}
	kind := "reject_once"
	if result.Behavior == "allow" {
		kind = "allow_once"
	}
	outcome := map[string]any{"outcome": "cancelled"}
	for _, option := range request.options {
		if option.Kind == kind {
			outcome = map[string]any{"outcome": "selected", "optionId": option.ID}
			break
		}
	}
	if err := s.writeACP(map[string]any{"jsonrpc": "2.0", "id": request.id, "result": map[string]any{"outcome": outcome}}); err != nil {
		return err
	}
	delete(s.permissions, id)
	if len(s.prompts) == 0 && s.idleActive {
		s.noteIdleActivityLocked()
	}
	return nil
}

// SteerUserInput implements core.UserInputSteerer by delivering mid-turn
// user input via SendMidTurn when a turn is already active. When idle it
// returns (false, nil) so the engine uses the ordinary Send path.
func (s *agyACPSession) SteerUserInput(prompt string) (bool, error) {
	if !s.Alive() {
		return false, fmt.Errorf("antigravity ACP session is closed")
	}
	s.stateMu.Lock()
	active := len(s.prompts) > 0
	s.stateMu.Unlock()
	if !active {
		return false, nil
	}
	if err := s.SendMidTurn(prompt, "", nil, nil); err != nil {
		return false, err
	}
	return true, nil
}

// SetLiveModel switches the running ACP session's model (and implied effort
// when a combined ID like "gemini-4-neon-high" is provided).
func (s *agyACPSession) SetLiveModel(model string) bool {
	if !s.Alive() {
		return false
	}
	sid := s.CurrentSessionID()
	if sid == "" {
		return false
	}
	target := strings.TrimSpace(model)
	if target == "" {
		return false
	}
	s.stateMu.Lock()
	baseModels := append([]string(nil), s.baseModels...)
	s.stateMu.Unlock()

	if base, implied := splitAntigravityModelEffort(target, baseModels); base != "" && len(baseModels) > 0 {
		if _, err := s.callACP("session/set_config_option", map[string]any{
			"sessionId": sid,
			"configId":  "model",
			"value":     base,
		}); err != nil {
			slog.Warn("antigravity ACP: live set model config_option failed", "error", err)
			return false
		}
		s.stateMu.Lock()
		s.reportedModel = base
		s.stateMu.Unlock()
		if implied != "" {
			s.SetLiveReasoningEffort(implied)
		}
		return true
	}

	if _, err := s.callACP("session/set_model", map[string]any{
		"sessionId": sid,
		"modelId":   target,
	}); err != nil {
		slog.Warn("antigravity ACP: live session/set_model failed", "error", err)
		return false
	}
	s.stateMu.Lock()
	s.reportedModel = target
	s.stateMu.Unlock()
	return true
}

// SetLiveMode implements core.LiveModeSwitcher for ACP-native permission modes
// (default, accept-edits, plan). Entering or leaving yolo returns false so the
// engine restarts the process with/without --dangerously-skip-permissions.
func (s *agyACPSession) SetLiveMode(mode string) bool {
	if !s.Alive() {
		return false
	}
	sid := s.CurrentSessionID()
	if sid == "" {
		return false
	}
	target := normalizeMode(mode)
	s.stateMu.Lock()
	prev := s.currentMode
	s.stateMu.Unlock()
	if target == "yolo" || prev == "yolo" {
		return false
	}
	if _, err := s.callACP("session/set_mode", map[string]any{
		"sessionId": sid,
		"modeId":    target,
	}); err != nil {
		slog.Warn("antigravity ACP: live session/set_mode failed", "mode", target, "error", err)
		return false
	}
	s.stateMu.Lock()
	s.currentMode = target
	s.stateMu.Unlock()
	return true
}

// SetLiveReasoningEffort implements core.LiveReasoningSwitcher via
// session/set_config_option for thought_level.
func (s *agyACPSession) SetLiveReasoningEffort(effort string) bool {
	if !s.Alive() {
		return false
	}
	sid := s.CurrentSessionID()
	if sid == "" {
		return false
	}
	trimmed := strings.TrimSpace(effort)
	if trimmed == "" {
		return false
	}
	if _, err := s.callACP("session/set_config_option", map[string]any{
		"sessionId": sid,
		"configId":  "thought_level",
		"value":     trimmed,
	}); err != nil {
		slog.Warn("antigravity ACP: live thought_level failed", "effort", trimmed, "error", err)
		return false
	}
	s.stateMu.Lock()
	s.reportedEffort = trimmed
	s.stateMu.Unlock()
	return true
}

func (s *agyACPSession) GetModel() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.reportedModel != "" {
		return s.reportedModel
	}
	return s.model
}

func (s *agyACPSession) GetModelDisplayName() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	model := s.reportedModel
	if model == "" {
		model = s.model
	}
	if name := s.modelDisplayNames[model]; name != "" {
		return name
	}
	return model
}

func (s *agyACPSession) GetReasoningEffort() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.reportedEffort != "" {
		return s.reportedEffort
	}
	return s.effort
}

func (s *agyACPSession) CurrentMode() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.currentMode != "" {
		return s.currentMode
	}
	return s.mode
}

func (s *agyACPSession) CancelTurn() error {
	s.stateMu.Lock()
	if len(s.prompts) > 0 && s.ctx.Err() == nil {
		s.turnSettling = true
		s.turnCancelledSeq = s.turnSequence
		s.armACPTurnTimeout(agyACPSettlementTimeout)
	}
	s.stateMu.Unlock()
	return s.writeACP(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": s.CurrentSessionID()}})
}

func (s *agyACPSession) Close() error {
	var cleanClose, supportsClose, isShared bool
	var sessionID string
	// Never block on stateMu before s.cancel(): readACP may hold stateMu while
	// blocked in emitACP into an undrained event buffer.
	if s.stateMu.TryLock() {
		isShared = s.shared != nil
		cleanClose = s.ready && len(s.prompts) == 0 && s.ctx.Err() == nil && s.alive.Load() && s.turnError == nil
		sessionID = s.CurrentSessionID()
		supportsClose = s.supportsClose
		s.stateMu.Unlock()
		cleanClose = cleanClose && sessionID != ""
	}
	if !isShared && cleanClose && supportsClose {
		_, _ = s.callACPWithTimeout("session/close", map[string]any{"sessionId": sessionID}, 200*time.Millisecond)
	}

	// Unblock a reader emitting into a full event buffer before taking its
	// state lock; the engine may have stopped consuming events already.
	s.alive.Store(false)
	if s.idleContextStop != nil {
		s.idleContextStop()
	}
	s.cancel()
	if s.procCancel != nil {
		s.procCancel()
	}
	s.stateMu.Lock()
	s.turnTerminalPending = false
	s.turnSettling = false
	if s.turnTimer != nil {
		s.turnTimer.Stop()
		s.turnTimer = nil
	}
	s.turnDeadline = time.Time{}
	s.cancelIdleWakeLocked()
	shared := s.shared
	shouldDetach := shared != nil && !s.sharedDetached
	s.sharedDetached = true
	borrowOnly := s.sharedBorrowActive
	s.sharedBorrowActive = false
	hadActivePrompts := len(s.prompts) > 0
	clear(s.prompts)
	cmd := s.cmd
	s.stateMu.Unlock()

	s.stopSharedInbox()
	if shouldDetach {
		if borrowOnly {
			shared.releaseBorrow()
		} else {
			shared.detachSession(s, s.CurrentSessionID(), hadActivePrompts)
		}
		return s.antigravitySession.Close()
	}
	if shared != nil {
		return s.antigravitySession.Close()
	}
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	if s.standby == nil {
		_ = forceKillCmd(cmd)
	}
	closeErr := s.antigravitySession.Close()
	if closeErr == nil && cleanClose && s.standby != nil && s.standbySpec.Key != "" {
		s.standby.scheduleWarm(s.standbySpec)
	}
	return closeErr
}

func acpSupportsSystemPromptAppend(initReply json.RawMessage) bool {
	if len(initReply) == 0 {
		return false
	}
	var init struct {
		AgentCapabilities struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append bool `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(initReply, &init); err != nil {
		return false
	}
	return init.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append
}

// These are disjoint ACP per-prompt counters, not cumulative session totals.
type agyACPTokenUsage struct {
	InputTokens, OutputTokens, CacheReadInputTokens, CacheCreationInputTokens, ReasoningOutputTokens int
}

func (u *agyACPTokenUsage) Add(v agyACPTokenUsage) {
	u.InputTokens += v.InputTokens
	u.OutputTokens += v.OutputTokens
	u.CacheReadInputTokens += v.CacheReadInputTokens
	u.CacheCreationInputTokens += v.CacheCreationInputTokens
	u.ReasoningOutputTokens += v.ReasoningOutputTokens
}
func (u agyACPTokenUsage) Apply(e *core.Event) {
	e.InputTokens = u.InputTokens
	e.OutputTokens = u.OutputTokens
	e.CacheReadInputTokens = u.CacheReadInputTokens
	e.CacheCreationInputTokens = u.CacheCreationInputTokens
}
func (s *agyACPSession) GetContextUsage() *core.ContextUsage {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	if s.lastUsage == nil {
		return nil
	}
	usage := *s.lastUsage
	return &usage
}
func (s *agyACPSession) GetUsageSource() string {
	if s.GetContextUsage() == nil {
		return ""
	}
	return "event"
}

func antigravityContextWindow(model string, override int) int {
	if override > 0 {
		return override
	}
	lower := strings.ToLower(strings.TrimSpace(model))
	if lower == "" {
		return 1_000_000
	}
	if strings.Contains(lower, "[2m]") {
		return 2_000_000
	}
	if strings.Contains(lower, "[1m]") {
		return 1_000_000
	}
	if strings.Contains(lower, "gemini-1.5-pro") {
		return 2_000_000
	}
	if strings.Contains(lower, "gemini-2.5-pro") || strings.Contains(lower, "gemini-2.5") {
		return 1_048_576
	}
	if strings.Contains(lower, "gemini") {
		return 1_000_000
	}
	if strings.Contains(lower, "claude") {
		return 200_000
	}
	if strings.Contains(lower, "o1") || strings.Contains(lower, "o3") {
		return 200_000
	}
	if strings.Contains(lower, "gpt-4") {
		return 128_000
	}
	return 1_000_000
}
