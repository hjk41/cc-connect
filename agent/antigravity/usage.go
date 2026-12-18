package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const agyUsageTimeout = 20 * time.Second

type agyUsageOutput struct {
	Status   string `json:"status"`
	Response string `json:"response"`
	Command  *struct {
		Name string `json:"name"`
		Data *struct {
			Description string          `json:"description"`
			Groups      []agyUsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyUsageGroup struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Buckets     []agyUsageBucket `json:"buckets"`
}

type agyUsageBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description"`
	Window            string  `json:"window"`
	Disabled          bool    `json:"disabled"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time"`
}

var _ core.ReplyFooterUsageOptOut = (*Agent)(nil)

// SkipReplyFooterUsage keeps this separate CLI invocation out of the reply path.
func (a *Agent) SkipReplyFooterUsage() bool { return true }

// GetUsage implements core.UsageReporter by querying `agy usage --json`: one
// bucket per model family, each with its five-hour and weekly windows. It
// prefers structured JSON output and falls back to the tab-separated `agy usage`
// text format when a wrapper or older CLI emits plain TSV. Disabled windows are
// omitted because a disabled quota has no meaningful percentage or reset time.
func (a *Agent) GetUsage(ctx context.Context) (*core.UsageReport, error) {
	a.mu.RLock()
	bin := a.cmd
	extraArgs := append([]string(nil), a.cliExtraArgs...)
	workDir := a.workDir
	env := append([]string(nil), a.configEnv...)
	env = append(env, a.providerEnvLocked()...)
	env = append(env, a.sessionEnv...)
	a.mu.RUnlock()

	if strings.TrimSpace(bin) == "" {
		bin = "agy"
	}

	runCtx, cancel := context.WithTimeout(ctx, agyUsageTimeout)
	defer cancel()

	// Use the same command prefix as turns and capability probes so wrappers
	// such as "timeout 3600 agy" reach the real CLI.
	args := append(append([]string{}, extraArgs...), "usage", "--json")
	cmd := exec.CommandContext(runCtx, bin, args...)
	if strings.TrimSpace(workDir) != "" {
		cmd.Dir = workDir
	}
	cmd.Env = core.MergeEnv(os.Environ(), env)
	prepareCmdForKill(cmd)
	cmd.Cancel = func() error { return forceKillCmd(cmd) }
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		detail = redactAgyStderr(detail, env)
		if detail != "" {
			return nil, fmt.Errorf("antigravity: agy usage: %s (%w)", detail, err)
		}
		return nil, fmt.Errorf("antigravity: agy usage: %w", err)
	}

	return parseAgyUsageOutput(stdout.Bytes(), time.Now())
}

func parseAgyUsageOutput(raw []byte, now time.Time) (*core.UsageReport, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("antigravity usage: empty response")
	}
	report, err := parseAgyUsageJSON(trimmed, now)
	if err == nil {
		return report, nil
	}
	if tsv := parseAgyUsage(string(trimmed), now); tsv != nil && len(tsv.Buckets) > 0 {
		return tsv, nil
	}
	return nil, err
}

func parseAgyUsageJSON(raw []byte, now time.Time) (*core.UsageReport, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("antigravity usage: empty response")
	}
	// Tolerate any leading log lines before the JSON object.
	if idx := bytes.IndexByte(trimmed, '{'); idx > 0 {
		trimmed = trimmed[idx:]
	}

	var parsed agyUsageOutput
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil, fmt.Errorf("antigravity usage: decode json: %w", err)
	}
	if parsed.Command == nil || parsed.Command.Data == nil || len(parsed.Command.Data.Groups) == 0 {
		if tsv := parseAgyUsage(parsed.Response, now); tsv != nil && len(tsv.Buckets) > 0 {
			return tsv, nil
		}
		return nil, fmt.Errorf("antigravity usage: no quota groups in response")
	}

	report := &core.UsageReport{
		Provider:       "antigravity",
		ShowAllBuckets: true,
		Buckets:        make([]core.UsageBucket, 0, len(parsed.Command.Data.Groups)),
	}
	for _, grp := range parsed.Command.Data.Groups {
		if len(grp.Buckets) == 0 {
			continue
		}
		bucket := core.UsageBucket{
			Name:    strings.TrimSpace(grp.Name),
			Allowed: true,
			Windows: make([]core.UsageWindow, 0, len(grp.Buckets)),
		}
		for _, item := range grp.Buckets {
			if item.Disabled {
				continue
			}
			rem := item.RemainingFraction
			if rem < 0 {
				rem = 0
			} else if rem > 1 {
				rem = 1
			}
			usedPct := int(math.Round((1.0 - rem) * 100))
			if usedPct < 0 {
				usedPct = 0
			} else if usedPct > 100 {
				usedPct = 100
			}
			if rem <= 0 || usedPct >= 100 {
				bucket.LimitReached = true
				bucket.Allowed = false
			}

			winSec, label := parseAgyUsageWindow(item.Window, item.Name)
			win := core.UsageWindow{
				Name:          firstNonEmptyACP(item.Window, item.ID),
				Label:         label,
				UsedPercent:   usedPct,
				WindowSeconds: winSec,
			}
			if resetTS, err := time.Parse(time.RFC3339, strings.TrimSpace(item.ResetTime)); err == nil && resetTS.Unix() > 0 {
				win.ResetAtUnix = resetTS.Unix()
				if delta := int(resetTS.Sub(now).Seconds()); delta > 0 {
					win.ResetAfterSeconds = delta
				}
			}
			bucket.Windows = append(bucket.Windows, win)
		}
		if len(bucket.Windows) > 0 {
			report.Buckets = append(report.Buckets, bucket)
		}
	}
	if len(report.Buckets) == 0 {
		return nil, fmt.Errorf("antigravity usage: no quota windows in response")
	}
	return report, nil
}

func parseAgyUsageWindow(window, name string) (seconds int, label string) {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h", "5hr", "5hours":
		return 5 * 3600, ""
	case "weekly", "7d", "week":
		return 7 * 24 * 3600, ""
	case "daily", "1d", "24h":
		return 24 * 3600, ""
	default:
		if d, err := time.ParseDuration(strings.TrimSpace(window)); err == nil && d > 0 {
			return int(d.Seconds()), ""
		}
		return 0, strings.TrimSpace(name)
	}
}

// parseAgyUsage reads the tab-separated `agy usage` output:
//
//	Gemini Models\tWeekly Limit Remaining\t72%\t2026-12-14T12:17:05Z
//	Gemini Models\tFive Hour Limit Remaining\t1%\t2026-12-09T14:01:16Z
//	Claude and GPT models\tFive Hour Limit Remaining\tdisabled\t
//
// The percentage is what remains, while core.UsageWindow stores what was used.
func parseAgyUsage(out string, now time.Time) *core.UsageReport {
	report := &core.UsageReport{Provider: "antigravity", ShowAllBuckets: true}
	byName := make(map[string]int)

	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(fields) < 3 {
			continue
		}
		bucketName := strings.TrimSpace(fields[0])
		windowName := strings.TrimSpace(fields[1])
		remainingText := strings.TrimSpace(fields[2])
		if bucketName == "" || windowName == "" || remainingText == "" {
			continue
		}
		remaining, ok := parseAgyPercent(remainingText)
		if !ok {
			continue
		}

		idx, found := byName[bucketName]
		if !found {
			idx = len(report.Buckets)
			byName[bucketName] = idx
			report.Buckets = append(report.Buckets, core.UsageBucket{Name: bucketName, Allowed: true})
		}
		bucket := &report.Buckets[idx]

		window := core.UsageWindow{
			Name:        windowName,
			UsedPercent: 100 - remaining,
		}
		if window.UsedPercent < 0 {
			window.UsedPercent = 0
		}
		if window.UsedPercent > 100 {
			window.UsedPercent = 100
		}
		window.WindowSeconds = agyWindowSeconds(windowName)
		if len(fields) > 3 {
			if resetAt, err := time.Parse(time.RFC3339, strings.TrimSpace(fields[3])); err == nil && resetAt.Unix() > 0 {
				window.ResetAtUnix = resetAt.Unix()
				if after := resetAt.Sub(now); after > 0 {
					window.ResetAfterSeconds = int(after.Seconds())
				}
			}
		}
		if remaining == 0 {
			bucket.LimitReached = true
		}
		bucket.Windows = append(bucket.Windows, window)
	}

	if len(report.Buckets) == 0 {
		return nil
	}
	return report
}

func parseAgyPercent(text string) (int, bool) {
	text = strings.TrimSpace(strings.TrimSuffix(text, "%"))
	value, err := strconv.Atoi(text)
	if err != nil || value < 0 || value > 100 {
		return 0, false
	}
	return value, true
}

func agyWindowSeconds(name string) int {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "five hour"), strings.Contains(lower, "5 hour"), strings.Contains(lower, "5h"):
		return 5 * 60 * 60
	case strings.Contains(lower, "weekly"), strings.Contains(lower, "seven day"), strings.Contains(lower, "7 day"), strings.Contains(lower, "7d"):
		return 7 * 24 * 60 * 60
	default:
		return 0
	}
}
