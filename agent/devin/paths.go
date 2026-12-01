package devin

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ProjectMemoryFile is <work_dir>/AGENTS.md, exposed for /memory inspection.
// HasSystemPromptSupport returns true so the engine does not append bridge
// instructions into this file on /workspace bind.
func (a *Agent) ProjectMemoryFile() string {
	return filepath.Join(a.absWorkDir(), "AGENTS.md")
}

// GlobalMemoryFile is $XDG_CONFIG_HOME/devin/AGENTS.md. The agent env
// option wins over the process environment; otherwise ~/.config.
func (a *Agent) GlobalMemoryFile() string {
	home := a.configHome()
	if home == "" {
		return ""
	}
	return filepath.Join(home, "devin", "AGENTS.md")
}

// CommandDirs implements core.CommandProvider, returning existing custom
// command directories in Devin's native and imported (.claude, .cursor) paths.
func (a *Agent) CommandDirs() []string {
	root := a.absWorkDir()
	candidates := []string{
		filepath.Join(root, ".devin", "commands"),
		filepath.Join(root, ".claude", "commands"),
		filepath.Join(root, ".cursor", "commands"),
	}
	if home := a.configHome(); home != "" {
		candidates = append(candidates, filepath.Join(home, "devin", "commands"))
	}
	if user, err := os.UserHomeDir(); err == nil && user != "" {
		candidates = append(candidates,
			filepath.Join(user, ".claude", "commands"),
			filepath.Join(user, ".cursor", "commands"),
		)
	}
	return existingDirs(candidates)
}

// SkillDirs returns the project, global, imported-tool, and installed-plugin
// skill directories that exist on disk.
func (a *Agent) SkillDirs() []string {
	root := a.absWorkDir()
	candidates := []string{
		filepath.Join(root, ".devin", "skills"),
		filepath.Join(root, ".agents", "skills"),
		filepath.Join(root, ".windsurf", "skills"),
		filepath.Join(root, ".claude", "skills"),
		filepath.Join(root, ".cursor", "skills"),
		filepath.Join(root, ".github", "skills"),
	}
	if home := a.configHome(); home != "" {
		candidates = append(candidates, filepath.Join(home, "devin", "skills"))
	}
	if user, err := os.UserHomeDir(); err == nil && user != "" {
		candidates = append(candidates,
			filepath.Join(user, ".agents", "skills"),
			filepath.Join(user, ".claude", "skills"),
			filepath.Join(user, ".cursor", "skills"),
		)
	}
	candidates = append(candidates, a.pluginSkillDirs()...)
	return existingDirs(candidates)
}

// pluginSkillDirs discovers installed Devin CLI plugin skill roots under
// $XDG_DATA_HOME/devin/cli/plugins/cache/<plugin>/<version>/skills.
func (a *Agent) pluginSkillDirs() []string {
	dataHome := a.dataHome()
	if dataHome == "" {
		return nil
	}
	pattern := filepath.Join(dataHome, "devin", "cli", "plugins", "cache", "*", "*", "skills")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return nil
	}
	sort.Strings(matches)
	return matches
}

func (a *Agent) absWorkDir() string {
	dir := ""
	if a != nil && a.Agent != nil {
		dir = a.GetWorkDir()
	}
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil && strings.TrimSpace(resolved) != "" {
		return resolved
	}
	return abs
}

func (a *Agent) configHome() string {
	if v := strings.TrimSpace(a.envValue("XDG_CONFIG_HOME")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); v != "" {
		return v
	}
	user, err := os.UserHomeDir()
	if err != nil || user == "" {
		return ""
	}
	return filepath.Join(user, ".config")
}

func (a *Agent) dataHome() string {
	if v := strings.TrimSpace(a.envValue("XDG_DATA_HOME")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); v != "" {
		return v
	}
	user, err := os.UserHomeDir()
	if err != nil || user == "" {
		return ""
	}
	return filepath.Join(user, ".local", "share")
}

func (a *Agent) envValue(key string) string {
	if a == nil {
		return ""
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		if v, ok := a.providers[a.activeIdx].Env[key]; ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return a.env[key]
}

func existingDirs(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	var out []string
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			continue
		}
		clean := filepath.Clean(path)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}
