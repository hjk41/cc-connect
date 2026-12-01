package devin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestDevinTextFilter_StreamingCitationsAndRefCleanup(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()

	deck := filepath.Join(workDir, "deck.pptx")
	chart := filepath.Join(workDir, "sub", "chart.png")
	secret := filepath.Join(outsideDir, "secret.txt")
	if err := os.MkdirAll(filepath.Dir(chart), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{deck, chart, secret} {
		if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	escapeLink := filepath.Join(workDir, "escape.txt")
	_ = os.Symlink(secret, escapeLink)

	filter := newDevinTextFilter(workDir)
	stream := []string{
		"Checked <ref_snip",
		`pet file="/Users/hct/cc-connect/core/engine.go" lines="10-20" /> and `,
		`[citations.go](file:///Users/hct/cc-connect/agent/codex/citations.go).` + "\n",
		"Generated :devin-file-cit",
		`ation{path="` + deck + `" purpose="output"} and `,
		`:devin-file-citation{path="sub/chart.png" purpose="output"} and `,
		`:devin-file-citation{path="` + deck + `" purpose="output"} and `,
		`:devin-file-citation{path="` + secret + `" purpose="output"} and `,
		`:devin-file-citation{path="` + escapeLink + `" purpose="output"} and `,
		`:devin-file-citation{path="` + deck + `" purpose="source"}.`,
	}

	var out strings.Builder
	for _, ch := range stream {
		out.WriteString(filter.Push(ch))
	}
	tail, attachments := filter.Flush()
	out.WriteString(tail)
	got := out.String()

	if strings.Contains(got, "<ref_") || strings.Contains(got, "file:///") || strings.Contains(got, "-file-citation{") {
		t.Fatalf("raw markup leaked into output: %q", got)
	}
	if !strings.Contains(got, "`engine.go:10-20`") || !strings.Contains(got, "`citations.go`") || !strings.Contains(got, "`deck.pptx`") {
		t.Fatalf("cleaned labels missing in %q", got)
	}

	wantDeck, _ := filepath.EvalSymlinks(deck)
	wantChart, _ := filepath.EvalSymlinks(chart)
	want := []string{wantDeck, wantChart}
	if !reflect.DeepEqual(attachments, want) {
		t.Fatalf("attachments = %#v, want %#v", attachments, want)
	}
}

func TestSystemPromptSupporter_AndPluginSkillsAndCommandDirs(t *testing.T) {
	if _, err := exec.LookPath("true"); err != nil {
		t.Skip("true not in PATH")
	}
	work := t.TempDir()
	xdgConfig := filepath.Join(t.TempDir(), "xdg-config")
	xdgData := filepath.Join(t.TempDir(), "xdg-data")

	pluginSkillDir := filepath.Join(xdgData, "devin", "cli", "plugins", "cache", "org-pack", "0.1.0", "skills")
	if err := os.MkdirAll(filepath.Join(pluginSkillDir, "playbook"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, ".claude", "skills", "lint"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, ".devin", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(xdgConfig, "devin", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}

	raw, err := New(map[string]any{
		"command":  "true",
		"work_dir": work,
		"language": "zh",
		"env": map[string]string{
			"XDG_CONFIG_HOME": xdgConfig,
			"XDG_DATA_HOME":   xdgData,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	agent := raw.(*Agent)
	if !agent.HasSystemPromptSupport() {
		t.Fatal("HasSystemPromptSupport() = false, want true")
	}
	if !strings.Contains(agent.SystemPrompt, ":devin-file-citation{") || !strings.Contains(agent.SystemPrompt, "cc-connect send") {
		t.Fatalf("SystemPrompt missing expected guidance: %q", agent.SystemPrompt)
	}
	if !agent.SoftPreemptMidTurn {
		t.Fatal("SoftPreemptMidTurn = false, want true")
	}

	skills := strings.Join(agent.SkillDirs(), "\n")
	if !strings.Contains(skills, filepath.Clean(pluginSkillDir)) {
		t.Fatalf("plugin skills missing from SkillDirs: %s", skills)
	}
	if !strings.Contains(skills, filepath.Join(agent.absWorkDir(), ".claude", "skills")) {
		t.Fatalf(".claude/skills missing from SkillDirs: %s", skills)
	}

	cmds := strings.Join(agent.CommandDirs(), "\n")
	if !strings.Contains(cmds, filepath.Join(agent.absWorkDir(), ".devin", "commands")) {
		t.Fatalf(".devin/commands missing from CommandDirs: %s", cmds)
	}
	if !strings.Contains(cmds, filepath.Join(xdgConfig, "devin", "commands")) {
		t.Fatalf("xdg devin/commands missing from CommandDirs: %s", cmds)
	}
}

func TestProviderSwitcher_RefusalFallback_AndWorkspaceSnapshot(t *testing.T) {
	if _, err := exec.LookPath("true"); err != nil {
		t.Skip("true not in PATH")
	}
	raw, err := New(map[string]any{
		"command":          "true",
		"refusal_fallback": "sonnet, gpt-6-sol",
		"providers": []core.ProviderConfig{
			{
				Name:   "enterprise",
				APIKey: "wk_ent_test",
				Model:  "claude-opus-5-5-high",
				Models: []core.ModelOption{{Name: "claude-opus-5-5-high", Desc: "Opus"}},
				Env:    map[string]string{"CUSTOM_ENDPOINT": "https://ent.example"},
			},
			{
				Name:  "personal",
				Model: "swe-2-high",
			},
		},
		"active_provider": "enterprise",
	})
	if err != nil {
		t.Fatal(err)
	}
	agent := raw.(*Agent)

	if got := agent.GetModel(); got != "claude-opus-5-5-high" {
		t.Fatalf("GetModel() = %q, want provider default", got)
	}
	models := agent.AvailableModels(context.Background())
	if len(models) != 1 || models[0].Name != "claude-opus-5-5-high" {
		t.Fatalf("AvailableModels() = %#v, want provider models", models)
	}
	spawn := strings.Join(agent.spawnEnv(), "\n")
	for _, want := range []string{
		"DEVIN_REFUSAL_FALLBACK=sonnet,gpt-6-sol",
		"WINDSURF_API_KEY=wk_ent_test",
		"DEVIN_MODEL=claude-opus-5-5-high",
		"CUSTOM_ENDPOINT=https://ent.example",
	} {
		if !strings.Contains(spawn, want) {
			t.Fatalf("spawnEnv missing %q in:\n%s", want, spawn)
		}
	}

	// Pinning an explicit model must not mutate the provider's default model.
	agent.SetModel("swe-2-medium")
	if agent.GetModel() != "swe-2-medium" {
		t.Fatalf("pinned GetModel() = %q", agent.GetModel())
	}
	if agent.GetActiveProvider().Model != "claude-opus-5-5-high" {
		t.Fatalf("provider default mutated: %q", agent.GetActiveProvider().Model)
	}

	snap := agent.WorkspaceAgentOptions()
	clonedRaw, err := New(snap)
	if err != nil {
		t.Fatal(err)
	}
	cloned := clonedRaw.(*Agent)
	if cloned.GetActiveProvider() == nil || cloned.GetActiveProvider().Name != "enterprise" {
		t.Fatalf("cloned active provider = %#v", cloned.GetActiveProvider())
	}
	if !reflect.DeepEqual(cloned.refusalFallback, []string{"sonnet", "gpt-6-sol"}) {
		t.Fatalf("cloned refusalFallback = %#v", cloned.refusalFallback)
	}
}

func TestVendorEvents_AndDoctorChecks(t *testing.T) {
	if _, err := exec.LookPath("true"); err != nil {
		t.Skip("true not in PATH")
	}
	raw, err := New(map[string]any{
		"command":          "true",
		"refusal_fallback": []string{"claude-sonnet-5-5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	agent := raw.(*Agent)

	evs := agent.handleVendorNotification("_cognition.ai/connection_retry", json.RawMessage(`{"attempt":2,"maxAttempts":5,"cause":"timeout"}`))
	if len(evs) != 1 || evs[0].Type != core.EventThinking || !strings.Contains(evs[0].Content, "2/5") {
		t.Fatalf("connection_retry events = %#v", evs)
	}

	metaEvs := handleSessionUpdateMeta("s1", json.RawMessage(`{"update":{"_meta":{"cognition.ai/subagent_started":{"profile":"subagent_explore","label":"Search codebase"}}}}`))
	if len(metaEvs) != 1 || !strings.Contains(metaEvs[0].Content, "subagent_explore") {
		t.Fatalf("subagent_started events = %#v", metaEvs)
	}

	_ = agent.handleVendorNotification("_cognition.ai/turn_stats", json.RawMessage(`{"modelLabel":"Gemini 4 Carbon"}`))
	sw := agent.handleVendorNotification("_cognition.ai/turn_stats", json.RawMessage(`{"modelLabel":"Claude Sonnet 5.5"}`))
	if len(sw) != 1 || sw[0].Type != core.EventModelSwitch || sw[0].ModelSwitch == nil || sw[0].ModelSwitch.To != "Claude Sonnet 5.5" {
		t.Fatalf("model switch events = %#v", sw)
	}

	agent.SetDoctorRunner(func(context.Context, string, string, []string) ([]byte, error) {
		return []byte(`{
			"ok": false,
			"checks": [
				{"check": "custom subagent profiles", "status": "pass", "detail": "2 loaded"},
				{"check": "broken profile", "status": "warn", "detail": "bad frontmatter"}
			]
		}`), errors.New("exit status 1")
	})
	checks := agent.DoctorChecks(context.Background())
	if len(checks) != 2 || checks[0].Status != core.DoctorPass || checks[1].Status != core.DoctorWarn {
		t.Fatalf("DoctorChecks = %#v", checks)
	}
}
