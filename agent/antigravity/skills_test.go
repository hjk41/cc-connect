package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAgentListSkills_PrecedenceAndDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	repoRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(repoRoot, "services", "api")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeSkill := func(root, name, desc, body string) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		content := "---\nname: " + name + "\ndescription: " + desc + "\n---\n\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Workspace skill overrides global skill with same name.
	writeSkill(filepath.Join(subDir, ".agents", "skills"), "shared-skill", "workspace desc", "workspace body")
	writeSkill(filepath.Join(repoRoot, ".gemini", "skills"), "repo-skill", "repo desc", "repo body")
	writeSkill(filepath.Join(home, ".agents", "skills"), "shared-skill", "global desc", "global body")
	writeSkill(filepath.Join(home, ".agents", "skills"), "global-skill", "global only", "global body")
	writeSkill(filepath.Join(home, ".gemini", "antigravity-cli", "builtin", "skills"), "builtin-skill", "builtin desc", "builtin body")
	writeSkill(filepath.Join(home, ".gemini", "antigravity-cli", "plugins", "my-plugin", "skills"), "plugin-skill", "plugin desc", "plugin body")

	// Nested SKILL.md under references/ must be ignored (depth-1 rule).
	nested := filepath.Join(home, ".agents", "skills", "global-skill", "references", "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "SKILL.md"), []byte("---\nname: phantom\ndescription: bad\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := &Agent{workDir: subDir}
	skills, err := a.ListSkills(context.Background())
	if err != nil {
		t.Fatalf("ListSkills() error = %v", err)
	}

	byName := make(map[string]string, len(skills))
	for _, s := range skills {
		byName[s.Name] = s.Description
	}
	if len(byName) != 5 {
		t.Fatalf("got %d skills (%v), want 5", len(byName), byName)
	}
	if byName["shared-skill"] != "workspace desc" {
		t.Fatalf("shared-skill description = %q, want workspace desc (workspace must win precedence)", byName["shared-skill"])
	}
	for _, want := range []string{"repo-skill", "global-skill", "builtin-skill", "plugin-skill"} {
		if _, ok := byName[want]; !ok {
			t.Fatalf("missing expected skill %q in %v", want, byName)
		}
	}
	if _, ok := byName["phantom"]; ok {
		t.Fatalf("nested reference SKILL.md leaked into catalog: %v", byName)
	}
}
