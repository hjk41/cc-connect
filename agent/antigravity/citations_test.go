package antigravity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractAntigravityAttachments_StripsAndConfinesToWorkDir(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()

	report := filepath.Join(workDir, "report.pdf")
	if err := os.WriteFile(report, []byte("%PDF-1.4"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(workDir, "escape.txt")
	_ = os.Symlink(secret, escapeLink)

	input := "Generated report:\n\n" +
		`:agy-file-citation{path="` + report + `" purpose="output"}` + "\n" +
		`:agy-file-citation{path="` + report + `" purpose="output"}` + "\n" +
		`:agy-file-citation{path="` + secret + `" purpose="output"}` + "\n" +
		`:agy-file-citation{path="` + escapeLink + `" purpose="output"}` + "\n" +
		`:agy-file-citation{path="` + report + `" purpose="input"}` + "\n" +
		"Also see [report.pdf](file://" + report + ")."

	clean, attachments := extractAntigravityAttachments(input, workDir)
	if strings.Contains(clean, "file-citation") {
		t.Fatalf("clean text still contains citation marker: %q", clean)
	}
	if !strings.Contains(clean, "[report.pdf](file://") {
		t.Fatalf("ordinary markdown link should remain untouched: %q", clean)
	}
	if len(attachments) != 1 {
		t.Fatalf("attachments = %v, want exactly 1 (deduped, confined to workDir)", attachments)
	}
	realReport, _ := filepath.EvalSymlinks(report)
	if attachments[0] != realReport {
		t.Fatalf("attachment[0] = %q, want %q", attachments[0], realReport)
	}
}
