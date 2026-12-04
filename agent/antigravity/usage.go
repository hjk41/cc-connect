package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const agyUsageTimeout = 15 * time.Second

type agyUsageOutput struct {
	Status  string `json:"status"`
	Command *struct {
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
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time"`
}

// GetUsage implements core.UsageReporter by querying `agy usage --json`.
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
			return nil, fmt.Errorf("antigravity usage: %s", detail)
		}
		return nil, fmt.Errorf("antigravity usage: %w", err)
	}

	return parseAgyUsageJSON(stdout.Bytes(), time.Now())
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
		return nil, fmt.Errorf("antigravity usage: no quota groups in response")
	}

	report := &core.UsageReport{
		Provider: "antigravity",
		Buckets:  make([]core.UsageBucket, 0, len(parsed.Command.Data.Groups)),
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
