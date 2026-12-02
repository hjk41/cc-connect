package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestSplitAntigravityModelEffort(t *testing.T) {
	bases := []string{"gemini-4-neon", "claude-opus-5-5", "gpt-oss-120b-medium"}

	tests := []struct {
		input      string
		wantBase   string
		wantEffort string
	}{
		{"gemini-4-neon", "gemini-4-neon", ""},
		{"gemini-4-neon-high", "gemini-4-neon", "high"},
		{"gemini-4-neon-xhigh", "gemini-4-neon", "xhigh"},
		{"claude-opus-5-5-low", "claude-opus-5-5", "low"},
		{"gpt-oss-120b-medium", "gpt-oss-120b-medium", ""},
		{"unknown-model-high", "", ""},
	}
	for _, tt := range tests {
		b, e := splitAntigravityModelEffort(tt.input, bases)
		if b != tt.wantBase || e != tt.wantEffort {
			t.Errorf("splitAntigravityModelEffort(%q) = (%q, %q), want (%q, %q)", tt.input, b, e, tt.wantBase, tt.wantEffort)
		}
	}
}

func TestAntigravityValidateModelAndMode(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	a := &Agent{
		cmd:       "agy",
		activeIdx: -1,
		modelsRunner: func(_ context.Context, _ string, _ []string, _ string, _ []string) ([]byte, error) {
			return []byte("gemini-4-neon-high\tGemini 4 Neon (High)\ngemini-4-neon-low\tGemini 4 Neon (Low)\nclaude-opus-5-5-high\tClaude Opus 5.5 (High)\n"), nil
		},
	}

	if got, err := a.ValidateModel(context.Background(), "gemini-4-neon-high"); err != nil || got != "gemini-4-neon-high" {
		t.Fatalf("ValidateModel(exact) = (%q, %v)", got, err)
	}
	if got, err := a.ValidateModel(context.Background(), "gemini-4-neon"); err != nil || got != "gemini-4-neon" {
		t.Fatalf("ValidateModel(base) = (%q, %v)", got, err)
	}
	if got, err := a.ValidateModel(context.Background(), "gemini-4-neon-xhigh"); err != nil || got != "gemini-4-neon-xhigh" {
		t.Fatalf("ValidateModel(combined) = (%q, %v)", got, err)
	}
	if _, err := a.ValidateModel(context.Background(), "yolo"); !errors.Is(err, core.ErrUnknownModel) {
		t.Fatalf("ValidateModel(mode name) err = %v, want core.ErrUnknownModel", err)
	}
	if _, err := a.ValidateModel(context.Background(), "nonexistent-model"); !errors.Is(err, core.ErrUnknownModel) {
		t.Fatalf("ValidateModel(unknown) err = %v, want core.ErrUnknownModel", err)
	}

	for _, valid := range []string{"default", "accept-edits", "acceptedits", "yolo", "auto", "plan", "sandbox"} {
		if err := a.ValidateMode(valid); err != nil {
			t.Errorf("ValidateMode(%q) = %v, want nil", valid, err)
		}
	}
	if err := a.ValidateMode("invalid-mode"); err == nil {
		t.Fatal("ValidateMode(invalid-mode) = nil, want error")
	}
	if err := a.ValidateMode(""); err == nil {
		t.Fatal("ValidateMode(empty) = nil, want error")
	}
}

func TestAntigravityReasoningDoctorToolsSnapshot(t *testing.T) {
	fakeAgy := writeFakeAgy(t, "  --effort <low|medium|high|xhigh>  Reasoning effort\n", "")
	a := &Agent{
		cmd:          fakeAgy,
		workDir:      t.TempDir(),
		mode:         "yolo",
		model:        "gemini-4-neon-high",
		configEnv:    []string{"FOO=bar"},
		activeIdx:    -1,
		cliExtraArgs: []string{"--extra"},
	}

	if strings.TrimSuffix(a.CLIBinaryName(), ".exe") != "agy" || a.CLIDisplayName() != "Antigravity" {
		t.Fatalf("doctor info = (%q, %q)", a.CLIBinaryName(), a.CLIDisplayName())
	}

	wantEfforts := []string{"low", "medium", "high", "xhigh"}
	if got := a.AvailableReasoningEfforts(); !reflect.DeepEqual(got, wantEfforts) {
		t.Fatalf("AvailableReasoningEfforts = %v, want %v", got, wantEfforts)
	}
	a.SetReasoningEffort("XHIGH")
	if a.GetReasoningEffort() != "xhigh" {
		t.Fatalf("GetReasoningEffort = %q, want xhigh", a.GetReasoningEffort())
	}
	a.SetReasoningEffort("bogus")
	if a.GetReasoningEffort() != "" {
		t.Fatalf("unknown effort should clear reasoning effort; got %q", a.GetReasoningEffort())
	}
	a.SetReasoningEffort("XHIGH")

	if err := a.AddAllowedTools("read_file", "READ_FILE", "run_command"); err != nil {
		t.Fatalf("AddAllowedTools: %v", err)
	}
	if got := a.GetAllowedTools(); !reflect.DeepEqual(got, []string{"read_file", "run_command"}) {
		t.Fatalf("GetAllowedTools = %v", got)
	}

	snap := a.WorkspaceAgentOptions()
	if snap["mode"] != "yolo" || snap["model"] != "gemini-4-neon-high" || snap["reasoning_effort"] != "xhigh" {
		t.Fatalf("WorkspaceAgentOptions = %#v", snap)
	}
}

func TestAgyACPElicitationLiveControlsAndToolAllowlist(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer c2sR.Close()
	defer c2sW.Close()
	defer s2cR.Close()
	defer s2cW.Close()

	var (
		mu             sync.Mutex
		configCalls    []string
		modeCalls      []string
		elicitResp     map[string]any
		elicitRespDone = make(chan struct{}, 1)
		permAutoDone   = make(chan string, 1)
	)

	go func() {
		dec := json.NewDecoder(c2sR)
		enc := json.NewEncoder(s2cW)
		writeMsg := func(v any) {
			mu.Lock()
			defer mu.Unlock()
			_ = enc.Encode(v)
		}
		for {
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
				Result json.RawMessage `json:"result"`
			}
			if err := dec.Decode(&msg); err != nil {
				return
			}
			if msg.Method == "" {
				// Response from client to server-initiated request.
				var res map[string]any
				_ = json.Unmarshal(msg.Result, &res)
				if _, hasAction := res["action"]; hasAction {
					mu.Lock()
					elicitResp = res
					mu.Unlock()
					select {
					case elicitRespDone <- struct{}{}:
					default:
					}
				} else if outcome, ok := res["outcome"].(map[string]any); ok {
					if optID, ok := outcome["optionId"].(string); ok {
						select {
						case permAutoDone <- optID:
						default:
						}
					}
				}
				continue
			}
			switch msg.Method {
			case "initialize":
				writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": 1}})
			case "session/new":
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"sessionId": "agy-live-1",
						"configOptions": []map[string]any{
							{
								"id": "model", "category": "model", "currentValue": "gemini-4-neon",
								"options": []map[string]any{
									{"value": "gemini-4-neon", "name": "Gemini 4 Neon"},
									{"value": "claude-opus-5-5", "name": "Claude Opus 5.5"},
								},
							},
							{
								"id": "thought_level", "category": "thought_level", "currentValue": "high",
								"options": []map[string]any{
									{"value": "low", "name": "Low"},
									{"value": "high", "name": "High"},
									{"value": "xhigh", "name": "Extra"},
								},
							},
						},
					},
				})
			case "session/set_config_option":
				var p struct {
					ConfigID string `json:"configId"`
					Value    string `json:"value"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				mu.Lock()
				configCalls = append(configCalls, p.ConfigID+"="+p.Value)
				mu.Unlock()
				writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
			case "session/set_mode":
				var p struct {
					ModeID string `json:"modeId"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				mu.Lock()
				modeCalls = append(modeCalls, p.ModeID)
				mu.Unlock()
				writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
			case "session/prompt":
				// Trigger an allowed-tool permission (should auto-approve) and an elicitation/create
				// asynchronously so the server read loop stays free to read the client's responses.
				go func(promptID json.RawMessage) {
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      900,
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": "agy-live-1",
							"toolCall":  map[string]any{"name": "read_file"},
							"options":   []map[string]any{{"optionId": "opt-allow", "kind": "allow_once"}},
						},
					})
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      901,
						"method":  "elicitation/create",
						"params": map[string]any{
							"mode":    "form",
							"message": "Pick deployment target",
							"requestedSchema": map[string]any{
								"properties": map[string]any{
									"target": map[string]any{
										"title":       "Target",
										"description": "Which environment?",
										"oneOf": []map[string]any{
											{"const": "staging", "title": "Staging"},
											{"const": "prod", "title": "Production"},
										},
									},
								},
								"required": []string{"target"},
							},
						},
					})
					<-elicitRespDone
					writeMsg(map[string]any{"jsonrpc": "2.0", "id": promptID, "result": map[string]any{"stopReason": "end_turn"}})
				}(msg.ID)
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var learnedLevels []string
	s := &agyACPSession{
		antigravitySession: newAntigravitySessionState(ctx, "agy", nil, t.TempDir(), "", "default", "", nil, 5*time.Second),
		allowedTools:       []string{"read_file"},
		stdin:              c2sW,
		waiters:            make(map[string]chan agyACPReply),
		prompts:            make(map[string]*agyACPPrompt),
		permissions:        make(map[string]agyACPPermission),
		elicitations:       make(map[string]*agyElicitationState),
		modelDisplayNames:  make(map[string]string),
		currentMode:        "default",
		onCapabilities: func(levels []string) {
			learnedLevels = append([]string(nil), levels...)
		},
	}
	go func() {
		dec := json.NewDecoder(s2cR)
		for {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return
			}
			s.dispatchACP(raw)
		}
	}()

	if err := s.initializeACP(""); err != nil {
		t.Fatalf("initializeACP: %v", err)
	}
	s.stateMu.Lock()
	s.ready = true
	s.stateMu.Unlock()

	if !reflect.DeepEqual(learnedLevels, []string{"low", "high", "xhigh"}) {
		t.Fatalf("learnedLevels = %v", learnedLevels)
	}
	if s.GetModelDisplayName() != "Gemini 4 Neon" {
		t.Fatalf("GetModelDisplayName = %q, want Gemini 4 Neon", s.GetModelDisplayName())
	}

	// Live model switch with combined ID splits into model + thought_level.
	if !s.SetLiveModel("claude-opus-5-5-xhigh") {
		t.Fatal("SetLiveModel(claude-opus-5-5-xhigh) = false")
	}
	if s.GetModelDisplayName() != "Claude Opus 5.5" || s.GetReasoningEffort() != "xhigh" {
		t.Fatalf("after live model: display=%q effort=%q", s.GetModelDisplayName(), s.GetReasoningEffort())
	}

	// Live mode switch works for ACP-native modes, declines yolo so process restarts.
	if !s.SetLiveMode("accept-edits") {
		t.Fatal("SetLiveMode(accept-edits) = false")
	}
	if s.SetLiveMode("yolo") {
		t.Fatal("SetLiveMode(yolo) = true, want false (requires process flag)")
	}

	mu.Lock()
	gotCfg := append([]string(nil), configCalls...)
	gotModes := append([]string(nil), modeCalls...)
	mu.Unlock()
	if !strings.Contains(strings.Join(gotCfg, ","), "model=claude-opus-5-5") ||
		!strings.Contains(strings.Join(gotCfg, ","), "thought_level=xhigh") {
		t.Fatalf("unexpected config calls: %v", gotCfg)
	}
	if !strings.Contains(strings.Join(gotModes, ","), "accept-edits") {
		t.Fatalf("unexpected mode calls: %v", gotModes)
	}

	// Idle SteerUserInput returns (false, nil).
	if steered, err := s.SteerUserInput("idle"); err != nil || steered {
		t.Fatalf("idle SteerUserInput = (%v, %v), want (false, nil)", steered, err)
	}

	// Trigger prompt → allowed tool auto-approves, elicitation emits AskUserQuestion.
	if err := s.Send("deploy", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case optID := <-permAutoDone:
		if optID != "opt-allow" {
			t.Fatalf("auto-approved optionId = %q, want opt-allow", optID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for allowed tool auto-approval")
	}

	select {
	case ev := <-s.Events():
		if ev.Type != core.EventPermissionRequest || ev.ToolName != "AskUserQuestion" || len(ev.Questions) != 1 {
			t.Fatalf("unexpected event: %+v", ev)
		}
		if err := s.RespondPermission(ev.RequestID, core.PermissionResult{
			Behavior:     "allow",
			UpdatedInput: map[string]any{"answers": map[string]any{"Which environment?": "Production"}},
		}); err != nil {
			t.Fatalf("RespondPermission(elicitation): %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AskUserQuestion event")
	}

	select {
	case ev := <-s.Events():
		if ev.Type != core.EventResult || !ev.Done {
			t.Fatalf("got event %+v, want EventResult", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for turn result")
	}

	mu.Lock()
	gotElicit := elicitResp
	mu.Unlock()
	content, _ := gotElicit["content"].(map[string]any)
	if gotElicit["action"] != "accept" || content["target"] != "prod" {
		t.Fatalf("elicitation response = %#v, want action=accept target=prod", gotElicit)
	}
}

func TestAgyACPIdleTimeoutExtendsOnProgressAndHonorsExplicitCap(t *testing.T) {
	origDefault := agyACPDefaultTurnTimeout
	if origDefault < 2*time.Hour {
		t.Fatalf("agyACPDefaultTurnTimeout = %v, want >= 2h to avoid killing long background waits", origDefault)
	}
	agyACPDefaultTurnTimeout = 120 * time.Millisecond
	t.Cleanup(func() { agyACPDefaultTurnTimeout = origDefault })

	runScenario := func(t *testing.T, explicitTimeout time.Duration, emitProgress bool) (gotResult, gotTimeoutErr bool) {
		t.Helper()
		c2sR, c2sW := io.Pipe()
		s2cR, s2cW := io.Pipe()
		defer c2sR.Close()
		defer c2sW.Close()
		defer s2cR.Close()
		defer s2cW.Close()

		var writeMu sync.Mutex
		go func() {
			dec := json.NewDecoder(c2sR)
			enc := json.NewEncoder(s2cW)
			writeMsg := func(v any) {
				writeMu.Lock()
				defer writeMu.Unlock()
				_ = enc.Encode(v)
			}
			for {
				var msg struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if err := dec.Decode(&msg); err != nil {
					return
				}
				switch msg.Method {
				case "initialize":
					writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": 1}})
				case "session/new":
					writeMsg(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"sessionId": "idle-test"}})
				case "session/prompt":
					go func(promptID json.RawMessage) {
						if emitProgress {
							// Total runtime ~280ms (> 2x 120ms default idle timeout), with updates every 40ms.
							for i := 0; i < 7; i++ {
								time.Sleep(40 * time.Millisecond)
								writeMsg(map[string]any{
									"jsonrpc": "2.0",
									"method":  "session/update",
									"params": map[string]any{
										"sessionId": "idle-test",
										"update": map[string]any{
											"sessionUpdate": "agent_thought_chunk",
											"content":       map[string]any{"type": "text", "text": "step "},
										},
									},
								})
							}
							writeMsg(map[string]any{"jsonrpc": "2.0", "id": promptID, "result": map[string]any{"stopReason": "end_turn"}})
						}
					}(msg.ID)
				}
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		s := &agyACPSession{
			antigravitySession: newAntigravitySessionState(ctx, "agy", nil, t.TempDir(), "", "yolo", "", nil, explicitTimeout),
			stdin:              c2sW,
			waiters:            make(map[string]chan agyACPReply),
			prompts:            make(map[string]*agyACPPrompt),
			permissions:        make(map[string]agyACPPermission),
			elicitations:       make(map[string]*agyElicitationState),
			modelDisplayNames:  make(map[string]string),
		}
		go func() {
			dec := json.NewDecoder(s2cR)
			for {
				var raw json.RawMessage
				if err := dec.Decode(&raw); err != nil {
					return
				}
				s.dispatchACP(raw)
			}
		}()

		if err := s.initializeACP(""); err != nil {
			t.Fatalf("initializeACP: %v", err)
		}
		s.stateMu.Lock()
		s.ready = true
		s.stateMu.Unlock()

		if err := s.Send("long task", "", nil, nil); err != nil {
			t.Fatalf("Send: %v", err)
		}
		deadline := time.After(2 * time.Second)
		for {
			select {
			case ev := <-s.Events():
				if ev.Type == core.EventError && ev.Error != nil && strings.Contains(ev.Error.Error(), "timed out") {
					gotTimeoutErr = true
				}
				if ev.Type == core.EventResult && ev.Done {
					gotResult = true
					return gotResult, gotTimeoutErr
				}
			case <-deadline:
				t.Fatal("timed out waiting for EventResult")
			}
		}
	}

	t.Run("default_idle_timeout_extends_on_progress", func(t *testing.T) {
		gotResult, gotTimeoutErr := runScenario(t, 0, true)
		if !gotResult || gotTimeoutErr {
			t.Fatalf("active long turn should succeed via idle sliding window; gotResult=%v gotTimeoutErr=%v", gotResult, gotTimeoutErr)
		}
	})

	t.Run("default_idle_timeout_fires_when_silent", func(t *testing.T) {
		gotResult, gotTimeoutErr := runScenario(t, 0, false)
		if !gotResult || !gotTimeoutErr {
			t.Fatalf("silent hung turn should time out; gotResult=%v gotTimeoutErr=%v", gotResult, gotTimeoutErr)
		}
	})

	t.Run("explicit_timeout_mins_remains_hard_cap", func(t *testing.T) {
		gotResult, gotTimeoutErr := runScenario(t, 120*time.Millisecond, true)
		if !gotResult || !gotTimeoutErr {
			t.Fatalf("explicit timeout_mins must enforce hard total cap; gotResult=%v gotTimeoutErr=%v", gotResult, gotTimeoutErr)
		}
	})
}
