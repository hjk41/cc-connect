package claudecode

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// The agent delegates inference to Claude Code. A local no-op executable checks
// that the selected model and provider reach that process without any inference.
func TestMiniMaxModelHandoffPreservesExplicitSelection(t *testing.T) {
	for _, model := range []string{"MiniMax-M4", "MiniMax-M3.1-Flash", "MiniMax-M3", "MiniMax-M2.7", "saved-custom-model", "claude-sonnet-4"} {
		t.Run(model, func(t *testing.T) {
			a := &Agent{
				cmd: os.Args[0], workDir: t.TempDir(), model: "agent-default", mode: "default",
				// The test binary doubles as a cross-platform stub: it reads
				// stdin until EOF and exits, so the assertion below can inspect
				// the subprocess arguments without depending on /bin/echo.
				cliExtraArgs: []string{"-test.run=TestHelperProcess", "--", "stdin-eof-exit"},
				sessionEnv:   []string{"GO_WANT_HELPER_PROCESS=1"},
				providers:    []core.ProviderConfig{{Name: "minimax", BaseURL: "https://api.minimax.io/anthropic", APIKey: "mock-key", Model: model}},
				activeIdx:    0,
			}
			env := envSliceToMap(a.providerEnvLocked())
			if env["ANTHROPIC_MODEL"] != model || env["ANTHROPIC_BASE_URL"] != "https://api.minimax.io/anthropic" || env["ANTHROPIC_AUTH_TOKEN"] != "mock-key" {
				t.Fatalf("provider handoff changed: %v", env)
			}
			if a.proxyLocalURL != "" {
				t.Fatal("ordinary preset unexpectedly enabled a thinking rewrite proxy")
			}
			session, err := a.StartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := session.Close(); err != nil {
					t.Errorf("close mock session: %v", err)
				}
			})
			cs := session.(*claudeSession)
			if model == "MiniMax-M4" && !strings.Contains(strings.Join(cs.cmd.Args, " "), "--effort max") {
				t.Fatalf("M4 default effort missing from subprocess: %v", cs.cmd.Args)
			}
			if !strings.Contains(strings.Join(cs.cmd.Args, " "), "--model "+model) {
				t.Fatalf("selected model missing from subprocess: %v", cs.cmd.Args)
			}
		})
	}
}

func TestMiniMaxM4OverrideUsesEffectiveModelForEffort(t *testing.T) {
	a := &Agent{
		cmd: os.Args[0], workDir: t.TempDir(), model: "MiniMax-M4", mode: "default", activeIdx: 0,
		cliExtraArgs: []string{"-test.run=TestHelperProcess", "--", "stdin-eof-exit"},
		sessionEnv:   []string{"GO_WANT_HELPER_PROCESS=1"},
		providers: []core.ProviderConfig{{
			Name: "minimax", BaseURL: "https://api.minimax.io/anthropic", APIKey: "mock-key", Model: "MiniMax-M3",
			Models: []core.ModelOption{{Name: "MiniMax-M3"}, {Name: "MiniMax-M4"}},
		}},
	}
	if got := a.GetModel(); got != "MiniMax-M4" {
		t.Fatalf("effective model = %q, want MiniMax-M4", got)
	}
	if got := a.GetReasoningEffort(); got != "max" {
		t.Fatalf("M4 override effective effort = %q, want max", got)
	}
	session, err := a.StartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	cs := session.(*claudeSession)
	args := strings.Join(cs.cmd.Args, " ")
	if !strings.Contains(args, "--effort max") {
		t.Fatalf("M4 override default effort missing from subprocess: %v", cs.cmd.Args)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	saved := "low"
	a.SetReasoningEffort(saved)
	a.SetModel("MiniMax-M3")
	if got := a.GetReasoningEffort(); got != saved {
		t.Fatalf("switching model changed saved effort to %q", got)
	}
	a.SetModel("MiniMax-M4")
	a.SetActiveProvider("")
	if got := a.GetReasoningEffort(); got != saved {
		t.Fatalf("switching provider changed saved effort to %q", got)
	}
}
