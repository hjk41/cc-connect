package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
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
