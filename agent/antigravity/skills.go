package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chenhg5/cc-connect/agent/internal/skillroots"
	"github.com/chenhg5/cc-connect/core"
)

// ListSkills implements core.SkillCatalogProvider by discovering enabled
// Antigravity skills across workspace (walking up to repo root), global user
// config, installed plugins, and built-in skills in Antigravity's loading
// precedence order. Higher-precedence skills win on name collisions.
func (a *Agent) ListSkills(ctx context.Context) ([]*core.Skill, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.RLock()
	workDir := a.workDir
	a.mu.RUnlock()

	roots := a.skillCatalogRoots(workDir)
	seen := make(map[string]struct{})
	skills := make([]*core.Skill, 0)

	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			skillDir := filepath.Join(root, entry.Name())
			info, err := os.Stat(skillDir)
			if err != nil || !info.IsDir() {
				continue
			}
			skillPath := filepath.Join(skillDir, "SKILL.md")
			if _, err := os.Stat(skillPath); err != nil {
				continue
			}
			skill, err := core.LoadSkillFile(skillPath)
			if err != nil || skill == nil {
				continue
			}
			key := normalizeSkillKey(skill.Name)
			if key == "" {
				continue
			}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			skills = append(skills, skill)
		}
	}

	sort.Slice(skills, func(i, j int) bool {
		return strings.ToLower(skills[i].Name) < strings.ToLower(skills[j].Name)
	})
	return skills, nil
}

func (a *Agent) skillCatalogRoots(workDir string) []string {
	var roots []string
	seenDirs := make(map[string]struct{})
	addDir := func(dir string) {
		if strings.TrimSpace(dir) == "" {
			return
		}
		clean := filepath.Clean(dir)
		real := clean
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			real = resolved
		}
		if _, ok := seenDirs[real]; ok {
			return
		}
		info, err := os.Stat(clean)
		if err != nil || !info.IsDir() {
			return
		}
		seenDirs[real] = struct{}{}
		roots = append(roots, clean)
	}

	// 1. Workspace hierarchical discovery: walk from workDir up to repository root.
	if strings.TrimSpace(workDir) != "" {
		if absDir, err := filepath.Abs(workDir); err == nil {
			for _, ancestor := range workspaceAncestors(absDir) {
				for _, rel := range []string{
					filepath.Join(".agents", "skills"),
					filepath.Join(".agent", "skills"),
					filepath.Join("_agents", "skills"),
					filepath.Join("_agent", "skills"),
					filepath.Join(".gemini", "skills"),
				} {
					addDir(filepath.Join(ancestor, rel))
				}
			}
		}
	}

	// 2. Global user skill directories.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addDir(filepath.Join(home, ".agents", "skills"))
		addDir(filepath.Join(home, ".gemini", "skills"))
		addDir(filepath.Join(home, ".gemini", "config", "skills"))
	}

	// 3. Antigravity CLI user skills, installed plugins, and built-in skills.
	if cliDir, err := agyCLIDir(); err == nil && cliDir != "" {
		addDir(filepath.Join(cliDir, "skills"))
		pluginsDir := filepath.Join(cliDir, "plugins")
		for _, pluginRoot := range skillroots.Find(pluginsDir) {
			addDir(pluginRoot)
		}
		addDir(filepath.Join(cliDir, "builtin", "skills"))
	}

	return roots
}

// workspaceAncestors returns directories from start up to and including the
// nearest ancestor containing a .git entry (or just start if none is found).
func workspaceAncestors(start string) []string {
	cur := filepath.Clean(start)
	var chain []string
	for {
		chain = append(chain, cur)
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return chain
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// No .git found; only inspect start itself to avoid walking to /.
			return []string{filepath.Clean(start)}
		}
		cur = parent
	}
}

func normalizeSkillKey(name string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
}
