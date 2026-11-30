package acp

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
)

const (
	providerUnavailableReason = "model_provider_unavailable"
	transientProviderErrText  = "Error: Your request to the LLM failed due to network issues. Please try again later."

	providerUnavailableRecoveryPrompt = "[System recovery notice: Your previous model request timed out after 5 minutes of stream inactivity before producing a tool call or final answer (commonly caused by long reasoning or buffering an oversized single-step Script/Create/Edit tool call). Earlier messages and completed tool calls in this turn are already preserved in this session. Continue from where you left off without redoing completed work: keep reasoning brief, and split any large code, HTML, PPTX, or document generation (>200 lines or ~8 KB) into multiple smaller incremental tool calls or helper scripts instead of a single large tool call.]"
)

func isRecoverableProviderUnavailable(err error) bool {
	var rpcErr *rpcErrPayload
	if !errors.As(err, &rpcErr) || rpcErr == nil || len(rpcErr.Data) == 0 {
		return false
	}
	var data struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(rpcErr.Data, &data) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(data.Reason), providerUnavailableReason)
}

func isTransientProviderErrorChunk(params json.RawMessage) bool {
	kind, update, _ := peekSessionUpdate(params)
	if kind != "agent_message_chunk" {
		return false
	}
	var u struct {
		MessageID string `json:"messageId"`
		Content   struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(update, &u) != nil {
		return false
	}
	if strings.TrimSpace(u.MessageID) != "" {
		return false
	}
	return strings.TrimSpace(u.Content.Text) == transientProviderErrText
}

func pickRecoveryThoughtLevel(opt acpConfigOption) string {
	cur := strings.ToLower(strings.TrimSpace(opt.CurrentValue.String()))
	var candidates []string
	switch cur {
	case "", "max", "xhigh", "high", "enabled":
		candidates = []string{"medium", "low"}
	case "medium":
		candidates = []string{"low"}
	default:
		return ""
	}
	for _, cand := range candidates {
		matched, _ := matchConfigChoice(opt, cand)
		if matched != "" && !strings.EqualFold(matched, cur) {
			return matched
		}
	}
	return ""
}

func (s *acpSession) recoverProviderUnavailable(sid string) (json.RawMessage, error) {
	prevEffort := ""
	recoveryEffort := ""
	if opt, ok := s.thoughtLevelOption(); ok {
		prevEffort = strings.TrimSpace(opt.CurrentValue.String())
		recoveryEffort = pickRecoveryThoughtLevel(opt)
		if recoveryEffort != "" && s.SetLiveReasoningEffort(recoveryEffort) && prevEffort != "" {
			defer func() {
				if s.alive.Load() && s.ctx.Err() == nil {
					s.SetLiveReasoningEffort(prevEffort)
				}
			}()
		} else {
			recoveryEffort = ""
		}
	}

	slog.Warn("acp: recovering from model_provider_unavailable",
		"session_id", sid,
		"prev_effort", prevEffort,
		"recovery_effort", recoveryEffort,
	)

	res, err := s.tr.call(s.ctx, "session/prompt", map[string]any{
		"sessionId": sid,
		"prompt":    buildPromptBlocks(providerUnavailableRecoveryPrompt, nil, false),
	})
	if err != nil {
		slog.Warn("acp: recovery prompt failed", "session_id", sid, "error", err)
		return nil, err
	}
	slog.Info("acp: recovered from model_provider_unavailable", "session_id", sid)
	return res, nil
}
