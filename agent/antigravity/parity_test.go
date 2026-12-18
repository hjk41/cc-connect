package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestAgyACP_PrePermissionAndPreElicitationTextDemotedToThinking(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()

	s.stateMu.Lock()
	s.prompts["1"] = &agyACPPrompt{}
	s.stateMu.Unlock()

	msgChunk, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "Need approval before running command"},
			},
		},
	})
	s.dispatchACP(msgChunk)

	permReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "session/request_permission",
		"params": map[string]any{
			"sessionId": "unit-session",
			"toolCall":  map[string]any{"name": "run_command", "rawInput": map[string]any{"command": "rm -rf /tmp/x"}},
			"options":   []map[string]any{{"optionId": "allow", "kind": "allow_once"}},
		},
	})
	s.dispatchACP(permReq)

	events := drainACPEvents(s.events)
	if len(events) != 2 {
		t.Fatalf("events = %+v, want 2 (thinking + permission)", events)
	}
	if events[0].Type != core.EventThinking || events[0].Content != "Need approval before running command" {
		t.Fatalf("events[0] = %+v, want EventThinking", events[0])
	}
	if events[1].Type != core.EventPermissionRequest || events[1].ToolName != "run_command" {
		t.Fatalf("events[1] = %+v, want EventPermissionRequest", events[1])
	}

	// Same check for elicitation/create (AskUserQuestion).
	msgChunk2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "Quick clarification needed"},
			},
		},
	})
	s.dispatchACP(msgChunk2)

	elicitReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "elicitation/create",
		"params": map[string]any{
			"message": "Pick env",
			"requestedSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"env": map[string]any{"type": "string", "enum": []string{"staging", "prod"}},
				},
			},
		},
	})
	s.dispatchACP(elicitReq)

	events2 := drainACPEvents(s.events)
	if len(events2) != 2 {
		t.Fatalf("events2 = %+v, want 2 (thinking + AskUserQuestion)", events2)
	}
	if events2[0].Type != core.EventThinking || events2[0].Content != "Quick clarification needed" {
		t.Fatalf("events2[0] = %+v, want EventThinking", events2[0])
	}
	if events2[1].Type != core.EventPermissionRequest || events2[1].ToolName != "AskUserQuestion" {
		t.Fatalf("events2[1] = %+v, want AskUserQuestion", events2[1])
	}
}

func TestAgyACP_FinishTurnExtractsOutputAttachments(t *testing.T) {
	s := newUnitAgyACPSession()
	defer s.cancel()

	workDir := t.TempDir()
	s.workDir = workDir
	artifact := filepath.Join(workDir, "summary.pdf")
	if err := os.WriteFile(artifact, []byte("%PDF-1.4"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.stateMu.Lock()
	s.prompts["1"] = &agyACPPrompt{}
	s.stateMu.Unlock()

	chunk, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "unit-session",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content": map[string]any{
					"type": "text",
					"text": "Done.\n:agy-file-citation{path=\"" + artifact + "\" purpose=\"output\"}",
				},
			},
		},
	})
	s.dispatchACP(chunk)

	resp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	s.dispatchACP(resp)

	events := drainACPEvents(s.events)
	if len(events) != 2 {
		t.Fatalf("events = %+v, want 2 (text + result)", events)
	}
	if events[0].Type != core.EventText || events[0].Content != "Done." {
		t.Fatalf("events[0] = %+v, want stripped text 'Done.'", events[0])
	}
	realArtifact, _ := filepath.EvalSymlinks(artifact)
	if events[1].Type != core.EventResult || len(events[1].AttachmentPaths) != 1 || events[1].AttachmentPaths[0] != realArtifact {
		t.Fatalf("events[1] = %+v, want AttachmentPaths=[%q]", events[1], realArtifact)
	}
}

func TestAgent_CompressCommandAndSystemPromptSupport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix")
	}

	dir := t.TempDir()
	acpBin := filepath.Join(dir, "agy-acp")
	if err := os.WriteFile(acpBin, []byte("#!/bin/sh\necho 1.5.23\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBin := filepath.Join(dir, "agy-old")
	if err := os.WriteFile(oldBin, []byte("#!/bin/sh\necho 1.4.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	aACP := &Agent{cmd: acpBin, workDir: dir}
	if got := aACP.CompressCommand(); got != "/compact" {
		t.Fatalf("ACP CompressCommand() = %q, want /compact", got)
	}
	if !aACP.HasSystemPromptSupport() {
		t.Fatalf("ACP HasSystemPromptSupport() = false, want true")
	}

	aOld := &Agent{cmd: oldBin, workDir: dir}
	if got := aOld.CompressCommand(); got != "/compact" {
		t.Fatalf("legacy CompressCommand() = %q, want /compact", got)
	}
	if aOld.HasSystemPromptSupport() {
		t.Fatalf("legacy HasSystemPromptSupport() = true, want false")
	}
}

func TestAgyACPSession_NativeSystemPromptAppend(t *testing.T) {
	if os.Getenv("CC_AGY_SYSPROMPT_HELPER") == "1" {
		if len(os.Args) > 0 && os.Args[len(os.Args)-1] == "--version" {
			_, _ = os.Stdout.WriteString("1.5.23\n")
			os.Exit(0)
		}
		recordFile := os.Getenv("CC_AGY_SYSPROMPT_RECORD")
		scanner := bufio.NewScanner(os.Stdin)
		enc := json.NewEncoder(os.Stdout)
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
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": 1,
						"agentCapabilities": map[string]any{
							"_meta": map[string]any{
								"antigravity": map[string]any{
									"systemPrompt": map[string]any{"append": true},
								},
							},
						},
					},
				})
			case "session/new", "session/resume":
				_ = os.WriteFile(recordFile, req.Params, 0o644)
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"sessionId": "sysprompt-sess"},
				})
			case "session/prompt":
				_ = os.WriteFile(recordFile+".prompt", req.Params, 0o644)
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"stopReason": "end_turn"},
				})
			}
		}
		os.Exit(0)
	}

	dir := t.TempDir()
	rec := filepath.Join(dir, "session_params.json")
	env := []string{
		"CC_AGY_SYSPROMPT_HELPER=1",
		"CC_AGY_SYSPROMPT_RECORD=" + rec,
	}

	sess, err := newAgyACPSessionWithOptions(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestAgyACPSession_NativeSystemPromptAppend$", "--"},
		dir, "", "", "yolo", "", env, 5*time.Second, 0, nil,
		"PLATFORM_PROMPT_MARKER",
		"NATIVE_SYS_PROMPT_MARKER",
		nil,
	)
	if err != nil {
		t.Fatalf("newAgyACPSessionWithOptions() error = %v", err)
	}
	defer func() { _ = sess.Close() }()

	if !sess.nativeSystemPrompt {
		t.Fatalf("nativeSystemPrompt = false, want true")
	}
	rawParams, err := os.ReadFile(rec)
	if err != nil {
		t.Fatalf("read recorded params: %v", err)
	}
	if !strings.Contains(string(rawParams), "NATIVE_SYS_PROMPT_MARKER") {
		t.Fatalf("session/new params missing native systemPrompt append: %s", string(rawParams))
	}

	// Verify Send does NOT redundantly prepend promptPrefix when native systemPrompt is active.
	if err := sess.Send("hello world", "m1", nil, nil); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	select {
	case <-sess.Events():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for prompt completion")
	}
	promptParams, err := os.ReadFile(rec + ".prompt")
	if err != nil {
		t.Fatalf("read recorded prompt params: %v", err)
	}
	if strings.Contains(string(promptParams), "PLATFORM_PROMPT_MARKER") {
		t.Fatalf("prompt redundantly prepended promptPrefix despite native systemPrompt: %s", string(promptParams))
	}
}

func TestAgyACPSession_CloseKillsChildProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	fakeBin := filepath.Join(dir, "fake-agy-pgid")
	// Spawns a long-lived child that inherits stdout (which would block cmd.Wait
	// forever if only the parent PID were killed instead of the process group).
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "1.5.23"
  exit 0
fi
sleep 30 &
echo $! > "` + pidFile + `"
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
      ;;
    *'"method":"session/new"'*)
      echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"pgid-sess"}}'
      ;;
  esac
done
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	sess, err := newAgyACPSession(context.Background(), fakeBin, nil, dir, "", "", "yolo", "", nil, 5*time.Second, 0)
	if err != nil {
		t.Fatalf("newAgyACPSession() error = %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- sess.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close() hung waiting for orphaned child holding stdout pipe")
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q", string(pidBytes))
	}
	// Give kernel a brief moment to reap the SIGKILLed child, then verify kill -0 fails.
	dead := false
	for range 20 {
		if err := exec.Command("kill", "-0", strconv.Itoa(childPID)).Run(); err != nil {
			dead = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !dead {
		_ = exec.Command("kill", "-9", strconv.Itoa(childPID)).Run()
		t.Fatalf("child process %d survived Close()", childPID)
	}
}
