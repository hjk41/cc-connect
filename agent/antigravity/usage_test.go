package antigravity

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseAgyUsageJSON_FullReport(t *testing.T) {
	raw := []byte(`{
		"conversation_id": "",
		"status": "SUCCESS",
		"command": {
			"name": "usage",
			"data": {
				"groups": [
					{
						"name": "Gemini Models",
						"buckets": [
							{
								"id": "gemini-weekly",
								"name": "Weekly Limit Remaining",
								"window": "weekly",
								"remaining_fraction": 0.746174156665802,
								"reset_time": "2026-12-08T07:07:41Z"
							},
							{
								"id": "gemini-5h",
								"name": "Five Hour Limit Remaining",
								"window": "5h",
								"remaining_fraction": 0.959850013256073,
								"reset_time": "2026-12-04T09:00:04Z"
							}
						]
					},
					{
						"name": "Claude and GPT models",
						"buckets": [
							{
								"id": "3p-weekly",
								"name": "Weekly Limit Remaining",
								"window": "weekly",
								"remaining_fraction": 1,
								"reset_time": "1970-01-01T00:00:00Z"
							},
							{
								"id": "3p-5h",
								"name": "Five Hour Limit Remaining",
								"window": "5h",
								"remaining_fraction": 0,
								"reset_time": "2026-12-04T09:00:04Z"
							}
						]
					}
				]
			}
		}
	}`)

	now := time.Date(2026, 12, 4, 5, 0, 4, 0, time.UTC)
	report, err := parseAgyUsageJSON(raw, now)
	if err != nil {
		t.Fatalf("parseAgyUsageJSON() error = %v", err)
	}
	if report.Provider != "antigravity" {
		t.Fatalf("Provider = %q, want antigravity", report.Provider)
	}
	if len(report.Buckets) != 2 {
		t.Fatalf("len(Buckets) = %d, want 2", len(report.Buckets))
	}

	g0 := report.Buckets[0]
	if g0.Name != "Gemini Models" || !g0.Allowed || g0.LimitReached {
		t.Fatalf("bucket[0] = %+v, want allowed Gemini Models", g0)
	}
	if len(g0.Windows) != 2 {
		t.Fatalf("len(bucket[0].Windows) = %d, want 2", len(g0.Windows))
	}
	if g0.Windows[0].WindowSeconds != 604800 || g0.Windows[0].UsedPercent != 25 {
		t.Fatalf("weekly window = %+v, want 604800s & 25%% used", g0.Windows[0])
	}
	if g0.Windows[1].WindowSeconds != 18000 || g0.Windows[1].UsedPercent != 4 {
		t.Fatalf("5h window = %+v, want 18000s & 4%% used", g0.Windows[1])
	}
	if g0.Windows[1].ResetAfterSeconds != 4*3600 {
		t.Fatalf("5h ResetAfterSeconds = %d, want %d", g0.Windows[1].ResetAfterSeconds, 4*3600)
	}

	g1 := report.Buckets[1]
	if g1.Allowed || !g1.LimitReached {
		t.Fatalf("bucket[1] = %+v, want LimitReached=true Allowed=false", g1)
	}
	if g1.Windows[0].ResetAtUnix != 0 {
		t.Fatalf("epoch reset_time should produce ResetAtUnix=0, got %d", g1.Windows[0].ResetAtUnix)
	}
	if g1.Windows[1].UsedPercent != 100 {
		t.Fatalf("zero remaining_fraction should produce UsedPercent=100, got %d", g1.Windows[1].UsedPercent)
	}
}

func TestParseAgyUsage(t *testing.T) {
	out := "Gemini Models\tWeekly Limit Remaining\t72%\t2026-12-14T12:17:05Z\n" +
		"Gemini Models\tFive Hour Limit Remaining\t1%\t2026-12-09T14:01:16Z\n" +
		"Claude and GPT models\tWeekly Limit Remaining\t0%\t2026-12-14T14:38:52Z\n" +
		"Claude and GPT models\tFive Hour Limit Remaining\tdisabled\t\n"
	now := mustParseTime(t, "2026-12-09T13:00:00Z")

	report := parseAgyUsage(out, now)
	if report == nil {
		t.Fatal("parseAgyUsage returned nil")
	}
	if report.Provider != "antigravity" {
		t.Fatalf("Provider = %q, want antigravity", report.Provider)
	}
	if !report.ShowAllBuckets {
		t.Fatal("ShowAllBuckets = false, want true")
	}
	if len(report.Buckets) != 2 {
		t.Fatalf("buckets = %+v, want 2", report.Buckets)
	}

	gemini := report.Buckets[0]
	if gemini.Name != "Gemini Models" {
		t.Fatalf("first bucket = %q", gemini.Name)
	}
	if !gemini.Allowed || gemini.LimitReached {
		t.Fatalf("gemini flags = allowed:%v limitReached:%v", gemini.Allowed, gemini.LimitReached)
	}
	if len(gemini.Windows) != 2 {
		t.Fatalf("gemini windows = %+v, want 2", gemini.Windows)
	}
	weekly, fiveHour := gemini.Windows[0], gemini.Windows[1]
	if weekly.WindowSeconds != 7*24*60*60 || weekly.UsedPercent != 28 {
		t.Fatalf("weekly window = %+v", weekly)
	}
	if weekly.ResetAtUnix != mustParseTime(t, "2026-12-14T12:17:05Z").Unix() {
		t.Fatalf("weekly reset = %d", weekly.ResetAtUnix)
	}
	if fiveHour.WindowSeconds != 5*60*60 || fiveHour.UsedPercent != 99 {
		t.Fatalf("five-hour window = %+v", fiveHour)
	}
	if fiveHour.ResetAfterSeconds != 61*60+16 {
		t.Fatalf("five-hour resetAfter = %d, want 3676", fiveHour.ResetAfterSeconds)
	}

	gpt := report.Buckets[1]
	if !gpt.LimitReached {
		t.Fatalf("gpt bucket should be at its limit: %+v", gpt)
	}
	if len(gpt.Windows) != 1 {
		t.Fatalf("disabled window should be omitted, got %+v", gpt.Windows)
	}
}

func TestParseAgyUsage_RejectsGarbage(t *testing.T) {
	if report := parseAgyUsage("usage: agy usage\n", mustParseTime(t, "2026-12-09T13:00:00Z")); report != nil {
		t.Fatalf("parseAgyUsage = %+v, want nil", report)
	}
}

func TestAgentGetUsage_CLIExecutionAndError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix")
	}

	dir := t.TempDir()
	okBin := filepath.Join(dir, "fake-agy-ok")
	scriptOK := `#!/bin/sh
if [ "$1" = "usage" ] && [ "$2" = "--json" ]; then
  echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.8,"reset_time":"2026-12-04T09:00:00Z"}]}]}}}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(okBin, []byte(scriptOK), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{cmd: okBin, workDir: dir}
	report, err := a.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage() error = %v", err)
	}
	if len(report.Buckets) != 1 || report.Buckets[0].Windows[0].UsedPercent != 20 {
		t.Fatalf("unexpected usage report: %+v", report)
	}

	errBin := filepath.Join(dir, "fake-agy-apikey")
	scriptErr := `#!/bin/sh
echo "error: usage is not available with a Gemini API key" >&2
exit 1
`
	if err := os.WriteFile(errBin, []byte(scriptErr), 0o755); err != nil {
		t.Fatal(err)
	}
	aErr := &Agent{cmd: errBin, workDir: dir}
	_, err = aErr.GetUsage(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Gemini API key") {
		t.Fatalf("GetUsage() err = %v, want Gemini API key message", err)
	}
}

func TestGetUsage_RunsAgyUsageThroughConfiguredCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix")
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "agy")
	body := "#!/bin/sh\n" +
		"[ \"$1\" = \"--wrapper\" ] && [ \"$2\" = \"usage\" ] && [ \"$3\" = \"--json\" ] || exit 1\n" +
		"printf 'Gemini Models\\tWeekly Limit Remaining\\t72%%\\t2026-12-14T12:17:05Z\\n'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{cmd: script, cliExtraArgs: []string{"--wrapper"}, activeIdx: -1}
	report, err := a.GetUsage(context.Background())
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if len(report.Buckets) != 1 || report.Buckets[0].Windows[0].UsedPercent != 28 {
		t.Fatalf("report = %+v", report)
	}
}

func TestGetUsage_PropagatesCommandFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires unix")
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "agy")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	a := &Agent{cmd: script, activeIdx: -1}
	if _, err := a.GetUsage(context.Background()); err == nil {
		t.Fatal("GetUsage succeeded, want error")
	}
}

func TestGetUsage_SurfacesRedactedStderrAndOptsOutOfReplyFooter(t *testing.T) {
	if os.Getenv("CC_AGY_USAGE_ERR_HELPER") == "1" {
		if !slices.Equal(os.Args[3:], []string{"usage", "--json"}) {
			os.Exit(2)
		}
		_, _ = fmt.Fprintln(os.Stderr, "account quota probe rejected token=secret-token-xyz")
		os.Exit(1)
	}

	a := &Agent{
		cmd:          os.Args[0],
		cliExtraArgs: []string{"-test.run=^TestGetUsage_SurfacesRedactedStderrAndOptsOutOfReplyFooter$", "--"},
		configEnv: []string{
			"CC_AGY_USAGE_ERR_HELPER=1",
			"AGY_API_TOKEN=secret-token-xyz",
		},
		activeIdx: -1,
	}
	if !a.SkipReplyFooterUsage() {
		t.Fatal("SkipReplyFooterUsage() = false, want true")
	}
	_, err := a.GetUsage(context.Background())
	if err == nil {
		t.Fatal("GetUsage succeeded, want error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "account quota probe rejected") {
		t.Fatalf("error = %q, want surfaced stderr reason", msg)
	}
	if strings.Contains(msg, "secret-token-xyz") {
		t.Fatalf("error = %q, leaked secret token", msg)
	}
}

func mustParseTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
