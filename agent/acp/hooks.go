package acp

import (
	"encoding/json"
	"fmt"
	"strings"
)

// TextChunkFilter transforms streamed assistant text chunks in order and
// collects validated output attachment paths to attach to EventResult.
type TextChunkFilter interface {
	Push(chunk string) string
	Flush() (tail string, attachmentPaths []string)
}

func (s *acpSession) pushTextFilter(chunk string) string {
	if s.textFilter == nil || chunk == "" {
		return chunk
	}
	s.textFilterMu.Lock()
	defer s.textFilterMu.Unlock()
	return s.textFilter.Push(chunk)
}

func (s *acpSession) flushTextFilter() (string, []string) {
	if s.textFilter == nil {
		return "", nil
	}
	s.textFilterMu.Lock()
	defer s.textFilterMu.Unlock()
	return s.textFilter.Flush()
}

func (s *acpSession) maybeNoteReplayedSystemPrompt(params json.RawMessage) {
	if s.systemPrompt == "" || s.sawSystemPrompt.Load() {
		return
	}
	kind, update, _ := peekSessionUpdate(params)
	if kind != "user_message_chunk" {
		return
	}
	raw := string(update)
	if strings.Contains(raw, "cc-connect send") || strings.Contains(raw, "cc-connect-instructions") {
		s.sawSystemPrompt.Store(true)
	}
}

func (s *acpSession) enqueueSoftPreempt(prompt string) error {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil
	}
	if s.hasPendingInteractiveRequest() {
		return fmt.Errorf("acp: waiting for a permission or question answer")
	}
	s.preemptMu.Lock()
	s.preemptPrompts = append(s.preemptPrompts, prompt)
	idx := len(s.preemptPrompts) - 1
	s.preemptMu.Unlock()

	if err := s.CancelTurn(); err != nil {
		s.preemptMu.Lock()
		if idx < len(s.preemptPrompts) && s.preemptPrompts[idx] == prompt {
			s.preemptPrompts = append(s.preemptPrompts[:idx], s.preemptPrompts[idx+1:]...)
		}
		s.preemptMu.Unlock()
		return fmt.Errorf("acp: cancel for mid-turn supplement: %w", err)
	}
	return nil
}

func (s *acpSession) takeSoftPreemptPrompt() string {
	s.preemptMu.Lock()
	defer s.preemptMu.Unlock()
	if len(s.preemptPrompts) == 0 {
		return ""
	}
	joined := strings.Join(s.preemptPrompts, "\n\n")
	s.preemptPrompts = nil
	return joined
}
