package antigravity

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/internal/testutil"
)

func TestConfiguredModels_BoundaryConditions(t *testing.T) {
	a := &Agent{
		providers: []core.ProviderConfig{
			{Models: []core.ModelOption{{Name: "first"}}},
			{Models: []core.ModelOption{{Name: "second"}}},
		},
	}

	tests := []struct {
		name      string
		activeIdx int
		wantNil   bool
		wantName  string
	}{
		{name: "negative index", activeIdx: -1, wantNil: true},
		{name: "out of range", activeIdx: 2, wantNil: true},
		{name: "valid index", activeIdx: 1, wantName: "second"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a.activeIdx = tt.activeIdx
			got := a.configuredModels()
			if tt.wantNil {
				if got != nil {
					t.Fatalf("configuredModels() = %v, want nil", got)
				}
				return
			}
			if len(got) != 1 || got[0].Name != tt.wantName {
				t.Fatalf("configuredModels() = %v, want %q", got, tt.wantName)
			}
		})
	}
}

func TestGetModel_PrefersActiveProviderModel(t *testing.T) {
	a := &Agent{
		cmd:   writeFakeAgy(t, fakeAgyHelpNew, ""),
		model: "gemini-2.5-flash",
		providers: []core.ProviderConfig{
			{Name: "google", Model: "gemini-2.5-pro"},
		},
		activeIdx: 0,
	}

	if got := a.GetModel(); got != "gemini-2.5-pro" {
		t.Fatalf("GetModel() = %q, want gemini-2.5-pro", got)
	}
}

func TestParseCLIModelsOutput(t *testing.T) {
	raw := "" +
		"\r⠋ Fetching available models...\r\x1b[0mgemini-4-neon-high\tGemini 4 Neon (High)\r\n" +
		"gemini-4-carbon-high             Gemini 4 Carbon (High)\n" +
		"claude-opus-5-5-high\tClaude Opus 5.5 (High)\n" +
		"gemini-4-neon-high\tDuplicate Should Be Ignored\n" +
		"Usage: agy models [flags]\n" +
		"Fetching available models...\n" +
		"MODEL   DESCRIPTION\n" +
		"gpt-oss-120b-medium\n"

	got := parseCLIModelsOutput([]byte(raw))
	want := []core.ModelOption{
		{Name: "gemini-4-neon-high", Desc: "Gemini 4 Neon (High)"},
		{Name: "gemini-4-carbon-high", Desc: "Gemini 4 Carbon (High)"},
		{Name: "claude-opus-5-5-high", Desc: "Claude Opus 5.5 (High)"},
		{Name: "gpt-oss-120b-medium", Desc: ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCLIModelsOutput() =\n%#v\nwant:\n%#v", got, want)
	}
}

func TestAvailableModels_UsesCLIAndCaches(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	var calls atomic.Int32
	a := &Agent{
		cmd:       "agy",
		activeIdx: -1,
		modelsRunner: func(_ context.Context, _ string, _ []string, _ string, _ []string) ([]byte, error) {
			n := calls.Add(1)
			if n == 1 {
				return []byte("gemini-4-neon-high\tGemini 4 Neon (High)\nclaude-opus-5-5-high\tClaude Opus 5.5 (High)\n"), nil
			}
			return []byte("gemini-4-neon-xhigh\tGemini 4 Neon (XHigh)\n"), nil
		},
	}

	got := a.AvailableModels(context.Background())
	if len(got) != 2 || got[0].Name != "gemini-4-neon-high" || got[1].Name != "claude-opus-5-5-high" {
		t.Fatalf("first AvailableModels() = %#v", got)
	}

	// Second call within TTL must hit cache without re-running CLI.
	got2 := a.AvailableModels(context.Background())
	if !reflect.DeepEqual(got2, got) {
		t.Fatalf("cached AvailableModels() = %#v, want %#v", got2, got)
	}
	if calls.Load() != 1 {
		t.Fatalf("CLI runner calls = %d, want 1", calls.Load())
	}

	// Expire cache: stale models return immediately while background refresh updates cache.
	a.modelsMu.Lock()
	a.cachedModelsAt = time.Now().Add(-modelsCacheTTL - time.Minute)
	a.modelsMu.Unlock()

	stale := a.AvailableModels(context.Background())
	if !reflect.DeepEqual(stale, got) {
		t.Fatalf("stale-while-revalidate AvailableModels() = %#v, want %#v", stale, got)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		refreshed := a.AvailableModels(context.Background())
		if len(refreshed) == 1 && refreshed[0].Name == "gemini-4-neon-xhigh" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("cache did not refresh in background; calls=%d models=%#v", calls.Load(), a.AvailableModels(context.Background()))
}

func TestAvailableModels_ConfiguredModelsTakePrecedence(t *testing.T) {
	var calls atomic.Int32
	a := &Agent{
		cmd:       "agy",
		activeIdx: 0,
		providers: []core.ProviderConfig{
			{
				Name:   "custom",
				Models: []core.ModelOption{{Name: "custom-model", Desc: "Custom"}},
			},
		},
		modelsRunner: func(_ context.Context, _ string, _ []string, _ string, _ []string) ([]byte, error) {
			calls.Add(1)
			return []byte("gemini-4-neon-high\tGemini 4 Neon (High)\n"), nil
		},
	}

	got := a.AvailableModels(context.Background())
	if len(got) != 1 || got[0].Name != "custom-model" {
		t.Fatalf("AvailableModels() = %#v, want custom-model", got)
	}
	if calls.Load() != 0 {
		t.Fatalf("CLI runner should not be called when provider models are configured; calls=%d", calls.Load())
	}
}

func TestAvailableModels_FallsBackOnCLIErrorAndSlowTimeout(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	t.Run("cli_error_falls_back_to_defaults", func(t *testing.T) {
		a := &Agent{
			cmd:       "agy",
			activeIdx: -1,
			modelsRunner: func(_ context.Context, _ string, _ []string, _ string, _ []string) ([]byte, error) {
				return nil, errors.New("boom")
			},
		}
		got := a.AvailableModels(context.Background())
		if !reflect.DeepEqual(got, defaultAntigravityModels()) {
			t.Fatalf("AvailableModels() = %#v, want default fallback", got)
		}
	})

	t.Run("slow_cold_fetch_survives_short_caller_timeout", func(t *testing.T) {
		release := make(chan struct{})
		a := &Agent{
			cmd:       "agy",
			activeIdx: -1,
			modelsRunner: func(_ context.Context, _ string, _ []string, _ string, _ []string) ([]byte, error) {
				<-release
				return []byte("gemini-4-neon-high\tGemini 4 Neon (High)\n"), nil
			},
		}

		shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		got := a.AvailableModels(shortCtx)
		if !reflect.DeepEqual(got, defaultAntigravityModels()) {
			t.Fatalf("cold timeout AvailableModels() = %#v, want default fallback", got)
		}

		// Background fetch finishes after caller timed out, warming the cache for the next call.
		close(release)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			next := a.AvailableModels(context.Background())
			if len(next) == 1 && next[0].Name == "gemini-4-neon-high" {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("background fetch did not populate cache after caller timeout")
	})
}

func TestAvailableModels_ExecutesCLISubprocess(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	cmdPath := filepath.Join(t.TempDir(), "fake-agy.sh")
	script := `#!/bin/sh
if [ "$1" = "--flag" ] && [ "$2" = "models" ]; then
  printf 'Fetching available models...\n' >&2
  printf 'gemini-4-neon-high\tGemini 4 Neon (High)\n'
  printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\n'
  exit 0
fi
exit 1
`
	cmdPath = testutil.Shell(t, cmdPath, script)

	a := &Agent{
		cmd:          cmdPath,
		cliExtraArgs: []string{"--flag"},
		workDir:      t.TempDir(),
		activeIdx:    -1,
	}

	got := a.AvailableModels(context.Background())
	want := []core.ModelOption{
		{Name: "gemini-4-neon-high", Desc: "Gemini 4 Neon (High)"},
		{Name: "claude-sonnet-5-5-high", Desc: "Claude Sonnet 5.5 (High)"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AvailableModels() via subprocess = %#v, want %#v", got, want)
	}
}

func TestGetModel_EmptyWhenAgyCannotTakeModel(t *testing.T) {
	// Turns drop --model on this agy, so the configured model must not be
	// reported as the one in use.
	old := &Agent{cmd: writeFakeAgy(t, fakeAgyHelpOld, ""), model: "gemini-3.8-flash", activeIdx: -1}
	if got := old.GetModel(); got != "" {
		t.Fatalf("GetModel() on an agy without --model = %q, want empty", got)
	}
	failed := &Agent{cmd: writeFakeAgy(t, "", ""), model: "gemini-3.8-flash", activeIdx: -1}
	if got := failed.GetModel(); got != "" {
		t.Fatalf("GetModel() when the probe fails = %q, want empty", got)
	}
	supported := &Agent{cmd: writeFakeAgy(t, fakeAgyHelpNew, ""), model: "gemini-3.8-flash", activeIdx: -1}
	if got := supported.GetModel(); got != "gemini-3.8-flash" {
		t.Fatalf("GetModel() on an agy with --model = %q, want gemini-3.8-flash", got)
	}
}

func TestGetModel_NoProbeWithoutModel(t *testing.T) {
	script := writeFakeAgy(t, fakeAgyHelpNew, "")
	a := &Agent{cmd: script, activeIdx: -1}
	if got := a.GetModel(); got != "" {
		t.Fatalf("GetModel() = %q, want empty", got)
	}
	if probes := readLines(t, script+".probes"); len(probes) != 0 {
		t.Fatalf("agy --help ran %d times, want 0 when no model is configured", len(probes))
	}
}

func TestAgyModelFamilies_FollowCLIReasoningSupport(t *testing.T) {
	out := "Fetching available models...\n" +
		"gemini-3.8-flash-high\tGemini 3.8 Flash (High)\n" +
		"gemini-3.8-flash-low\tGemini 3.8 Flash (Low)\n" +
		"gemini-3.8-flash-ultra-high\tGemini 3.8 Flash (Ultra-High)\n" +
		"claude-sonnet-4-6\tClaude Sonnet 4.6 (Thinking)\n" +
		"gemini-pro-orchestrator-neon\tOrchestrator (Neon)\n" +
		"gemini-pro-orchestrator\tOrchestrator (Carbon)\n" +
		"unrelated-high\tUnrelated High\n" +
		"\n"
	models := parseAgyModels(out)
	legacy := parseAgyHelp("--model <model>")
	const current = "gemini-3.8-flash-ultra-high"
	unchanged := collapseAgyModelVariants(models, legacy.supportedEfforts(), current)
	if len(unchanged) != 7 || unchanged[0].Name != "gemini-3.8-flash-high" || unchanged[1].Name != "gemini-3.8-flash-low" {
		t.Fatalf("model variants should remain selectable without --effort, got %+v", unchanged)
	}

	modern := parseAgyHelp("--model <model>\n--effort Reasoning effort (low|high|ultra-high)")
	got := collapseAgyModelVariants(models, modern.supportedEfforts(), current)
	if len(got) != 5 {
		t.Fatalf("model families = %+v, want 5 models", got)
	}
	if got[0].Name != "gemini-3.8-flash" || got[0].Desc != "Gemini 3.8 Flash" {
		t.Fatalf("first model = %+v", got[0])
	}
	if got[0].CurrentVariantID != current {
		t.Fatalf("selected variant ID = %q, want %q", got[0].CurrentVariantID, current)
	}
	if got[1].Name != "claude-sonnet-4-6" || got[2].Name != "gemini-pro-orchestrator-neon" ||
		got[3].Name != "gemini-pro-orchestrator" || got[4].Name != "unrelated-high" {
		t.Fatalf("non-effort variants were changed: %+v", got[1:])
	}
}

func TestAvailableModels_UsesAgyModels(t *testing.T) {
	script := filepath.Join(t.TempDir(), "agy")
	body := "#!/bin/sh\n[ \"$1\" = models ] || exit 1\nprintf 'Fetching available models...\\nmodel-a\\tModel A\\n'\n"
	script = testutil.Shell(t, script, body)
	a := &Agent{cmd: script, activeIdx: -1}
	got := a.AvailableModels(context.Background())
	if len(got) != 1 || got[0].Name != "model-a" {
		t.Fatalf("AvailableModels = %+v, want model-a from agy", got)
	}
}

func TestAvailableModels_UsesAgyModelsThroughCmdPrefix(t *testing.T) {
	// cmd = ["<wrapper>", "<agy>"]: the binary is the wrapper and agy lives in the extra
	// args, so the listing must run "<wrapper> <agy> models", not "<wrapper> models".
	script := filepath.Join(t.TempDir(), "agy")
	body := "#!/bin/sh\n[ \"$1\" = models ] || exit 1\nprintf 'model-a\\tModel A\\n'\n"
	script = testutil.Shell(t, script, body)
	wrapper := testutil.Shell(t, filepath.Join(t.TempDir(), "wrapper"), "#!/bin/sh\nexec \"$@\"\n")
	a := &Agent{cmd: wrapper, cliExtraArgs: []string{script}, activeIdx: -1}
	got := a.AvailableModels(context.Background())
	if len(got) != 1 || got[0].Name != "model-a" {
		t.Fatalf("AvailableModels = %+v, want model-a from agy through the prefix", got)
	}
}

func TestAvailableModels_CollapsesEffortVariantsWhenCLISupportsEffort(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	script := filepath.Join(t.TempDir(), "agy")
	body := `#!/bin/sh
if [ "$1" = "--help" ]; then
  printf -- '  --model <model>\n  --effort Reasoning effort (low|high)\n'
  exit 0
fi
if [ "$1" = "models" ]; then
  printf 'gemini-3.8-flash-high\tGemini 3.8 Flash (High)\n'
  printf 'gemini-3.8-flash-low\tGemini 3.8 Flash (Low)\n'
  exit 0
fi
exit 1
`
	script = testutil.Shell(t, script, body)
	a := &Agent{
		cmd:       script,
		model:     "gemini-3.8-flash-high",
		activeIdx: -1,
		acpPool:   newAgyACPProcessPool(),
	}
	got := a.AvailableModels(context.Background())
	want := []core.ModelOption{
		{Name: "gemini-3.8-flash", Desc: "Gemini 3.8 Flash", CurrentVariantID: "gemini-3.8-flash-high"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AvailableModels = %+v, want %+v", got, want)
	}
}

func TestReasoningEffort(t *testing.T) {
	script := writeFakeAgy(t, "  --effort <low|medium|high>  Reasoning effort\n", "")
	a := &Agent{cmd: script, activeIdx: -1}
	a.SetReasoningEffort("HIGH")
	if got := a.GetReasoningEffort(); got != "high" {
		t.Fatalf("effort = %q, want high", got)
	}
	a.SetReasoningEffort("bogus")
	if got := a.GetReasoningEffort(); got != "" {
		t.Fatalf("effort = %q, want empty for unknown value", got)
	}
}

func TestAgyACPInitMetadataFeedsSharedModelCacheAcrossWorkspaces(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	// Use an isolated pool and a failing binary so any unexpected `agy models`
	// subprocess invocation fails instead of masking a cache hit.
	pool := newAgyACPProcessPool()
	failingCmd := testutil.Shell(t, filepath.Join(t.TempDir(), "failing-agy"), "#!/bin/sh\nexit 1\n")

	sess := newUnitAgyACPSession()
	defer sess.cancel()
	sess.absorbInitMetadata(
		&struct {
			CurrentModelID  string `json:"currentModelId"`
			AvailableModels []struct {
				ModelID string `json:"modelId"`
				Name    string `json:"name"`
			} `json:"availableModels"`
		}{
			CurrentModelID: "gemini-4-carbon-high",
			AvailableModels: []struct {
				ModelID string `json:"modelId"`
				Name    string `json:"name"`
			}{
				{ModelID: "gemini-4-neon-xhigh", Name: "Gemini 4 Neon (XHigh)"},
				{ModelID: "gemini-4-carbon-high", Name: "Gemini 4 Carbon (High)"},
				{ModelID: "gemini-4-neon-xhigh", Name: "Duplicate Ignored"},
			},
		},
		nil,
		nil,
	)

	learned := sess.AvailableModels()
	want := []core.ModelOption{
		{Name: "gemini-4-neon-xhigh", Desc: "Gemini 4 Neon (XHigh)"},
		{Name: "gemini-4-carbon-high", Desc: "Gemini 4 Carbon (High)"},
	}
	if !reflect.DeepEqual(learned, want) {
		t.Fatalf("sess.AvailableModels() = %#v, want %#v", learned, want)
	}

	wsA := &Agent{
		cmd:       failingCmd,
		workDir:   t.TempDir(),
		activeIdx: -1,
		acpPool:   pool,
	}
	wsB := &Agent{
		cmd:       failingCmd,
		workDir:   t.TempDir(),
		activeIdx: -1,
		acpPool:   pool,
	}
	otherProfile := &Agent{
		cmd:          failingCmd,
		cliExtraArgs: []string{"--app-data-dir", "other-profile"},
		workDir:      t.TempDir(),
		activeIdx:    -1,
		acpPool:      pool,
	}

	wsA.recordModels(learned)

	// Sibling workspace with the same profile key gets ACP-learned models immediately.
	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got := wsB.AvailableModels(shortCtx); !reflect.DeepEqual(got, want) {
		t.Fatalf("sibling workspace AvailableModels() = %#v, want %#v", got, want)
	}

	// A different profile key must not inherit wsA's cached models.
	if got := otherProfile.AvailableModels(shortCtx); !reflect.DeepEqual(got, defaultAntigravityModels()) {
		t.Fatalf("otherProfile AvailableModels() = %#v, want default fallback", got)
	}

	// Switching/clearing active provider must not deadlock when invalidating the shared pool cache.
	wsA.SetProviders([]core.ProviderConfig{{Name: "alt"}})
	if !wsA.SetActiveProvider("alt") || !wsA.SetActiveProvider("") {
		t.Fatal("SetActiveProvider failed")
	}
}

func TestSkillDirs_IncludesAgentsAndGemini(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	workDir := filepath.Join(t.TempDir(), "ws")

	a := &Agent{workDir: workDir}
	dirs := a.SkillDirs()
	want := []string{
		filepath.Join(workDir, ".agents", "skills"),
		filepath.Join(workDir, ".gemini", "skills"),
		filepath.Join(homeDir, ".agents", "skills"),
		filepath.Join(homeDir, ".gemini", "skills"),
	}
	if len(dirs) != len(want) {
		t.Fatalf("SkillDirs() = %v, want %v", dirs, want)
	}
	for i := range want {
		if dirs[i] != want[i] {
			t.Fatalf("SkillDirs()[%d] = %q, want %q", i, dirs[i], want[i])
		}
	}
}

func TestWorkDirConcurrentAccess_NoRace(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	a := &Agent{workDir: t.TempDir()}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if idx%2 == 0 {
					a.SetWorkDir(filepath.Join(t.TempDir(), "ws"))
				} else {
					_ = a.SkillDirs()
					_ = a.CommandDirs()
					_ = a.ProjectMemoryFile()
				}
			}
		}(i)
	}
	wg.Wait()
}
