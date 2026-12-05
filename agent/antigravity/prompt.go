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
	return buildAntigravitySystemPromptWithSession(lang, platformPrompt, appendPrompt, "", "")
}

// buildAntigravitySystemPromptWithSession appends per-session CLI routing
// guidance when multiple sessions share a single resident `agy acp` process
// (where CC_SESSION_KEY / CC_SESSION cannot be shared via process env).
func buildAntigravitySystemPromptWithSession(lang core.Language, platformPrompt, appendPrompt, ccProject, ccSessionKey string) string {
	parts := make([]string, 0, 5)
	if base := strings.TrimSpace(core.AgentSystemPromptForLang(lang)); base != "" {
		parts = append(parts, base)
	}
	parts = append(parts, antigravityAttachmentGuidance)
	if sessionKey := strings.TrimSpace(ccSessionKey); sessionKey != "" {
		var b strings.Builder
		b.WriteString("### Current chat session routing\n")
		b.WriteString("This Antigravity backend process is shared across multiple chats, so `CC_SESSION_KEY` is intentionally unset in the shell environment.\n")
		b.WriteString("Whenever you run `cc-connect send`, `cc-connect cron`, `cc-connect timer`, or `cc-connect relay`, always pass `--session-key ")
		b.WriteString(sessionKey)
		b.WriteString("`")
		if proj := strings.TrimSpace(ccProject); proj != "" {
			b.WriteString(" (and `--project ")
			b.WriteString(proj)
			b.WriteString("`)")
		}
		b.WriteString(" so the action targets this exact chat.")
		parts = append(parts, b.String())
	}
	if p := strings.TrimSpace(platformPrompt); p != "" {
		parts = append(parts, p)
	}
	if extra := strings.TrimSpace(appendPrompt); extra != "" {
		parts = append(parts, extra)
	}
	return strings.Join(parts, "\n\n")
}
