package devin

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

type subagentStartedMeta struct {
	AgentID      string `json:"agentId"`
	Task         string `json:"task"`
	Profile      string `json:"profile"`
	Label        string `json:"label"`
	Model        string `json:"model"`
	IsBackground bool   `json:"isBackground"`
}

type subagentCompletedMeta struct {
	AgentID string `json:"agentId"`
	Success *bool  `json:"success"`
	Summary string `json:"summary"`
}

type connectionRetryNotification struct {
	Attempt      int    `json:"attempt"`
	MaxAttempts  int    `json:"maxAttempts"`
	Cause        string `json:"cause"`
	ErrorMessage string `json:"errorMessage"`
}

type turnStatsNotification struct {
	ModelLabel   string  `json:"modelLabel"`
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	CreditCost   float64 `json:"creditCost"`
	ACUCost      float64 `json:"acuCost"`
}

func (a *Agent) handleVendorNotification(method string, params json.RawMessage) []core.Event {
	cleanMethod := strings.TrimPrefix(strings.TrimSpace(method), "_")
	switch cleanMethod {
	case "cognition.ai/connection_retry":
		var n connectionRetryNotification
		if json.Unmarshal(params, &n) != nil {
			return nil
		}
		detail := strings.TrimSpace(n.ErrorMessage)
		if detail == "" {
			detail = strings.TrimSpace(n.Cause)
		}
		msg := "[retrying connection"
		if n.Attempt > 0 && n.MaxAttempts > 0 {
			msg = fmt.Sprintf("[retrying connection %d/%d", n.Attempt, n.MaxAttempts)
		} else if n.Attempt > 0 {
			msg = fmt.Sprintf("[retrying connection #%d", n.Attempt)
		}
		if detail != "" {
			msg += ": " + detail
		}
		msg += "]"
		return []core.Event{{Type: core.EventThinking, Content: msg}}

	case "cognition.ai/subagent_started":
		var m subagentStartedMeta
		if json.Unmarshal(params, &m) != nil {
			return nil
		}
		if line := formatSubagentStarted(m); line != "" {
			return []core.Event{{Type: core.EventThinking, Content: line}}
		}

	case "cognition.ai/subagent_completed":
		var m subagentCompletedMeta
		if json.Unmarshal(params, &m) != nil {
			return nil
		}
		if line := formatSubagentCompleted(m); line != "" {
			return []core.Event{{Type: core.EventThinking, Content: line}}
		}

	case "cognition.ai/turn_stats":
		var s turnStatsNotification
		if json.Unmarshal(params, &s) != nil {
			return nil
		}
		a.mu.Lock()
		prev := a.lastStatsModel
		label := strings.TrimSpace(s.ModelLabel)
		if label != "" {
			a.lastStatsModel = label
		}
		hasRefusalFallback := len(a.refusalFallback) > 0
		a.mu.Unlock()
		if hasRefusalFallback && prev != "" && label != "" && !strings.EqualFold(prev, label) {
			return []core.Event{{
				Type: core.EventModelSwitch,
				ModelSwitch: &core.ModelSwitch{
					From:        prev,
					To:          label,
					Reason:      "refusal_fallback",
					Category:    "refusal",
					SessionWide: true,
				},
			}}
		}
	}
	return nil
}

func handleSessionUpdateMeta(sessionID string, params json.RawMessage) []core.Event {
	var env struct {
		Update struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &env) != nil || len(env.Update.Meta) == 0 {
		return nil
	}
	var out []core.Event
	if raw, ok := env.Update.Meta["cognition.ai/subagent_started"]; ok {
		var m subagentStartedMeta
		if json.Unmarshal(raw, &m) == nil {
			if line := formatSubagentStarted(m); line != "" {
				out = append(out, core.Event{Type: core.EventThinking, Content: line, SessionID: sessionID})
			}
		}
	}
	if raw, ok := env.Update.Meta["cognition.ai/subagent_completed"]; ok {
		var m subagentCompletedMeta
		if json.Unmarshal(raw, &m) == nil {
			if line := formatSubagentCompleted(m); line != "" {
				out = append(out, core.Event{Type: core.EventThinking, Content: line, SessionID: sessionID})
			}
		}
	}
	return out
}

func formatSubagentStarted(m subagentStartedMeta) string {
	title := strings.TrimSpace(m.Label)
	if title == "" {
		title = strings.TrimSpace(m.Task)
	}
	if len([]rune(title)) > 80 {
		title = string([]rune(title)[:80]) + "..."
	}
	profile := strings.TrimSpace(m.Profile)
	if title == "" && profile == "" {
		return ""
	}
	if profile != "" && title != "" {
		return fmt.Sprintf("[subagent %s started: %s]", profile, title)
	}
	if profile != "" {
		return fmt.Sprintf("[subagent %s started]", profile)
	}
	return fmt.Sprintf("[subagent started: %s]", title)
}

func formatSubagentCompleted(m subagentCompletedMeta) string {
	status := "completed"
	if m.Success != nil && !*m.Success {
		status = "failed"
	}
	summary := strings.TrimSpace(m.Summary)
	if len([]rune(summary)) > 100 {
		summary = string([]rune(summary)[:100]) + "..."
	}
	if summary != "" {
		return fmt.Sprintf("[subagent %s: %s]", status, summary)
	}
	if strings.TrimSpace(m.AgentID) != "" {
		return fmt.Sprintf("[subagent %s (%s)]", status, strings.TrimSpace(m.AgentID))
	}
	return fmt.Sprintf("[subagent %s]", status)
}
