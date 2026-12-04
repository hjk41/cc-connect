package antigravity

import (
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// antigravityAttachmentGuidance tells Antigravity how cc-connect can
// automatically deliver generated local files as native chat attachments
// without falling back to external messaging CLIs.
const antigravityAttachmentGuidance = `### Delivering generated files
When you create or modify a local file inside the workspace (report, PDF, spreadsheet, presentation, image, archive) that should be delivered to the user as an attachment, you may either run:

  cc-connect send --file /absolute/path/to/file

or include an explicit output citation marker in your final response:

:agy-file-citation{path="/absolute/path/report.pdf" purpose="output"}

cc-connect automatically uploads every purpose="output" citation inside the workspace as a native attachment in the current chat using this bot's own identity, and strips the marker from the visible text. Ordinary markdown file links (such as [file.go](file:///...)) are NOT uploaded as attachments.`

// buildAntigravitySystemPrompt constructs the native system prompt appended
// via ACP _meta.antigravity.systemPrompt.append.
func buildAntigravitySystemPrompt(lang core.Language, platformPrompt, appendPrompt string) string {
	parts := make([]string, 0, 4)
	if base := strings.TrimSpace(core.AgentSystemPromptForLang(lang)); base != "" {
		parts = append(parts, base)
	}
	parts = append(parts, antigravityAttachmentGuidance)
	if p := strings.TrimSpace(platformPrompt); p != "" {
		parts = append(parts, p)
	}
	if extra := strings.TrimSpace(appendPrompt); extra != "" {
		parts = append(parts, extra)
	}
	return strings.Join(parts, "\n\n")
}
