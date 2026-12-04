package antigravity

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// agyFileCitationRe matches explicit artifact output citation markers:
//
//	:agy-file-citation{path="/abs/report.pdf" purpose="output"}
//
// Also accepts :codex-file-citation{...} for cross-skill compatibility.
// Ordinary markdown links like [foo.go](file:///...) are intentionally untouched.
var agyFileCitationRe = regexp.MustCompile(`:(?:agy|codex)-file-citation\{([^}]*)\}`)

var agyCitationAttrRe = regexp.MustCompile(`([a-zA-Z0-9_-]+)="((?:\\.|[^"\\])*)"`)

var agyCitationBlankLinesRe = regexp.MustCompile(`\n{3,}`)

func extractAntigravityAttachments(text, workDir string) (clean string, attachments []string) {
	if !strings.Contains(text, "-file-citation{") {
		return text, nil
	}

	var rawPaths []string
	stripped := agyFileCitationRe.ReplaceAllStringFunc(text, func(match string) string {
		sub := agyFileCitationRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		attrs := parseAgyCitationAttrs(sub[1])
		p := strings.TrimSpace(attrs["path"])
		if p == "" {
			return match
		}
		if strings.EqualFold(strings.TrimSpace(attrs["purpose"]), "output") {
			rawPaths = append(rawPaths, p)
		}
		return ""
	})

	stripped = cleanAgyCitationWhitespace(stripped)
	return stripped, filterAgyOutputPaths(rawPaths, workDir)
}

func parseAgyCitationAttrs(body string) map[string]string {
	attrs := make(map[string]string)
	for _, m := range agyCitationAttrRe.FindAllStringSubmatch(body, -1) {
		if len(m) < 3 {
			continue
		}
		val := strings.ReplaceAll(m[2], `\"`, `"`)
		val = strings.ReplaceAll(val, `\\`, `\`)
		attrs[m[1]] = val
	}
	return attrs
}

func cleanAgyCitationWhitespace(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	joined := strings.Join(lines, "\n")
	joined = agyCitationBlankLinesRe.ReplaceAllString(joined, "\n\n")
	return strings.TrimSpace(joined)
}

// filterAgyOutputPaths resolves, deduplicates, and strictly confines candidate
// attachment paths to regular files inside workDir so model-authored citations
// cannot exfiltrate files outside the workspace.
func filterAgyOutputPaths(paths []string, workDir string) []string {
	if len(paths) == 0 || strings.TrimSpace(workDir) == "" {
		return nil
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return nil
	}
	realWork, err := filepath.EvalSymlinks(absWork)
	if err != nil {
		realWork = absWork
	}
	realWork = filepath.Clean(realWork)

	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		cand := raw
		if !filepath.IsAbs(cand) {
			cand = filepath.Join(absWork, cand)
		}
		info, err := os.Stat(cand)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		resolved, err := filepath.EvalSymlinks(cand)
		if err != nil {
			continue
		}
		resolved = filepath.Clean(resolved)
		rel, err := filepath.Rel(realWork, resolved)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	return out
}
