package cursor

import (
	"context"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func shortTestContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	timeout := 30 * time.Second
	if deadline, ok := t.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			timeout = 100 * time.Millisecond
		} else if remaining < timeout {
			timeout = remaining
		}
	}
	return context.WithTimeout(context.Background(), timeout)
}

func requireWorkingAgentCLI(t *testing.T) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Skip("skipping agent CLI test in CI (no real cursor agent available)")
	}
	if os.Getenv("SKIP_REAL_AGENT_CLI") != "" {
		t.Skip("skipping real agent CLI test (SKIP_REAL_AGENT_CLI is set)")
	}
	if _, err := exec.LookPath("agent"); err != nil {
		t.Skip("agent CLI not in PATH")
	}
	ctx, cancel := shortTestContext(t)
	defer cancel()

	out, err := exec.CommandContext(ctx, "agent", "models").CombinedOutput()
	if err != nil {
		t.Skipf("agent CLI is not runnable in this environment: %v (%s)", err, strings.TrimSpace(string(out)))
	}
}

func TestFetchModelsFromAgentCLI(t *testing.T) {
	ctx, cancel := shortTestContext(t)
	defer cancel()
	requireWorkingAgentCLI(t)

	models := fetchModelsFromAgentCLI(ctx, "agent", nil)
	if len(models) == 0 {
		t.Fatal("expected models from agent models, got none")
	}

	// Verify format: each model has non-empty Name
	for i, m := range models {
		if m.Name == "" {
			t.Errorf("models[%d].Name is empty", i)
		}
	}
	// 运行 go test -v 时可见
	t.Logf("fetched %d models:", len(models))
	for i, m := range models {
		t.Logf("  %2d. %s - %s", i+1, m.Name, m.Desc)
	}
}

func TestFetchModelsFromAgentCLI_FailsGracefully(t *testing.T) {
	ctx, cancel := shortTestContext(t)
	defer cancel()
	models := fetchModelsFromAgentCLI(ctx, "nonexistent-agent-xyz", nil)
	if len(models) != 0 {
		t.Errorf("expected empty when command fails, got %d models", len(models))
	}
}

func TestAvailableModels_DoesNotInventFallbackModels(t *testing.T) {
	ctx, cancel := shortTestContext(t)
	defer cancel()
	a := &Agent{cmd: "nonexistent-cmd-that-will-fail"}
	models := a.AvailableModels(ctx)
	// This fork always keeps Cursor's built-in "auto" choice available so the
	// /model card still has a usable entry when CLI discovery fails. It must
	// not guess concrete model ids the way the old fallback list did.
	if len(models) != 1 || models[0].Name != "auto" {
		t.Fatalf("a failed CLI lookup must only offer the built-in auto model: %v", models)
	}
	for _, stale := range []string{
		"claude-sonnet-4-20250514", "claude-opus-4-20250514", "gpt-4o",
		"gemini-2.5-pro", "cursor-small",
	} {
		for _, m := range models {
			if m.Name == stale {
				t.Fatalf("failed CLI lookup invented %q: %v", stale, models)
			}
		}
	}
}

func TestAvailableModels_FetchFromAgent(t *testing.T) {
	requireWorkingAgentCLI(t)
	ctx, cancel := shortTestContext(t)
	defer cancel()

	a := &Agent{cmd: "agent"}
	models := a.AvailableModels(ctx)
	if len(models) == 0 {
		t.Fatal("expected models from agent models, got none")
	}

	t.Logf("AvailableModels returned %d models:", len(models))
	for i, m := range models {
		t.Logf("  %2d. %s - %s", i+1, m.Name, m.Desc)
	}

	// Should have real models like gpt-5.3-codex, opus-4.6-thinking, etc.
	hasCodex := false
	for _, m := range models {
		if m.Name == "gpt-5.3-codex" || m.Name == "opus-4.6-thinking" || m.Name == "auto" {
			hasCodex = true
			break
		}
	}
	if !hasCodex {
		t.Logf("models: %v", models)
		t.Log("agent models returned models but none of the expected ones (gpt-5.3-codex, opus-4.6-thinking, auto) - may be OK if CLI output format changed")
	}
}

func TestWorkspaceAgentOptions_RoundTripsConfiguredOptions(t *testing.T) {
	raw, err := New(map[string]any{
		"cmd": []string{"go", "wrapper arg", "--stdio"}, "env": map[string]string{"CONFIG_ONLY": "a=b"},
		"mode": "plan", "model": "custom", "reasoning_effort": "high", "work_dir": t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	parent := raw.(*Agent)
	parent.SetSessionEnv([]string{"TRANSIENT=omit"})
	snapshotter, ok := raw.(core.WorkspaceAgentOptionSnapshotter)
	if !ok {
		t.Fatal("cursor does not snapshot workspace options")
	}
	opts := snapshotter.WorkspaceAgentOptions()
	opts["work_dir"] = t.TempDir()
	childRaw, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	child := childRaw.(*Agent)
	if child.cmd != parent.cmd || !reflect.DeepEqual(child.cliExtraArgs, parent.cliExtraArgs) || !reflect.DeepEqual(child.configEnv, parent.configEnv) || child.mode != "plan" || child.model != "custom" || child.reasoningEffort != "high" {
		t.Fatalf("workspace clone lost options: %#v", opts)
	}
	if len(child.sessionEnv) != 0 {
		t.Fatal("snapshot included session env")
	}
	opts["cmd"].([]string)[1] = "changed"
	if parent.cliExtraArgs[0] != "wrapper arg" {
		t.Fatal("snapshot aliases parent args")
	}
}

func TestGetModel_ExplicitModelOfferedByProviderWins(t *testing.T) {
	a := &Agent{
		model: "aiapi/gpt-5.6-sol",
		providers: []core.ProviderConfig{{
			Name:   "aiapi",
			Model:  "aiapi/deepseek-v4.1-flash",
			Models: []core.ModelOption{{Name: "aiapi/gpt-5.6-sol"}},
		}},
		activeIdx: 0,
	}
	if got := a.GetModel(); got != "aiapi/gpt-5.6-sol" {
		t.Fatalf("GetModel() = %q, want %q", got, "aiapi/gpt-5.6-sol")
	}
}
