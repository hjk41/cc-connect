package devin

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const devinDoctorTimeout = 10 * time.Second

// DoctorRunner executes `devin doctor --json`. Nil uses the real Devin CLI.
type DoctorRunner func(ctx context.Context, binary string, dir string, env []string) ([]byte, error)

func defaultDoctorRunner(ctx context.Context, binary, dir string, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, "doctor", "--json")
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	return cmd.Output()
}

func (a *Agent) SetDoctorRunner(run DoctorRunner) {
	a.mu.Lock()
	a.doctorRun = run
	a.mu.Unlock()
}

// DoctorChecks implements core.DoctorChecker using `devin doctor --json`.
func (a *Agent) DoctorChecks(ctx context.Context) []core.DoctorCheckResult {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, devinDoctorTimeout)
	defer cancel()

	a.mu.RLock()
	runner := a.doctorRun
	a.mu.RUnlock()
	if runner == nil {
		runner = defaultDoctorRunner
	}

	bin := a.modelsBinary()
	if runner == nil {
		return nil
	}
	if _, err := exec.LookPath(bin); err != nil && a.doctorRun == nil {
		return nil
	}

	out, err := runner(runCtx, bin, a.absWorkDir(), a.modelsEnv())
	if len(out) == 0 && err != nil {
		return []core.DoctorCheckResult{{
			Name:   "Devin Doctor",
			Status: core.DoctorWarn,
			Detail: strings.TrimSpace(err.Error()),
		}}
	}

	var report struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Check  string `json:"check"`
			Status string `json:"status"`
			Detail string `json:"detail"`
		} `json:"checks"`
	}
	if json.Unmarshal(out, &report) != nil {
		if err != nil {
			return []core.DoctorCheckResult{{
				Name:   "Devin Doctor",
				Status: core.DoctorWarn,
				Detail: strings.TrimSpace(err.Error()),
			}}
		}
		return nil
	}

	results := make([]core.DoctorCheckResult, 0, len(report.Checks))
	for _, c := range report.Checks {
		name := strings.TrimSpace(c.Check)
		if name == "" {
			continue
		}
		status := core.DoctorPass
		switch strings.ToLower(strings.TrimSpace(c.Status)) {
		case "warn", "warning":
			status = core.DoctorWarn
		case "fail", "failed", "error":
			status = core.DoctorFail
		}
		results = append(results, core.DoctorCheckResult{
			Name:   "Devin: " + name,
			Status: status,
			Detail: strings.TrimSpace(c.Detail),
		})
	}
	return results
}
