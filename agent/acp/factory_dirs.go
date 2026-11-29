package acp

import (
	"os"
	"path/filepath"
	"strings"
)

// CommandDirs implements core.CommandProvider. Factory Droid discovers custom
// slash commands under <work_dir>/.factory/commands and ~/.factory/commands.
func (a *Agent) CommandDirs() []string {
	if a == nil || !isFactoryDroidCmd(a.cmd) {
		return nil
	}
	absDir := a.absWorkDir()
	dirs := []string{filepath.Join(absDir, ".factory", "commands")}
	if home := factoryHomeDir(); home != "" {
		dirs = append(dirs, filepath.Join(home, "commands"))
	}
	return dirs
}

// SkillDirs implements core.SkillProvider. Factory Droid loads skills from
// .factory/skills and standard .agents/skills; generic ACP agents use
// .agents/skills.
func (a *Agent) SkillDirs() []string {
	if a == nil {
		return nil
	}
	absDir := a.absWorkDir()
	var dirs []string
	if isFactoryDroidCmd(a.cmd) {
		dirs = append(dirs, filepath.Join(absDir, ".factory", "skills"))
		if home := factoryHomeDir(); home != "" {
			dirs = append(dirs, filepath.Join(home, "skills"))
		}
	}
	dirs = append(dirs, filepath.Join(absDir, ".agents", "skills"))
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".agents", "skills"))
	}
	return dirs
}

// GlobalMemoryFile implements core.MemoryFileProvider. Factory Droid reads
// global instructions from ~/.factory/AGENTS.md.
func (a *Agent) GlobalMemoryFile() string {
	if a == nil || !isFactoryDroidCmd(a.cmd) {
		return ""
	}
	home := factoryHomeDir()
	if home == "" {
		return ""
	}
	return filepath.Join(home, "AGENTS.md")
}

func (a *Agent) absWorkDir() string {
	dir := strings.TrimSpace(a.GetWorkDir())
	if dir == "" {
		dir = "."
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}
