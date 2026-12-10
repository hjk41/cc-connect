package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

var (
	agyACPListTimeout       = 15 * time.Second
	agyACPHistoryTimeout    = 15 * time.Second
	agyACPHistoryLoadGrace  = 300 * time.Millisecond
	agyACPSessionCloseGrace = 2 * time.Second
)

// agyACPProcessSpec describes the process-level launch configuration for a
// shared `agy acp` server. Multiple cc-connect sessions and admin queries
// sharing the same binary, flags, and non-session environment reuse one
// resident process so two language servers never race on the same
// --app-data-dir SQLite store.
type agyACPProcessSpec struct {
	command   string
	extraArgs []string
	mode      string
	workDir   string
	// env is passed to the spawned process (with per-session keys stripped).
	env []string
	// keyEnv, when hasKeyEnv is true, identifies the profile/config environment
	// used for pool keying (configEnv + providerEnv, excluding transient engine
	// sessionEnv like PATH/CC_DATA_DIR/CC_PROJECT so admin calls before
	// SetSessionEnv still match the live shared process).
	keyEnv    []string
	hasKeyEnv bool
}

func (s agyACPProcessSpec) processArgs() []string {
	args := append(append([]string{}, s.extraArgs...), "acp")
	switch s.mode {
	case "yolo":
		args = append(args, "--dangerously-skip-permissions")
	case "plan":
		args = append(args, "--sandbox")
	}
	return args
}

func resolveAgyCommandKey(command string) string {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return ""
	}
	if resolved, err := exec.LookPath(trimmed); err == nil && resolved != "" {
		if abs, err := filepath.Abs(resolved); err == nil {
			return abs
		}
		return resolved
	}
	return trimmed
}

// isPerSessionEnvKey identifies environment variables injected per chat
// session that must NOT be baked into a multi-session shared agy process.
func isPerSessionEnvKey(key string) bool {
	return strings.EqualFold(key, "CC_SESSION_KEY") || strings.EqualFold(key, "CC_SESSION")
}

// stripPerSessionEnv removes per-session routing keys (CC_SESSION_KEY /
// CC_SESSION) so a shared agy process cannot leak chat A's session key into
// chat B's shell commands.
func stripPerSessionEnv(env []string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && isPerSessionEnvKey(k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// extractSessionEnvValues reads CC_PROJECT and CC_SESSION_KEY / CC_SESSION
// from a session's env slice before they are stripped from the shared process.
func extractSessionEnvValues(env []string) (ccProject, ccSessionKey string) {
	var fallbackSession string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case strings.EqualFold(k, "CC_PROJECT"):
			ccProject = strings.TrimSpace(v)
		case strings.EqualFold(k, "CC_SESSION_KEY"):
			ccSessionKey = strings.TrimSpace(v)
		case strings.EqualFold(k, "CC_SESSION"):
			fallbackSession = strings.TrimSpace(v)
		}
	}
	if ccSessionKey == "" {
		ccSessionKey = fallbackSession
	}
	return ccProject, ccSessionKey
}

func canonicalSharedEnv(env []string) []string {
	filtered := stripPerSessionEnv(env)
	if len(filtered) == 0 {
		return nil
	}
	// Deduplicate preserving last override for identical keys, then sort for a
	// deterministic pool key.
	byKey := make(map[string]string, len(filtered))
	for _, kv := range filtered {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		byKey[k] = kv
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	return out
}

func (s agyACPProcessSpec) keys() (processKey, profileKey string) {
	resolvedCmd := resolveAgyCommandKey(s.command)
	keySource := s.env
	if s.hasKeyEnv {
		keySource = s.keyEnv
	}
	sharedEnv := canonicalSharedEnv(keySource)
	procBlob, _ := json.Marshal(struct {
		Cmd  string   `json:"cmd"`
		Args []string `json:"args"`
		Env  []string `json:"env"`
	}{
		Cmd:  resolvedCmd,
		Args: s.processArgs(),
		Env:  sharedEnv,
	})
	profBlob, _ := json.Marshal(struct {
		Cmd   string   `json:"cmd"`
		Extra []string `json:"extra"`
		Env   []string `json:"env"`
	}{
		Cmd:   resolvedCmd,
		Extra: s.extraArgs,
		Env:   sharedEnv,
	})
	return string(procBlob), string(profBlob)
}

type agyACPProcessStart struct {
	done chan struct{}
	proc *agyACPProcess
	err  error
}

type agyCachedModelsEntry struct {
	models    []core.ModelOption
	updatedAt time.Time
}

type agyACPProcessPool struct {
	mu       sync.Mutex
	procs    map[string]*agyACPProcess
	starting map[string]*agyACPProcessStart
	models   map[string]agyCachedModelsEntry
}

func newAgyACPProcessPool() *agyACPProcessPool {
	return &agyACPProcessPool{
		procs:    make(map[string]*agyACPProcess),
		starting: make(map[string]*agyACPProcessStart),
		models:   make(map[string]agyCachedModelsEntry),
	}
}

func (p *agyACPProcessPool) recordModels(profileKey string, models []core.ModelOption) {
	if p == nil || profileKey == "" || len(models) == 0 {
		return
	}
	p.mu.Lock()
	if p.models == nil {
		p.models = make(map[string]agyCachedModelsEntry)
	}
	p.models[profileKey] = agyCachedModelsEntry{
		models:    cloneModelOptions(models),
		updatedAt: time.Now(),
	}
	p.mu.Unlock()
}

func (p *agyACPProcessPool) cachedModels(profileKey string, requireFresh bool) ([]core.ModelOption, bool) {
	if p == nil || profileKey == "" {
		return nil, false
	}
	p.mu.Lock()
	entry, ok := p.models[profileKey]
	p.mu.Unlock()
	if !ok || len(entry.models) == 0 {
		return nil, false
	}
	if requireFresh && time.Since(entry.updatedAt) >= modelsCacheTTL {
		return nil, false
	}
	return cloneModelOptions(entry.models), true
}

func (p *agyACPProcessPool) invalidateModels(profileKey string) {
	if p == nil || profileKey == "" {
		return
	}
	p.mu.Lock()
	if entry, ok := p.models[profileKey]; ok {
		entry.updatedAt = time.Time{}
		p.models[profileKey] = entry
	}
	p.mu.Unlock()
}

var defaultAgyACPPool = newAgyACPProcessPool()

// acquire returns a live, initialized shared agyACPProcess with an active
// borrow held on behalf of the caller. Callers MUST either transition that
// borrow into a session via attachSession() or call releaseBorrow().
func (p *agyACPProcessPool) acquire(ctx context.Context, spec agyACPProcessSpec) (*agyACPProcess, error) {
	procKey, profKey := spec.keys()
	for {
		p.mu.Lock()
		if existing := p.procs[procKey]; existing != nil {
			if existing.tryBorrow() {
				p.mu.Unlock()
				return existing, nil
			}
			delete(p.procs, procKey)
		}
		if st := p.starting[procKey]; st != nil {
			p.mu.Unlock()
			select {
			case <-st.done:
				if st.err != nil {
					return nil, st.err
				}
				// Loop to borrow the started process (or retry if it already exited).
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		st := &agyACPProcessStart{done: make(chan struct{})}
		p.starting[procKey] = st
		p.mu.Unlock()

		proc, err := startSharedAgyACPProcess(ctx, p, procKey, profKey, spec)

		p.mu.Lock()
		delete(p.starting, procKey)
		if err == nil {
			// Hold initial borrow before publishing so no concurrent closer can
			// tear down the process before the caller attaches its session.
			proc.mu.Lock()
			proc.borrows++
			proc.mu.Unlock()
			p.procs[procKey] = proc
			st.proc = proc
		} else {
			st.err = err
		}
		close(st.done)
		p.mu.Unlock()

		if err != nil {
			return nil, err
		}
		return proc, nil
	}
}

// acquireForAdmin prefers borrowing any already-running process for the same
// profileKey (regardless of mode flag) so admin probes like session/list or
// session/load never spawn a competing `agy acp` process against an active
// session. If no process is running yet, it falls back to acquire(ctx, spec).
func (p *agyACPProcessPool) acquireForAdmin(ctx context.Context, spec agyACPProcessSpec) (*agyACPProcess, error) {
	_, profKey := spec.keys()
	p.mu.Lock()
	for k, existing := range p.procs {
		if existing.profileKey != profKey {
			continue
		}
		if existing.tryBorrow() {
			p.mu.Unlock()
			return existing, nil
		}
		delete(p.procs, k)
	}
	p.mu.Unlock()
	return p.acquire(ctx, spec)
}

func (p *agyACPProcessPool) remove(proc *agyACPProcess) {
	p.mu.Lock()
	if p.procs[proc.key] == proc {
		delete(p.procs, proc.key)
	}
	p.mu.Unlock()
}

type agyACPProcess struct {
	key        string
	profileKey string
	pool       *agyACPProcessPool

	ctx    context.Context
	cancel context.CancelFunc
	cmd    *exec.Cmd
	stdin  io.WriteCloser

	writeMu sync.Mutex
	mu      sync.Mutex

	nextID            int64
	dead              bool
	deadErr           error
	closing           bool
	initReply         json.RawMessage
	supportsSysPrompt bool
	supportsClose     bool
	supportsList      bool
	supportsLoad      bool

	sessions       map[*agyACPSession]struct{}
	sessionsByID   map[string]*agyACPSession
	waiters        map[string]chan agyACPReply
	promptOwners   map[string]*agyACPSession
	notifListeners map[uint64]func(method string, params json.RawMessage)
	nextNotifID    uint64
	replaying      map[string]int
	borrows        int

	closeOnce sync.Once
	wg        sync.WaitGroup
}

func startSharedAgyACPProcess(ctx context.Context, pool *agyACPProcessPool, procKey, profKey string, spec agyACPProcessSpec) (*agyACPProcess, error) {
	absDir, err := filepath.Abs(spec.workDir)
	if err != nil {
		return nil, err
	}
	procCtx, cancel := context.WithCancel(context.Background())
	args := spec.processArgs()
	cmd := exec.CommandContext(procCtx, spec.command, args...)
	cmd.Dir = absDir
	// Strip per-session keys from both os.Environ() and spec.env so a shared
	// process never leaks one chat's CC_SESSION_KEY into another chat.
	baseEnv := stripPerSessionEnv(os.Environ())
	extraEnv := stripPerSessionEnv(spec.env)
	cmd.Env = core.MergeEnv(baseEnv, extraEnv)
	prepareCmdForKill(cmd)
	cmd.Cancel = func() error { return forceKillCmd(cmd) }
	cmd.WaitDelay = time.Second

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cancel()
		return nil, fmt.Errorf("antigravity ACP start: %w", err)
	}

	proc := &agyACPProcess{
		key:            procKey,
		profileKey:     profKey,
		pool:           pool,
		ctx:            procCtx,
		cancel:         cancel,
		cmd:            cmd,
		stdin:          stdin,
		sessions:       make(map[*agyACPSession]struct{}),
		sessionsByID:   make(map[string]*agyACPSession),
		waiters:        make(map[string]chan agyACPReply),
		promptOwners:   make(map[string]*agyACPSession),
		notifListeners: make(map[uint64]func(method string, params json.RawMessage)),
		replaying:      make(map[string]int),
	}
	proc.wg.Add(1)
	go proc.readLoop(stdout)

	initReply, err := proc.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"elicitation": map[string]any{
				"form": map[string]any{},
			},
		},
		"clientInfo": map[string]any{"name": "cc-connect", "version": "1"},
	})
	if err != nil {
		proc.shutdown()
		return nil, err
	}

	proc.mu.Lock()
	proc.initReply = initReply
	proc.supportsSysPrompt = acpSupportsSystemPromptAppend(initReply)
	proc.supportsClose, proc.supportsList, proc.supportsLoad = parseAgyACPInitCapabilities(initReply)
	proc.mu.Unlock()

	slog.Info("antigravity: started shared ACP server process",
		"pid", cmd.Process.Pid,
		"cmd", spec.command,
		"mode", spec.mode,
		"supports_close", proc.supportsClose,
		"supports_list", proc.supportsList,
		"supports_load", proc.supportsLoad,
	)
	return proc, nil
}

func parseAgyACPInitCapabilities(initReply json.RawMessage) (supportsClose, supportsList, supportsLoad bool) {
	if len(initReply) == 0 {
		return false, false, false
	}
	var init struct {
		AgentCapabilities struct {
			LoadSession         bool `json:"loadSession"`
			LoadSessionSnake    bool `json:"load_session"`
			SessionCapabilities struct {
				Close json.RawMessage `json:"close"`
				List  json.RawMessage `json:"list"`
				Load  json.RawMessage `json:"load"`
			} `json:"sessionCapabilities"`
			SessionCapabilitiesSnake struct {
				Close json.RawMessage `json:"close"`
				List  json.RawMessage `json:"list"`
				Load  json.RawMessage `json:"load"`
			} `json:"session_capabilities"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(initReply, &init); err != nil {
		return false, false, false
	}
	hasObj := func(raw json.RawMessage) bool {
		t := strings.TrimSpace(string(raw))
		return t != "" && t != "null" && t != "false"
	}
	sc := init.AgentCapabilities.SessionCapabilities
	scs := init.AgentCapabilities.SessionCapabilitiesSnake
	supportsClose = hasObj(sc.Close) || hasObj(scs.Close)
	supportsList = hasObj(sc.List) || hasObj(scs.List)
	supportsLoad = init.AgentCapabilities.LoadSession || init.AgentCapabilities.LoadSessionSnake || hasObj(sc.Load) || hasObj(scs.Load)
	return supportsClose, supportsList, supportsLoad
}

func (p *agyACPProcess) tryBorrow() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dead || p.closing {
		return false
	}
	p.borrows++
	return true
}

func (p *agyACPProcess) releaseBorrow() {
	shouldShutdown := false
	p.mu.Lock()
	if p.borrows > 0 {
		p.borrows--
	}
	if len(p.sessions) == 0 && p.borrows == 0 && !p.closing {
		p.closing = true
		shouldShutdown = true
	}
	p.mu.Unlock()
	if shouldShutdown {
		if p.pool != nil {
			p.pool.remove(p)
		}
		p.shutdown()
	}
}

// attachSession converts the caller's initial borrow into a registered session
// attachment on this shared process.
func (p *agyACPProcess) attachSession(s *agyACPSession, sessionID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dead || p.closing {
		if p.borrows > 0 {
			p.borrows--
		}
		if p.deadErr != nil {
			return p.deadErr
		}
		return errors.New("antigravity shared ACP process closed")
	}
	if p.borrows > 0 {
		p.borrows--
	}
	p.sessions[s] = struct{}{}
	if sessionID != "" {
		p.sessionsByID[sessionID] = s
	}
	return nil
}

// detachSession removes s from the shared process. If other sessions or admin
// borrows are still active, it optionally cancels any in-flight turn and sends
// session/close for s without disturbing the shared process. When the last
// reference leaves, it shuts down the shared process immediately.
func (p *agyACPProcess) detachSession(s *agyACPSession, sessionID string, cancelTurn bool) {
	p.mu.Lock()
	_, attached := p.sessions[s]
	delete(p.sessions, s)
	if sessionID != "" && p.sessionsByID[sessionID] == s {
		delete(p.sessionsByID, sessionID)
	}
	for id, owner := range p.promptOwners {
		if owner == s {
			delete(p.promptOwners, id)
		}
	}
	stillUsed := len(p.sessions) > 0 || p.borrows > 0
	supportsClose := p.supportsClose
	dead := p.dead
	shouldShutdown := false
	if !stillUsed && !p.closing {
		p.closing = true
		shouldShutdown = true
	}
	p.mu.Unlock()

	if shouldShutdown {
		if p.pool != nil {
			p.pool.remove(p)
		}
		p.shutdown()
		return
	}

	if !attached || dead || sessionID == "" {
		return
	}
	if cancelTurn {
		_ = p.write(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/cancel",
			"params":  map[string]any{"sessionId": sessionID},
		})
	}
	if supportsClose {
		closeCtx, cancel := context.WithTimeout(context.Background(), agyACPSessionCloseGrace)
		defer cancel()
		if _, err := p.call(closeCtx, "session/close", map[string]any{"sessionId": sessionID}); err != nil {
			slog.Debug("antigravity shared ACP: session/close failed", "session_id", sessionID, "error", err)
		}
	}
}

func (p *agyACPProcess) shutdown() {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closing = true
		cmd := p.cmd
		p.mu.Unlock()
		p.cancel()
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		_ = forceKillCmd(cmd)
		p.wg.Wait()
	})
}

func (p *agyACPProcess) write(value any) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.stdin == nil {
		return errors.New("antigravity ACP stdin closed")
	}
	return json.NewEncoder(p.stdin).Encode(value)
}

func (p *agyACPProcess) nextRequestLocked(method string, params any) (string, map[string]any) {
	p.nextID++
	id := strconv.FormatInt(p.nextID, 10)
	return id, map[string]any{"jsonrpc": "2.0", "id": p.nextID, "method": method, "params": params}
}

func (p *agyACPProcess) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	p.mu.Lock()
	if p.dead {
		err := p.deadErr
		p.mu.Unlock()
		if err == nil {
			err = io.EOF
		}
		return nil, fmt.Errorf("antigravity ACP %s: %w", method, err)
	}
	id, request := p.nextRequestLocked(method, params)
	ch := make(chan agyACPReply, 1)
	p.waiters[id] = ch
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.waiters, id)
		p.mu.Unlock()
	}()

	if err := p.write(request); err != nil {
		return nil, err
	}

	timer := time.NewTimer(45 * time.Second)
	defer timer.Stop()
	select {
	case reply := <-ch:
		if reply.err != nil {
			return nil, fmt.Errorf("antigravity ACP %s: %w", method, reply.err)
		}
		return reply.result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("antigravity ACP %s timed out", method)
	}
}

func (p *agyACPProcess) sendPrompt(owner *agyACPSession, params map[string]any) (string, error) {
	p.mu.Lock()
	if p.dead || p.closing {
		err := p.deadErr
		p.mu.Unlock()
		if err == nil {
			err = errors.New("antigravity ACP process is closed")
		}
		return "", err
	}
	id, request := p.nextRequestLocked("session/prompt", params)
	p.promptOwners[id] = owner
	p.mu.Unlock()

	if err := p.write(request); err != nil {
		p.mu.Lock()
		delete(p.promptOwners, id)
		p.mu.Unlock()
		return "", err
	}
	return id, nil
}

func (p *agyACPProcess) dropPromptOwner(id string) {
	p.mu.Lock()
	delete(p.promptOwners, id)
	p.mu.Unlock()
}

func (p *agyACPProcess) addNotifListener(fn func(method string, params json.RawMessage)) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextNotifID++
	id := p.nextNotifID
	p.notifListeners[id] = fn
	return id
}

func (p *agyACPProcess) removeNotifListener(id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.notifListeners, id)
}

func (p *agyACPProcess) beginReplay(sessionID string) {
	p.mu.Lock()
	p.replaying[sessionID]++
	p.mu.Unlock()
}

func (p *agyACPProcess) endReplay(sessionID string) {
	p.mu.Lock()
	if n := p.replaying[sessionID]; n <= 1 {
		delete(p.replaying, sessionID)
	} else {
		p.replaying[sessionID] = n - 1
	}
	p.mu.Unlock()
}

func (p *agyACPProcess) hasActiveSession(sessionID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.sessionsByID[sessionID]
	return ok
}

func (p *agyACPProcess) readLoop(stdout io.ReadCloser) {
	defer p.wg.Done()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		// Copy line bytes since scanner reuses its buffer across Scan calls and
		// async session handlers may read the slice after Scan advances.
		line := append([]byte(nil), scanner.Bytes()...)
		p.dispatch(line)
	}
	err := p.cmd.Wait()
	if err == nil {
		err = io.EOF
	}

	p.mu.Lock()
	p.dead = true
	p.deadErr = err
	waiters := p.waiters
	p.waiters = make(map[string]chan agyACPReply)
	sessions := make([]*agyACPSession, 0, len(p.sessions))
	for s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.sessions = make(map[*agyACPSession]struct{})
	p.sessionsByID = make(map[string]*agyACPSession)
	p.promptOwners = make(map[string]*agyACPSession)
	p.mu.Unlock()

	if p.pool != nil {
		p.pool.remove(p)
	}
	for _, ch := range waiters {
		ch <- agyACPReply{err: err}
	}
	for _, s := range sessions {
		s.enqueueShared(func() {
			s.handleSharedProcessExit(err)
		})
	}
}

func extractSessionIDFromParams(params json.RawMessage) string {
	var envelope struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &envelope) != nil {
		return ""
	}
	return envelope.SessionID
}

func (p *agyACPProcess) dispatch(line []byte) {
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

	if message.Method != "" {
		// Deliver notifications to any temporary listeners (e.g. session/load
		// history collector).
		p.mu.Lock()
		var listeners []func(string, json.RawMessage)
		if len(p.notifListeners) > 0 {
			listeners = make([]func(string, json.RawMessage), 0, len(p.notifListeners))
			for _, fn := range p.notifListeners {
				listeners = append(listeners, fn)
			}
		}
		p.mu.Unlock()
		for _, fn := range listeners {
			fn(message.Method, message.Params)
		}

		switch message.Method {
		case "session/update":
			sid := extractSessionIDFromParams(message.Params)
			p.mu.Lock()
			target := p.sessionsByID[sid]
			suppress := p.replaying[sid] > 0
			p.mu.Unlock()
			if target != nil && !suppress {
				paramsCopy := message.Params
				target.enqueueShared(func() {
					target.handleSharedUpdate(paramsCopy)
				})
			}
			return
		case "session/request_permission":
			sid := extractSessionIDFromParams(message.Params)
			p.mu.Lock()
			target := p.sessionsByID[sid]
			p.mu.Unlock()
			if target != nil {
				idCopy := message.ID
				paramsCopy := message.Params
				target.enqueueShared(func() {
					target.handleSharedPermission(idCopy, paramsCopy)
				})
				return
			}
			_ = p.write(map[string]any{
				"jsonrpc": "2.0",
				"id":      message.ID,
				"result":  map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
			})
			return
		case "elicitation/create":
			target := p.routeElicitationTarget(message.Params)
			if target != nil {
				idCopy := message.ID
				paramsCopy := message.Params
				target.enqueueShared(func() {
					target.handleSharedElicitation(idCopy, paramsCopy)
				})
				return
			}
			_ = p.write(map[string]any{
				"jsonrpc": "2.0",
				"id":      message.ID,
				"result":  map[string]any{"action": "decline"},
			})
			return
		default:
			if len(message.ID) > 0 && string(message.ID) != "null" {
				_ = p.write(map[string]any{
					"jsonrpc": "2.0",
					"id":      message.ID,
					"error":   map[string]any{"code": -32601, "message": "Method not supported"},
				})
			}
			return
		}
	}

	id := agyACPResponseID(message.ID)
	if id == "" {
		return
	}
	var rpcErr error
	if message.Error != nil {
		rpcErr = message.Error
	}

	p.mu.Lock()
	if ch, ok := p.waiters[id]; ok {
		delete(p.waiters, id)
		p.mu.Unlock()
		ch <- agyACPReply{result: message.Result, err: rpcErr}
		return
	}
	owner, ok := p.promptOwners[id]
	if ok {
		delete(p.promptOwners, id)
	}
	p.mu.Unlock()

	if ok && owner != nil {
		resCopy := message.Result
		owner.enqueueShared(func() {
			owner.handleSharedPromptReply(id, resCopy, rpcErr)
		})
	}
}

func (p *agyACPProcess) routeElicitationTarget(params json.RawMessage) *agyACPSession {
	sid := extractSessionIDFromParams(params)
	p.mu.Lock()
	defer p.mu.Unlock()
	if sid != "" {
		return p.sessionsByID[sid]
	}
	// If elicitation/create omits sessionId, route to the unique session that
	// currently has an active prompt, or the unique attached session.
	var activeOwner *agyACPSession
	for _, owner := range p.promptOwners {
		if activeOwner == nil {
			activeOwner = owner
		} else if activeOwner != owner {
			activeOwner = nil
			break
		}
	}
	if activeOwner != nil {
		return activeOwner
	}
	if len(p.sessions) == 1 {
		for s := range p.sessions {
			return s
		}
	}
	return nil
}

// -- Admin operations over the shared ACP process (no competing process spawn) --

type agyACPListEntry struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

func (p *agyACPProcess) listSessions(ctx context.Context, workDir string) ([]core.AgentSessionInfo, map[string]string, error) {
	p.mu.Lock()
	supported := p.supportsList
	p.mu.Unlock()
	if !supported {
		return nil, nil, nil
	}

	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		absWorkDir = workDir
	}
	if eval, err := filepath.EvalSymlinks(absWorkDir); err == nil && eval != "" {
		absWorkDir = eval
	}
	absWorkDir = filepath.Clean(absWorkDir)

	callCtx, cancel := context.WithTimeout(ctx, agyACPListTimeout)
	defer cancel()

	raw, err := p.call(callCtx, "session/list", map[string]any{"cwd": absWorkDir})
	if err != nil {
		var rpcErr *agyACPRPCError
		if errors.As(err, &rpcErr) && (rpcErr.Code == -32601 || rpcErr.Code == -32600) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var parsed struct {
		Sessions []agyACPListEntry `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, nil, fmt.Errorf("antigravity ACP parse session/list: %w", err)
	}

	// Retry unfiltered if the server returned 0 entries for cwd (e.g. symlink
	// mismatch) and filter locally.
	if len(parsed.Sessions) == 0 && absWorkDir != "" {
		if rawAll, errAll := p.call(callCtx, "session/list", map[string]any{}); errAll == nil {
			var all struct {
				Sessions []agyACPListEntry `json:"sessions"`
			}
			if json.Unmarshal(rawAll, &all) == nil {
				parsed.Sessions = all.Sessions
			}
		}
	}

	titles := make(map[string]string, len(parsed.Sessions))
	out := make([]core.AgentSessionInfo, 0, len(parsed.Sessions))
	for _, entry := range parsed.Sessions {
		if strings.TrimSpace(entry.SessionID) == "" {
			continue
		}
		if title := strings.TrimSpace(entry.Title); title != "" {
			titles[entry.SessionID] = title
		}
		if absWorkDir != "" && strings.TrimSpace(entry.Cwd) != "" && !sameCanonicalDir(entry.Cwd, absWorkDir) {
			continue
		}
		summary := strings.TrimSpace(entry.Title)
		if utf8.RuneCountInString(summary) > 60 {
			summary = string([]rune(summary)[:60]) + "..."
		}
		var modAt time.Time
		if entry.UpdatedAt != "" {
			if ts, err := time.Parse(time.RFC3339Nano, entry.UpdatedAt); err == nil {
				modAt = ts
			} else if ts, err := time.Parse(time.RFC3339, entry.UpdatedAt); err == nil {
				modAt = ts
			}
		}
		out = append(out, core.AgentSessionInfo{
			ID:         entry.SessionID,
			Summary:    summary,
			ModifiedAt: modAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ModifiedAt.After(out[j].ModifiedAt)
	})
	return out, titles, nil
}

func sameCanonicalDir(a, b string) bool {
	norm := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if eval, err := filepath.EvalSymlinks(p); err == nil && eval != "" {
			p = eval
		}
		return filepath.Clean(p)
	}
	return norm(a) == norm(b)
}

type agyHistoryChunk struct {
	role  string
	text  string
	ts    time.Time
	hasTS bool
}

func (p *agyACPProcess) getSessionHistory(ctx context.Context, sessionID, workDir string, limit int) ([]core.HistoryEntry, error) {
	p.mu.Lock()
	supported := p.supportsLoad
	supportsClose := p.supportsClose
	p.mu.Unlock()
	if !supported {
		return nil, fmt.Errorf("antigravity ACP: session/load is not supported")
	}

	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		absWorkDir = workDir
	}

	callCtx, cancel := context.WithTimeout(ctx, agyACPHistoryTimeout)
	defer cancel()

	var (
		colMu  sync.Mutex
		chunks []agyHistoryChunk
	)
	listenerID := p.addNotifListener(func(method string, params json.RawMessage) {
		if method != "session/update" {
			return
		}
		var notif struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind    string          `json:"sessionUpdate"`
				Content json.RawMessage `json:"content"`
			} `json:"update"`
		}
		if json.Unmarshal(params, &notif) != nil {
			return
		}
		if notif.SessionID != "" && notif.SessionID != sessionID {
			return
		}
		var role string
		switch notif.Update.Kind {
		case "user_message_chunk":
			role = "user"
		case "agent_message_chunk":
			role = "assistant"
		default:
			return
		}
		text, ok := extractACPTextBlock(notif.Update.Content)
		if !ok || text == "" {
			return
		}
		colMu.Lock()
		chunks = append(chunks, agyHistoryChunk{role: role, text: text})
		colMu.Unlock()
	})
	defer p.removeNotifListener(listenerID)

	wasActive := p.hasActiveSession(sessionID)
	p.beginReplay(sessionID)
	defer p.endReplay(sessionID)

	_, err = p.call(callCtx, "session/load", map[string]any{
		"sessionId":  sessionID,
		"cwd":        absWorkDir,
		"mcpServers": []any{},
	})
	if err != nil {
		return nil, err
	}

	if agyACPHistoryLoadGrace > 0 {
		timer := time.NewTimer(agyACPHistoryLoadGrace)
		select {
		case <-callCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}

	// If this session wasn't actively attached, close it on the server so we
	// don't keep idle loaded sessions resident in memory.
	if !wasActive && supportsClose {
		closeCtx, cancelClose := context.WithTimeout(context.Background(), agyACPSessionCloseGrace)
		_, _ = p.call(closeCtx, "session/close", map[string]any{"sessionId": sessionID})
		cancelClose()
	}

	colMu.Lock()
	merged := make([]core.HistoryEntry, 0, len(chunks))
	for _, c := range chunks {
		if n := len(merged); n > 0 && merged[n-1].Role == c.role {
			merged[n-1].Content += c.text
			continue
		}
		e := core.HistoryEntry{Role: c.role, Content: c.text}
		if c.hasTS {
			e.Timestamp = c.ts
		}
		merged = append(merged, e)
	}
	colMu.Unlock()

	if limit > 0 && len(merged) > limit {
		merged = append([]core.HistoryEntry(nil), merged[len(merged)-limit:]...)
	}
	return merged, nil
}
