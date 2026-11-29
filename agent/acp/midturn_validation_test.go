package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestMidTurnPrompt_FactoryPromptWhileRunningAndSteer(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer c2sR.Close()
	defer c2sW.Close()
	defer s2cR.Close()
	defer s2cW.Close()

	var (
		mu             sync.Mutex
		outerPromptID  json.RawMessage
		midTurnPrompt  string
		midTurnArrived = make(chan struct{}, 1)
		releaseOuter   = make(chan struct{})
	)

	// Fake ACP server supporting _meta.factory.promptWhileRunning.
	go func() {
		dec := json.NewDecoder(c2sR)
		enc := json.NewEncoder(s2cW)
		writeMsg := func(v any) {
			mu.Lock()
			defer mu.Unlock()
			_ = enc.Encode(v)
		}
		for {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := dec.Decode(&req); err != nil {
				return
			}
			switch req.Method {
			case "initialize":
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": 1,
						"agentCapabilities": map[string]any{
							"loadSession": true,
							"_meta": map[string]any{
								"factory": map[string]any{
									"promptWhileRunning": true,
								},
							},
						},
					},
				})
			case "session/new":
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"sessionId": "sess-midturn",
					},
				})
			case "session/prompt":
				var p struct {
					Prompt []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				}
				_ = json.Unmarshal(req.Params, &p)
				text := ""
				if len(p.Prompt) > 0 {
					text = p.Prompt[0].Text
				}
				if text == "outer turn" {
					mu.Lock()
					outerPromptID = req.ID
					mu.Unlock()
					go func(id json.RawMessage) {
						<-releaseOuter
						writeMsg(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}(req.ID)
				} else {
					mu.Lock()
					midTurnPrompt = text
					mu.Unlock()
					select {
					case midTurnArrived <- struct{}{}:
					default:
					}
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
				}
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &acpSession{
		workDir:       t.TempDir(),
		events:        make(chan core.Event, 32),
		ctx:           ctx,
		cancel:        cancel,
		permByID:      make(map[string]permState),
		askByID:       make(map[string]cursorAskQuestionState),
		planByID:      make(map[string]json.RawMessage),
		toolInputByID: make(map[string]string),
		toolNameByID:  make(map[toolCallKey]string),
		updateNotify:  make(chan struct{}, 1),
	}
	s.alive.Store(true)
	s.tr = newTransport(s2cR, c2sW, s.onNotification, s.onServerRequest)
	go s.tr.readLoop(ctx)

	if err := s.handshake("", ""); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if !s.midTurnSupported.Load() {
		t.Fatalf("expected midTurnSupported=true from _meta.factory.promptWhileRunning")
	}

	// Idle SteerUserInput must return (false, nil) to let engine use normal Send.
	steered, err := s.SteerUserInput("idle input")
	if err != nil || steered {
		t.Fatalf("idle SteerUserInput = (%v, %v), want (false, nil)", steered, err)
	}

	// Start outer turn in background.
	outerDone := make(chan error, 1)
	go func() {
		outerDone <- s.Send("outer turn", "", nil, nil)
	}()

	// Wait until outer turn is in flight.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		started := len(outerPromptID) > 0
		mu.Unlock()
		if started && s.promptInFlight.Load() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Mid-turn SteerUserInput succeeds concurrently without emitting EventResult.
	steered, err = s.SteerUserInput("steer answer")
	if err != nil || !steered {
		t.Fatalf("SteerUserInput during active turn = (%v, %v), want (true, nil)", steered, err)
	}
	select {
	case <-midTurnArrived:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for mid-turn steer prompt on server")
	}

	// 2. /ps uses Send() while turn is active; must also inject concurrently.
	if err := s.Send("ps supplement", "", nil, nil); err != nil {
		t.Fatalf("mid-turn Send (/ps) failed: %v", err)
	}
	mu.Lock()
	gotMid := midTurnPrompt
	mu.Unlock()
	if gotMid != "ps supplement" {
		t.Fatalf("last mid-turn prompt = %q, want %q", gotMid, "ps supplement")
	}

	// Verify no premature EventResult was emitted while outer turn is still running.
	select {
	case ev := <-s.events:
		if ev.Type == core.EventResult {
			t.Fatalf("unexpected premature EventResult before outer turn finished")
		}
	default:
	}

	// 3. Pending interactive permission must reject mid-turn injection safely.
	s.permMu.Lock()
	s.permByID["perm-1"] = permState{}
	s.permMu.Unlock()
	if _, err := s.SteerUserInput("blocked"); err == nil {
		t.Fatal("expected mid-turn steer to fail while permission is pending")
	}
	s.permMu.Lock()
	delete(s.permByID, "perm-1")
	s.permMu.Unlock()

	// Finish outer turn and confirm exactly one EventResult arrives.
	close(releaseOuter)
	if err := <-outerDone; err != nil {
		t.Fatalf("outer Send failed: %v", err)
	}
	select {
	case ev := <-s.events:
		if ev.Type != core.EventResult || !ev.Done {
			t.Fatalf("got event %+v, want terminal EventResult", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for outer EventResult")
	}
}

func TestValidateModel(t *testing.T) {
	a := &Agent{
		configuredModels: []core.ModelOption{
			{Name: "gemini-4-neon", Desc: "Gemini 4 Neon", Alias: "neon"},
			{Name: "claude-opus-5-5", Desc: "Claude Opus 5.5"},
		},
		modesCache: []core.PermissionModeInfo{
			{Key: "auto-high", Name: "Auto (High)"},
		},
		ModelValueResolver: func(input string, optionValues []string) (string, string) {
			if input == "gemini-4-neon-high" {
				return "gemini-4-neon", "high"
			}
			return "", ""
		},
	}

	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{input: "gemini-4-neon", want: "gemini-4-neon"},
		{input: "GEMINI-4-NEON", want: "gemini-4-neon"},
		{input: "neon", want: "gemini-4-neon"},
		{input: "Claude Opus 5.5", want: "claude-opus-5-5"},
		{input: "gemini-4-neon-high", want: "gemini-4-neon-high"},
		{input: "auto-high", wantErr: true},
		{input: "does-not-exist", wantErr: true},
		{input: "   ", wantErr: true},
	}

	for _, tt := range tests {
		got, err := a.ValidateModel(context.Background(), tt.input)
		if tt.wantErr {
			if !errors.Is(err, core.ErrUnknownModel) {
				t.Errorf("ValidateModel(%q) err = %v, want core.ErrUnknownModel", tt.input, err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("ValidateModel(%q) = (%q, %v), want (%q, nil)", tt.input, got, err, tt.want)
		}
	}

	// Empty catalog (e.g. cold agent with no probe result) allows free-form IDs.
	cold := &Agent{modelsProbed: true}
	got, err := cold.ValidateModel(context.Background(), "custom-model")
	if err != nil || got != "custom-model" {
		t.Fatalf("cold ValidateModel = (%q, %v), want (custom-model, nil)", got, err)
	}
}

func TestValidateMode(t *testing.T) {
	a := &Agent{
		modeAliases: map[string]string{"yolo": "auto-high"},
		modesCache: []core.PermissionModeInfo{
			{Key: "normal", Name: "Auto (Off)"},
			{Key: "auto-high", Name: "Auto (High)"},
		},
	}

	if err := a.ValidateMode("auto-high"); err != nil {
		t.Fatalf("ValidateMode(auto-high) = %v, want nil", err)
	}
	if err := a.ValidateMode("yolo"); err != nil {
		t.Fatalf("ValidateMode(yolo alias) = %v, want nil", err)
	}
	if err := a.ValidateMode("not-a-mode"); err == nil || !strings.Contains(err.Error(), "unknown permission mode") {
		t.Fatalf("ValidateMode(not-a-mode) = %v, want unknown mode error", err)
	}
	if err := a.ValidateMode("   "); err == nil {
		t.Fatal("ValidateMode(empty) = nil, want error")
	}

	// Before first handshake (empty modesCache), non-empty modes pass through.
	cold := &Agent{}
	if err := cold.ValidateMode("spec"); err != nil {
		t.Fatalf("cold ValidateMode(spec) = %v, want nil", err)
	}
}

func TestFactoryDirsAndGlobalMemory(t *testing.T) {
	workDir := t.TempDir()
	fakeFactoryHome := filepath.Join(t.TempDir(), ".factory")
	origFactoryHome := factoryHomeDir
	factoryHomeDir = func() string { return fakeFactoryHome }
	t.Cleanup(func() { factoryHomeDir = origFactoryHome })

	droid := &Agent{cmd: "/Users/hct/.local/bin/droid", workDir: workDir}
	cmdDirs := droid.CommandDirs()
	if len(cmdDirs) != 2 || cmdDirs[0] != filepath.Join(workDir, ".factory", "commands") || cmdDirs[1] != filepath.Join(fakeFactoryHome, "commands") {
		t.Fatalf("droid CommandDirs = %v", cmdDirs)
	}
	skillDirs := droid.SkillDirs()
	if len(skillDirs) < 3 || skillDirs[0] != filepath.Join(workDir, ".factory", "skills") || skillDirs[1] != filepath.Join(fakeFactoryHome, "skills") {
		t.Fatalf("droid SkillDirs = %v", skillDirs)
	}
	if got := droid.GlobalMemoryFile(); got != filepath.Join(fakeFactoryHome, "AGENTS.md") {
		t.Fatalf("droid GlobalMemoryFile = %q", got)
	}

	generic := &Agent{cmd: "/usr/local/bin/other-acp", workDir: workDir}
	if got := generic.CommandDirs(); len(got) != 0 {
		t.Fatalf("generic CommandDirs = %v, want empty", got)
	}
	if got := generic.GlobalMemoryFile(); got != "" {
		t.Fatalf("generic GlobalMemoryFile = %q, want empty", got)
	}
	if got := generic.SkillDirs(); len(got) == 0 || got[0] != filepath.Join(workDir, ".agents", "skills") {
		t.Fatalf("generic SkillDirs = %v", got)
	}
}
