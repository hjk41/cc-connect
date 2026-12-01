package devin

import (
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

const devinAttachmentGuidance = `### Delivering generated files
When you create or modify a local deliverable file inside the workspace (deck, document, spreadsheet, PDF, image, archive) that should be sent to the user, include this exact file-citation marker in your final response:

:devin-file-citation{path="/absolute/path/to/report.pdf" purpose="output"}

cc-connect automatically uploads every purpose="output" citation inside the workspace as a native attachment in the current chat using this bot's own identity. Do NOT use lark-cli or another messaging app CLI to send chat attachments.

For files outside citation flow (or audio/video/TTS), use:

  cc-connect send --file /absolute/path/to/file

Do not use cc-connect send for ordinary text replies.`

// HasSystemPromptSupport reports that cc-connect tool and attachment
// instructions are injected via the ACP session system-reminder channel, so
// the engine never mutates <work_dir>/AGENTS.md on disk.
func (a *Agent) HasSystemPromptSupport() bool { return true }

func buildDevinSystemPrompt(lang core.Language) string {
	parts := []string{
		strings.TrimSpace(core.AgentSystemPromptForLang(lang)),
		devinAttachmentGuidance,
	}
	return strings.Join(parts, "\n\n")
}
