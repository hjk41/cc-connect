package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// TestAgyACPSharedPoolHelperProcess is a multi-session ACP fake server invoked
// as a subprocess by tests in this file.
func TestAgyACPSharedPoolHelperProcess(t *testing.T) {
	if os.Getenv("CC_AGY_POOL_HELPER") != "1" {
		return
	}
	for _, arg := range os.Args {
		if arg == "--version" {
			fmt.Println("1.5.24")
			os.Exit(0)
		}
	}

	logFile := os.Getenv("CC_AGY_POOL_LOG")
	appendLog := func(entry map[string]any) {
		if logFile == "" {
			return
		}
		entry["pid"] = os.Getpid()
		b, err := json.Marshal(entry)
		if err != nil {
			return
		}
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}

	appendLog(map[string]any{
		"event":          "spawn",
		"cc_session_key": os.Getenv("CC_SESSION_KEY"),
		"cc_session":     os.Getenv("CC_SESSION"),
		"cc_project":     os.Getenv("CC_PROJECT"),
	})

	var (
		writeMu sync.Mutex
		enc     = json.NewEncoder(os.Stdout)
		seq     atomic.Int64
		sessMu  sync.Mutex
		sessCwd = make(map[string]string)
	)
	write := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = enc.Encode(v)
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			appendLog(map[string]any{"event": "initialize"})
			write(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentCapabilities": map[string]any{
						"loadSession": true,
						"sessionCapabilities": map[string]any{
							"close":  map[string]any{},
							"list":   map[string]any{},
							"load":   map[string]any{},
							"resume": map[string]any{},
						},
						"_meta": map[string]any{
							"antigravity": map[string]any{
								"systemPrompt": map[string]any{"append": true},
							},
						},
					},
				},
			})

		case "session/new", "session/resume":
			var p struct {
				SessionID string `json:"sessionId"`
				Cwd       string `json:"cwd"`
				Meta      struct {
					Antigravity struct {
						SystemPrompt struct {
							Append string `json:"append"`
						} `json:"systemPrompt"`
					} `json:"antigravity"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(req.Params, &p)
			sid := p.SessionID
			if sid == "" {
				sid = fmt.Sprintf("shared-sess-%d", seq.Add(1))
			}
			sessMu.Lock()
			sessCwd[sid] = p.Cwd
			sessMu.Unlock()
			appendLog(map[string]any{
				"event":         req.Method,
				"session_id":    sid,
				"cwd":           p.Cwd,
				"system_prompt": p.Meta.Antigravity.SystemPrompt.Append,
			})
			write(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"sessionId": sid},
			})

		case "session/set_model", "session/set_config_option", "session/set_mode":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})

		case "session/list":
			var p struct {
				Cwd string `json:"cwd"`
			}
			_ = json.Unmarshal(req.Params, &p)
			appendLog(map[string]any{"event": "session/list", "cwd": p.Cwd})
			sessMu.Lock()
			entries := make([]map[string]any, 0, len(sessCwd))
			for sid, cwd := range sessCwd {
				entries = append(entries, map[string]any{
					"sessionId": sid,
					"cwd":       cwd,
					"title":     "Title for " + sid,
					"updatedAt": time.Now().UTC().Format(time.RFC3339Nano),
				})
			}
			sessMu.Unlock()
			write(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"sessions": entries},
			})

		case "session/load":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			appendLog(map[string]any{"event": "session/load", "session_id": p.SessionID})
			write(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": p.SessionID,
					"update": map[string]any{
						"sessionUpdate": "user_message_chunk",
						"content":       map[string]any{"type": "text", "text": "hist-user-" + p.SessionID},
					},
				},
			})
			write(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": p.SessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "hist-assistant-" + p.SessionID},
					},
				},
			})
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})

		case "session/close":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			appendLog(map[string]any{"event": "session/close", "session_id": p.SessionID})
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})

		case "session/cancel":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			appendLog(map[string]any{"event": "session/cancel", "session_id": p.SessionID})

		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(req.Params, &p)
			text := ""
			if len(p.Prompt) > 0 {
				text = p.Prompt[0].Text
			}
			reqID := req.ID
			go func(sid, promptText string, id json.RawMessage) {
				if promptText == "CRASH_PROCESS" {
					os.Exit(42)
				}
				if promptText == "HANG_FOREVER" {
					return
				}
				// Small delay so concurrent prompts from multiple sessions overlap.
				time.Sleep(40 * time.Millisecond)
				write(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": fmt.Sprintf("reply[%s]:%s", sid, promptText)},
						},
					},
				})
				write(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result": map[string]any{
						"stopReason": "end_turn",
						"usage":      map[string]any{"inputTokens": 10, "outputTokens": 5},
					},
				})
			}(p.SessionID, text, reqID)
		}
	}
	os.Exit(0)
}

func readPoolLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pool log: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func newPoolTestAgent(t *testing.T, pool *agyACPProcessPool, workDir, logPath, mode string) *Agent {
	t.Helper()
	return &Agent{
		cmd:          os.Args[0],
		cliExtraArgs: []string{"-test.run=^TestAgyACPSharedPoolHelperProcess$", "--"},
		workDir:      workDir,
		mode:         mode,
		activeIdx:    -1,
		acpPool:      pool,
		configEnv: []string{
			"CC_AGY_POOL_HELPER=1",
			"CC_AGY_POOL_LOG=" + logPath,
		},
	}
}

func collectTurnText(t *testing.T, s core.AgentSession) string {
	t.Helper()
	var b strings.Builder
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-s.Events():
			if ev.Type == core.EventError {
				t.Fatalf("unexpected error event: %v", ev.Error)
			}
			if ev.Type == core.EventText {
				b.WriteString(ev.Content)
			}
			if ev.Type == core.EventResult {
				return b.String()
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn result (partial=%q)", b.String())
		}
	}
}

func TestAgyACPSharedProcess_MultiWorkspaceReusesSingleProcess(t *testing.T) {
	pool := newAgyACPProcessPool()
	logPath := filepath.Join(t.TempDir(), "pool.log")
	ws1 := t.TempDir()
	ws2 := t.TempDir()

	// Ensure even if parent env has CC_SESSION_KEY, the shared process never inherits it.
	t.Setenv("CC_SESSION_KEY", "leaked-parent-key")
	t.Setenv("CC_SESSION", "leaked-parent-session")

	a1 := newPoolTestAgent(t, pool, ws1, logPath, "yolo")
	a1.SetSessionEnv([]string{
		"CC_PROJECT=agy_cli_bot",
		"CC_SESSION_KEY=feishu:chat-1:user-1",
		"CC_SESSION=feishu:chat-1:user-1",
		"CC_DATA_DIR=/tmp/cc-data",
	})

	a2 := newPoolTestAgent(t, pool, ws2, logPath, "yolo")
	a2.SetSessionEnv([]string{
		"CC_PROJECT=agy_cli_bot",
		"CC_SESSION_KEY=feishu:chat-2:user-2",
		"CC_SESSION=feishu:chat-2:user-2",
		"CC_DATA_DIR=/tmp/cc-data",
	})

	// Admin agent without SetSessionEnv (simulating /list or /history on another workspace).
	aAdmin := newPoolTestAgent(t, pool, ws1, logPath, "default")

	s1, err := a1.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession(ws1): %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := a2.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession(ws2): %v", err)
	}
	defer func() { _ = s2.Close() }()

	if s1.CurrentSessionID() == s2.CurrentSessionID() {
		t.Fatalf("expected distinct session IDs, both got %q", s1.CurrentSessionID())
	}

	// Run concurrent prompts across both sessions on the single shared process.
	var wg sync.WaitGroup
	var out1, out2 string
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := s1.Send("alpha", "m1", nil, nil); err != nil {
			t.Errorf("s1.Send: %v", err)
			return
		}
		out1 = collectTurnText(t, s1)
	}()
	go func() {
		defer wg.Done()
		if err := s2.Send("beta", "m2", nil, nil); err != nil {
			t.Errorf("s2.Send: %v", err)
			return
		}
		out2 = collectTurnText(t, s2)
	}()
	wg.Wait()

	if want := fmt.Sprintf("reply[%s]:alpha", s1.CurrentSessionID()); out1 != want {
		t.Fatalf("s1 reply = %q, want %q", out1, want)
	}
	if want := fmt.Sprintf("reply[%s]:beta", s2.CurrentSessionID()); out2 != want {
		t.Fatalf("s2 reply = %q, want %q", out2, want)
	}

	// Admin calls (ListSessions, ValidateSessionID, GetSessionTitle, GetSessionHistory)
	// must reuse the existing shared process even when aAdmin has a different mode and no sessionEnv.
	listed, err := aAdmin.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != s1.CurrentSessionID() {
		t.Fatalf("ListSessions(ws1) = %+v, want only %s", listed, s1.CurrentSessionID())
	}
	if title := aAdmin.GetSessionTitle(s1.CurrentSessionID()); title != "Title for "+s1.CurrentSessionID() {
		t.Fatalf("GetSessionTitle = %q", title)
	}
	if !aAdmin.ValidateSessionID(context.Background(), s1.CurrentSessionID(), "") {
		t.Fatal("ValidateSessionID(s1) = false, want true")
	}

	prevGrace := agyACPHistoryLoadGrace
	agyACPHistoryLoadGrace = 20 * time.Millisecond
	t.Cleanup(func() { agyACPHistoryLoadGrace = prevGrace })

	hist, err := aAdmin.GetSessionHistory(context.Background(), s1.CurrentSessionID(), 0)
	if err != nil {
		t.Fatalf("GetSessionHistory: %v", err)
	}
	if len(hist) != 2 || hist[0].Role != "user" || hist[1].Role != "assistant" {
		t.Fatalf("GetSessionHistory = %+v", hist)
	}
	// History replay must not leak events into the live s1 session.
	select {
	case ev := <-s1.Events():
		t.Fatalf("session/load replay leaked into live session s1: %+v", ev)
	case <-time.After(30 * time.Millisecond):
	}

	// Closing s1 must send session/close for s1 while keeping s2 alive on the same process.
	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close: %v", err)
	}
	if !s2.Alive() {
		t.Fatal("s2 died when sibling session s1 closed")
	}
	if err := s2.Send("gamma", "m3", nil, nil); err != nil {
		t.Fatalf("s2.Send after s1.Close: %v", err)
	}
	if got := collectTurnText(t, s2); got != fmt.Sprintf("reply[%s]:gamma", s2.CurrentSessionID()) {
		t.Fatalf("s2 reply after s1.Close = %q", got)
	}

	// Closing the last session must shut down and remove the shared process from the pool.
	if err := s2.Close(); err != nil {
		t.Fatalf("s2.Close: %v", err)
	}
	pool.mu.Lock()
	remaining := len(pool.procs)
	pool.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected pool to be empty after closing all sessions, got %d procs", remaining)
	}

	// Verify log invariants: exactly 1 process spawned, 1 initialize, stripped CC_SESSION_KEY,
	// per-session routing prompt injected, and session/close issued for s1.
	events := readPoolLog(t, logPath)
	spawnPIDs := map[float64]bool{}
	initCount := 0
	closedS1 := false
	sawPrompt1, sawPrompt2 := false, false
	for _, ev := range events {
		switch ev["event"] {
		case "spawn":
			spawnPIDs[ev["pid"].(float64)] = true
			if ev["cc_session_key"] != "" || ev["cc_session"] != "" {
				t.Fatalf("shared process leaked per-session env: %+v", ev)
			}
			if ev["cc_project"] != "agy_cli_bot" {
				t.Fatalf("shared process missing CC_PROJECT: %+v", ev)
			}
		case "initialize":
			initCount++
		case "session/new":
			sp, _ := ev["system_prompt"].(string)
			if strings.Contains(sp, "--session-key feishu:chat-1:user-1") {
				sawPrompt1 = true
			}
			if strings.Contains(sp, "--session-key feishu:chat-2:user-2") {
				sawPrompt2 = true
			}
		case "session/close":
			if ev["session_id"] == s1.CurrentSessionID() {
				closedS1 = true
			}
		}
	}
	if len(spawnPIDs) != 1 {
		t.Fatalf("expected exactly 1 shared agy acp process, spawned %d PIDs: %v", len(spawnPIDs), spawnPIDs)
	}
	if initCount != 1 {
		t.Fatalf("expected initialize once per shared process, got %d", initCount)
	}
	if !sawPrompt1 || !sawPrompt2 {
		t.Fatalf("expected per-session --session-key prompt guidance (p1=%v p2=%v)", sawPrompt1, sawPrompt2)
	}
	if !closedS1 {
		t.Fatalf("expected session/close for s1 when s2 remained active")
	}
}

func TestAgyACPSharedProcess_ConcurrentColdStartSingleflight(t *testing.T) {
	pool := newAgyACPProcessPool()
	logPath := filepath.Join(t.TempDir(), "cold.log")

	const n = 4
	sessions := make([]core.AgentSession, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			a := newPoolTestAgent(t, pool, t.TempDir(), logPath, "yolo")
			sessions[idx], errs[idx] = a.StartSession(context.Background(), "")
		}(i)
	}
	wg.Wait()

	for i := range n {
		if errs[i] != nil {
			t.Fatalf("StartSession[%d] error: %v", i, errs[i])
		}
		defer func(s core.AgentSession) { _ = s.Close() }(sessions[i])
	}

	events := readPoolLog(t, logPath)
	spawns := 0
	for _, ev := range events {
		if ev["event"] == "spawn" {
			spawns++
		}
	}
	if spawns != 1 {
		t.Fatalf("concurrent cold starts spawned %d processes, want 1", spawns)
	}
}

func TestAgyACPSharedProcess_SingleSessionTimeoutPreservesPeer(t *testing.T) {
	pool := newAgyACPProcessPool()
	logPath := filepath.Join(t.TempDir(), "timeout.log")

	a1 := newPoolTestAgent(t, pool, t.TempDir(), logPath, "yolo")
	a1.timeout = 120 * time.Millisecond
	a2 := newPoolTestAgent(t, pool, t.TempDir(), logPath, "yolo")
	a2.timeout = 5 * time.Second

	s1, err := a1.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession(s1): %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := a2.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession(s2): %v", err)
	}
	defer func() { _ = s2.Close() }()

	if err := s1.Send("HANG_FOREVER", "m-hang", nil, nil); err != nil {
		t.Fatalf("s1.Send: %v", err)
	}

	// Wait for s1 to time out and emit error + result.
	var gotErr, gotDone bool
	deadline := time.After(3 * time.Second)
	for !(gotErr && gotDone) {
		select {
		case ev := <-s1.Events():
			if ev.Type == core.EventError {
				gotErr = true
			}
			if ev.Type == core.EventResult {
				gotDone = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for s1 timeout events (gotErr=%v gotDone=%v)", gotErr, gotDone)
		}
	}

	if s1.Alive() {
		t.Fatal("timed out session s1 should not remain alive")
	}
	if !s2.Alive() {
		t.Fatal("peer session s2 was killed by s1 timeout")
	}
	if err := s2.Send("still-ok", "m-ok", nil, nil); err != nil {
		t.Fatalf("s2.Send after s1 timeout: %v", err)
	}
	if got := collectTurnText(t, s2); got != fmt.Sprintf("reply[%s]:still-ok", s2.CurrentSessionID()) {
		t.Fatalf("s2 reply after s1 timeout = %q", got)
	}
}

func TestAgyACPSharedProcess_ProcessCrashEvictsAndRecovers(t *testing.T) {
	pool := newAgyACPProcessPool()
	logPath := filepath.Join(t.TempDir(), "crash.log")

	a1 := newPoolTestAgent(t, pool, t.TempDir(), logPath, "yolo")
	a2 := newPoolTestAgent(t, pool, t.TempDir(), logPath, "yolo")

	s1, err := a1.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession(s1): %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := a2.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession(s2): %v", err)
	}
	defer func() { _ = s2.Close() }()

	if err := s1.Send("CRASH_PROCESS", "m-crash", nil, nil); err != nil {
		t.Fatalf("s1.Send: %v", err)
	}

	// Wait for s1 to observe the crash error + result.
	deadline := time.After(3 * time.Second)
	sawCrashErr := false
	for !sawCrashErr {
		select {
		case ev := <-s1.Events():
			if ev.Type == core.EventError {
				sawCrashErr = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for crash error on s1")
		}
	}

	// Wait briefly for s2 to also observe process death.
	for range 40 {
		if !s2.Alive() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if s2.Alive() {
		t.Fatal("s2 still reports alive after shared process crashed")
	}

	// A new session must spawn a fresh healthy process and succeed.
	s3, err := a2.StartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("StartSession(s3 after crash): %v", err)
	}
	defer func() { _ = s3.Close() }()

	if err := s3.Send("recovered", "m-rec", nil, nil); err != nil {
		t.Fatalf("s3.Send: %v", err)
	}
	if got := collectTurnText(t, s3); got != fmt.Sprintf("reply[%s]:recovered", s3.CurrentSessionID()) {
		t.Fatalf("s3 reply = %q", got)
	}

	events := readPoolLog(t, logPath)
	spawns := 0
	for _, ev := range events {
		if ev["event"] == "spawn" {
			spawns++
		}
	}
	if spawns != 2 {
		t.Fatalf("expected 2 process spawns (original + recovered), got %d", spawns)
	}
}
