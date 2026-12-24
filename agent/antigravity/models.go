package antigravity

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	modelsFetchTimeout = 45 * time.Second
	modelsCacheTTL     = 30 * time.Minute
)

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

type cliModelsRunner func(ctx context.Context, cmd string, extraArgs []string, workDir string, env []string) ([]byte, error)

func defaultAntigravityModels() []core.ModelOption {
	return []core.ModelOption{
		{Name: "gemini-3.1-pro-preview", Desc: "Gemini 3.1 Pro Preview"},
		{Name: "gemini-3-flash-preview", Desc: "Gemini 3 Flash Preview"},
		{Name: "gemini-2.5-pro", Desc: "Gemini 2.5 Pro"},
		{Name: "gemini-2.5-flash", Desc: "Gemini 2.5 Flash"},
	}
}

func cloneModelOptions(models []core.ModelOption) []core.ModelOption {
	if len(models) == 0 {
		return nil
	}
	out := make([]core.ModelOption, len(models))
	copy(out, models)
	return out
}

func (a *Agent) cliModels(ctx context.Context) []core.ModelOption {
	if a == nil {
		return nil
	}
	if models, ok := a.cachedCLIModels(true); ok {
		return models
	}
	if stale, ok := a.cachedCLIModels(false); ok {
		a.refreshCLIModels()
		return stale
	}

	done := a.refreshCLIModels()
	if done == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-done:
	case <-ctx.Done():
	}

	if models, ok := a.cachedCLIModels(false); ok {
		return models
	}
	return nil
}

func (a *Agent) cachedCLIModels(requireFresh bool) ([]core.ModelOption, bool) {
	a.modelsMu.Lock()
	if len(a.cachedModels) > 0 && (!requireFresh || time.Since(a.cachedModelsAt) < modelsCacheTTL) {
		models := cloneModelOptions(a.cachedModels)
		a.modelsMu.Unlock()
		return models, true
	}
	a.modelsMu.Unlock()

	if profileKey, hasCustomRunner := a.modelsProfileKeyAndRunner(); !hasCustomRunner && profileKey != "" {
		if models, ok := a.processPool().cachedModels(profileKey, requireFresh); ok {
			return models, true
		}
	}
	return nil, false
}

func (a *Agent) recordModels(models []core.ModelOption) {
	if a == nil || len(models) == 0 {
		return
	}
	cloned := cloneModelOptions(models)
	a.modelsMu.Lock()
	a.cachedModels = cloned
	a.cachedModelsAt = time.Now()
	a.modelsMu.Unlock()

	if profileKey, hasCustomRunner := a.modelsProfileKeyAndRunner(); !hasCustomRunner && profileKey != "" {
		a.processPool().recordModels(profileKey, cloned)
	}
}

func (a *Agent) invalidateCLIModelsCacheLocked() {
	a.modelsMu.Lock()
	a.cachedModels = nil
	a.cachedModelsAt = time.Time{}
	a.modelsMu.Unlock()
	if a.modelsRunner == nil {
		if profileKey := a.modelsProfileKeyLocked(); profileKey != "" {
			pool := a.acpPool
			if pool == nil {
				pool = defaultAgyACPPool
			}
			pool.invalidateModels(profileKey)
		}
	}
}

func (a *Agent) modelsProfileKeyAndRunner() (string, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.modelsRunner != nil {
		return "", true
	}
	return a.modelsProfileKeyLocked(), false
}

func (a *Agent) modelsProfileKeyLocked() string {
	if strings.TrimSpace(a.cmd) == "" {
		return ""
	}
	keyEnv := append(append([]string(nil), a.configEnv...), a.providerEnvLocked()...)
	spec := agyACPProcessSpec{
		command:   a.cmd,
		extraArgs: a.cliExtraArgs,
		keyEnv:    keyEnv,
		hasKeyEnv: true,
	}
	_, profileKey := spec.keys()
	return profileKey
}

// refreshCLIModels starts a single-flight background fetch of `<cmd> models`
// using the agent's lifecycle context so short UI timeouts (e.g. 3s card render)
// do not cancel an in-flight cold fetch.
func (a *Agent) refreshCLIModels() <-chan struct{} {
	a.mu.RLock()
	cmd := a.cmd
	extraArgs := append([]string(nil), a.cliExtraArgs...)
	workDir := a.workDir
	extraEnv := append([]string(nil), a.configEnv...)
	extraEnv = append(extraEnv, a.providerEnvLocked()...)
	extraEnv = append(extraEnv, a.sessionEnv...)
	runner := a.modelsRunner
	parentCtx := a.bgCtx
	a.mu.RUnlock()

	if strings.TrimSpace(cmd) == "" && runner == nil {
		return nil
	}
	if runner == nil {
		runner = runCLIModels
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	a.modelsMu.Lock()
	if a.modelsFetching != nil {
		done := a.modelsFetching
		a.modelsMu.Unlock()
		return done
	}
	done := make(chan struct{})
	a.modelsFetching = done
	a.modelsMu.Unlock()

	go func() {
		defer func() {
			a.modelsMu.Lock()
			if a.modelsFetching == done {
				a.modelsFetching = nil
			}
			a.modelsMu.Unlock()
			close(done)
		}()

		fetchCtx, cancel := context.WithTimeout(parentCtx, modelsFetchTimeout)
		defer cancel()

		out, err := runner(fetchCtx, cmd, extraArgs, workDir, extraEnv)
		if err != nil {
			slog.Debug("antigravity: failed to list CLI models", "cmd", cmd, "error", err)
			return
		}
		parsed := parseCLIModelsOutput(out)
		if len(parsed) == 0 {
			slog.Debug("antigravity: CLI models output had no parseable entries", "cmd", cmd)
			return
		}

		a.recordModels(parsed)
	}()

	return done
}

func runCLIModels(ctx context.Context, command string, extraArgs []string, workDir string, extraEnv []string) ([]byte, error) {
	args := make([]string, 0, len(extraArgs)+1)
	args = append(args, extraArgs...)
	args = append(args, "models")

	cmd := exec.CommandContext(ctx, command, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = core.MergeEnv(os.Environ(), append([]string{"AGY_CLI_DISABLE_AUTO_UPDATE=true"}, extraEnv...))
	cmd.WaitDelay = time.Second

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			slog.Debug("antigravity: CLI models stderr", "stderr", msg)
		}
		return nil, err
	}
	return out, nil
}

func parseCLIModelsOutput(out []byte) []core.ModelOption {
	if len(out) == 0 {
		return nil
	}

	lines := strings.Split(string(out), "\n")
	models := make([]core.ModelOption, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))

	for _, rawLine := range lines {
		line := lastCarriageReturnSegment(rawLine)
		line = ansiEscapeRe.ReplaceAllString(line, "")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		name, desc := splitModelLine(line)
		if !isValidCLIModelID(name) {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, core.ModelOption{
			Name: name,
			Desc: desc,
		})
	}
	return models
}

func lastCarriageReturnSegment(line string) string {
	if !strings.ContainsRune(line, '\r') {
		return line
	}
	parts := strings.Split(line, "\r")
	for i := len(parts) - 1; i >= 0; i-- {
		if strings.TrimSpace(parts[i]) != "" {
			return parts[i]
		}
	}
	return ""
}

func splitModelLine(line string) (name, desc string) {
	if idx := strings.IndexByte(line, '\t'); idx >= 0 {
		return strings.TrimSpace(line[:idx]), strings.TrimSpace(line[idx+1:])
	}
	idx := strings.IndexAny(line, " \t")
	if idx < 0 {
		return line, ""
	}
	return strings.TrimSpace(line[:idx]), strings.TrimSpace(line[idx+1:])
}

func isValidCLIModelID(id string) bool {
	if len(id) < 2 {
		return false
	}
	first := id[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9')) {
		return false
	}
	// Reject prose/header prefixes like "Usage:", "Error:", "Fetching", "Flags:".
	if strings.HasSuffix(id, ":") {
		return false
	}
	hasSeparator := false
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
		case c == '-' || c == '_' || c == '.' || c == '/' || c == ':':
			hasSeparator = true
		default:
			return false
		}
	}
	return hasSeparator
}
