package devin

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/chenhg5/cc-connect/agent/acp"
)

const maxHeldMarkupBytes = 512

var (
	devinRefTagRe      = regexp.MustCompile(`<ref_(?:file|snippet)\b([^>]*?)/?>`)
	devinCitationRe    = regexp.MustCompile(`:(?:devin|codex)-file-citation\{([^}]*)\}`)
	devinAttrRe        = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_-]*)=["']([^"']*)["']`)
	devinFileURLLinkRe = regexp.MustCompile(`\[([^\]\n]+)\]\(file:///[^)\s]+\)`)
)

type devinTextFilter struct {
	workDir     string
	buf         string
	attachments []string
}

func newDevinTextFilter(workDir string) acp.TextChunkFilter {
	return &devinTextFilter{workDir: workDir}
}

func (f *devinTextFilter) Push(chunk string) string {
	if chunk == "" {
		return ""
	}
	f.buf += chunk
	hold := trailingIncompleteMarkupIndex(f.buf)
	if hold <= 0 {
		if len(f.buf) <= maxHeldMarkupBytes {
			return ""
		}
		hold = len(f.buf)
	}
	ready := f.buf[:hold]
	f.buf = f.buf[hold:]
	return f.transform(ready)
}

func (f *devinTextFilter) Flush() (string, []string) {
	var tail string
	if f.buf != "" {
		tail = f.transform(f.buf)
		f.buf = ""
	}
	paths := dedupeDevinAttachmentPaths(f.attachments)
	f.attachments = nil
	return tail, paths
}

func (f *devinTextFilter) transform(text string) string {
	if strings.Contains(text, "<ref_") {
		text = devinRefTagRe.ReplaceAllStringFunc(text, func(raw string) string {
			attrs := parseMarkupAttrs(raw)
			filePath := attrs["file"]
			if filePath == "" {
				filePath = attrs["path"]
			}
			if filePath == "" {
				return ""
			}
			if strings.EqualFold(attrs["purpose"], "output") {
				f.recordOutputAttachment(filePath)
			}
			base := filepath.Base(filePath)
			if base == "" || base == "." || base == string(filepath.Separator) {
				return ""
			}
			label := strings.ReplaceAll(base, "`", "'")
			if lines := strings.TrimSpace(attrs["lines"]); lines != "" {
				label += ":" + lines
			}
			return "`" + label + "`"
		})
	}

	if strings.Contains(text, "-file-citation{") {
		text = devinCitationRe.ReplaceAllStringFunc(text, func(raw string) string {
			attrs := parseMarkupAttrs(raw)
			filePath := attrs["path"]
			if filePath == "" {
				filePath = attrs["file"]
			}
			if filePath == "" {
				return ""
			}
			if strings.EqualFold(attrs["purpose"], "output") {
				f.recordOutputAttachment(filePath)
			}
			base := filepath.Base(filePath)
			if base == "" || base == "." || base == string(filepath.Separator) {
				return ""
			}
			return "`" + strings.ReplaceAll(base, "`", "'") + "`"
		})
	}

	if strings.Contains(text, "](file:///") {
		text = devinFileURLLinkRe.ReplaceAllStringFunc(text, func(raw string) string {
			m := devinFileURLLinkRe.FindStringSubmatch(raw)
			if len(m) < 2 {
				return raw
			}
			label := strings.TrimSpace(m[1])
			if label == "" {
				return ""
			}
			if strings.HasPrefix(label, "`") && strings.HasSuffix(label, "`") {
				return label
			}
			return "`" + strings.ReplaceAll(label, "`", "'") + "`"
		})
	}

	return text
}

func (f *devinTextFilter) recordOutputAttachment(rawPath string) {
	resolved, ok := resolveDevinWorkspaceFile(f.workDir, rawPath)
	if !ok {
		return
	}
	f.attachments = append(f.attachments, resolved)
}

func resolveDevinWorkspaceFile(workDir, candidate string) (string, bool) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return "", false
	}
	root, err := filepath.Abs(workDir)
	if err != nil || strings.TrimSpace(workDir) == "" {
		root, err = os.Getwd()
		if err != nil {
			return "", false
		}
	}
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	absPath, err := filepath.Abs(candidate)
	if err != nil {
		return "", false
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = root
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	info, err := os.Stat(realPath)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return realPath, true
}

func parseMarkupAttrs(raw string) map[string]string {
	out := make(map[string]string, 3)
	for _, m := range devinAttrRe.FindAllStringSubmatch(raw, -1) {
		out[strings.ToLower(m[1])] = strings.TrimSpace(m[2])
	}
	return out
}

func dedupeDevinAttachmentPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// trailingIncompleteMarkupIndex returns the byte offset where an unclosed
// single-line citation/ref/file-link marker begins near the end of s, or
// len(s) when s has no trailing incomplete marker.
func trailingIncompleteMarkupIndex(s string) int {
	n := len(s)
	start := 0
	if n > maxHeldMarkupBytes {
		start = n - maxHeldMarkupBytes
	}
	if nl := strings.LastIndexByte(s[start:], '\n'); nl >= 0 {
		start += nl + 1
	}

	best := n
	tail := s[start:]

	if idx := strings.LastIndexByte(tail, '<'); idx >= 0 {
		sub := tail[idx:]
		if !strings.ContainsRune(sub, '>') &&
			(hasPrefixFold(sub, "<ref_file", "<ref_snippet") || isPrefixOfAnyFold(sub, "<ref_file", "<ref_snippet")) {
			if pos := start + idx; pos < best {
				best = pos
			}
		}
	}

	if idx := strings.LastIndexByte(tail, ':'); idx >= 0 {
		sub := tail[idx:]
		if !strings.ContainsRune(sub, '}') &&
			(hasPrefixFold(sub, ":devin-file-citation{", ":codex-file-citation{") ||
				isPrefixOfAnyFold(sub, ":devin-file-citation{", ":codex-file-citation{")) {
			if pos := start + idx; pos < best {
				best = pos
			}
		}
	}

	if idx := strings.LastIndexByte(tail, '['); idx >= 0 && len(tail)-idx <= 256 {
		sub := tail[idx:]
		if !strings.ContainsRune(sub, ')') {
			closeBracket := strings.IndexByte(sub, ']')
			if closeBracket < 0 {
				if pos := start + idx; pos < best {
					best = pos
				}
			} else {
				after := sub[closeBracket+1:]
				if after == "" || isPrefixOfAnyFold(after, "(file:///") || hasPrefixFold(after, "(file:///") {
					if pos := start + idx; pos < best {
						best = pos
					}
				}
			}
		}
	}

	return best
}

func hasPrefixFold(s string, prefixes ...string) bool {
	lower := strings.ToLower(s)
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func isPrefixOfAnyFold(s string, targets ...string) bool {
	lower := strings.ToLower(s)
	for _, t := range targets {
		if len(lower) < len(t) && strings.HasPrefix(t, lower) {
			return true
		}
	}
	return false
}
