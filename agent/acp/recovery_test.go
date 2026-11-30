package acp

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestDispatchPrompt_RecoversFromModelProviderUnavailable(t *testing.T) {
	s, wResp, rReq := newTestSession(t, nil)
	s.absorbConfigOptions([]acpConfigOption{{
		ID:           "reasoning_effort",
		Category:     "thought_level",
		CurrentValue: "high",
		Options: []acpConfigOptionChoice{
			{Value: "low", Name: "Low"},
			{Value: "medium", Name: "Medium"},
			{Value: "high", Name: "High"},
		},
	}})

	var steps []string
	go func() {
		sc := bufio.NewScanner(rReq)
		for sc.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				continue
			}
			switch req.Method {
			case "session/prompt":
				var p struct {
					SessionID string `json:"sessionId"`
					Prompt    []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				}
				_ = json.Unmarshal(req.Params, &p)
				txt := ""
				if len(p.Prompt) > 0 {
					txt = p.Prompt[0].Text
				}
				if len(steps) == 0 {
					steps = append(steps, "prompt:first")
					// Simulate partial assistant output with messageId, followed by Droid's
					// synthetic un-ID'd error chunk right before the -32603 RPC error.
					_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","messageId":"m1","content":{"type":"text","text":"Step 1 done. "}}}}`+"\n")
					_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n\nError: Your request to the LLM failed due to network issues. Please try again later."}}}}`+"\n")
					_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"error":{"code":-32603,"message":"Internal error: Your request to the LLM failed due to network issues. Please try again later.","data":{"sessionId":"test-session-id","reason":"model_provider_unavailable"}}}`+"\n")
				} else {
					steps = append(steps, "prompt:recovery")
					if !strings.Contains(txt, "split any large code") {
						t.Errorf("recovery prompt missing split guidance: %q", txt)
					}
					_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","messageId":"m2","content":{"type":"text","text":"PPTX generated."}}}}`+"\n")
					_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":{"stopReason":"end_turn","usage":{"inputTokens":120,"outputTokens":45,"cachedReadTokens":300}}}`+"\n")
				}
			case "session/set_config_option":
				var p struct {
					ConfigID string `json:"configId"`
					Value    string `json:"value"`
				}
				_ = json.Unmarshal(req.Params, &p)
				steps = append(steps, "effort:"+p.Value)
				_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":{"configOptions":[{"id":"reasoning_effort","category":"thought_level","currentValue":"`+p.Value+`","options":[{"value":"low"},{"value":"medium"},{"value":"high"}]}]}}`+"\n")
			}
		}
	}()

	if err := s.Send("Build the 11-slide PPTX", "msg-1", nil, nil); err != nil {
		t.Fatalf("Send returned error despite successful recovery: %v", err)
	}

	wantSteps := "prompt:first,effort:medium,prompt:recovery,effort:high"
	if got := strings.Join(steps, ","); got != wantSteps {
		t.Fatalf("RPC sequence = %q, want %q", got, wantSteps)
	}
	if got := s.GetReasoningEffort(); got != "high" {
		t.Fatalf("restored effort = %q, want high", got)
	}
	if got := s.promptInFlight.Load(); got != 0 {
		t.Fatalf("promptInFlight = %d, want 0", got)
	}

	var texts []string
	var gotResult bool
	deadline := time.After(2 * time.Second)
	for !gotResult {
		select {
		case ev := <-s.Events():
			switch ev.Type {
			case core.EventError:
				t.Fatalf("unexpected EventError after recovery: %v", ev.Error)
			case core.EventText:
				texts = append(texts, ev.Content)
			case core.EventResult:
				if ev.InputTokens != 120 || ev.OutputTokens != 45 || ev.CacheReadInputTokens != 300 {
					t.Fatalf("unexpected result tokens: %+v", ev)
				}
				gotResult = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventResult")
		}
	}
	combined := strings.Join(texts, "")
	if combined != "Step 1 done. PPTX generated." {
		t.Fatalf("combined EventText = %q, want %q", combined, "Step 1 done. PPTX generated.")
	}
}

func TestDispatchPrompt_ModelProviderUnavailableRecoveryFailsOnce(t *testing.T) {
	s, wResp, rReq := newTestSession(t, nil)
	s.absorbConfigOptions([]acpConfigOption{{
		ID:           "reasoning_effort",
		Category:     "thought_level",
		CurrentValue: "high",
		Options: []acpConfigOptionChoice{
			{Value: "medium", Name: "Medium"},
			{Value: "high", Name: "High"},
		},
	}})

	promptCalls := 0
	go func() {
		sc := bufio.NewScanner(rReq)
		for sc.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				continue
			}
			switch req.Method {
			case "session/prompt":
				promptCalls++
				_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"error":{"code":-32603,"message":"Internal error: Your request to the LLM failed due to network issues. Please try again later.","data":{"sessionId":"test-session-id","reason":"model_provider_unavailable"}}}`+"\n")
			case "session/set_config_option":
				var p struct {
					Value string `json:"value"`
				}
				_ = json.Unmarshal(req.Params, &p)
				_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":{"configOptions":[{"id":"reasoning_effort","category":"thought_level","currentValue":"`+p.Value+`","options":[{"value":"medium"},{"value":"high"}]}]}}`+"\n")
			}
		}
	}()

	err := s.Send("Build PPTX", "msg-2", nil, nil)
	if err == nil {
		t.Fatal("expected error when recovery also fails")
	}
	if promptCalls != 2 {
		t.Fatalf("promptCalls = %d, want 2 (1 initial + 1 recovery)", promptCalls)
	}
	if got := s.GetReasoningEffort(); got != "high" {
		t.Fatalf("effort after failed recovery = %q, want high", got)
	}
	if got := s.promptInFlight.Load(); got != 0 {
		t.Fatalf("promptInFlight = %d, want 0", got)
	}

	select {
	case ev := <-s.Events():
		if ev.Type != core.EventError || ev.Error == nil {
			t.Fatalf("expected EventError, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventError")
	}
}

func TestDispatchPrompt_NonRecoverableErrorDoesNotRetry(t *testing.T) {
	s, wResp, rReq := newTestSession(t, nil)
	promptCalls := 0
	go func() {
		sc := bufio.NewScanner(rReq)
		for sc.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				continue
			}
			if req.Method == "session/prompt" {
				promptCalls++
				_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"error":{"code":-32603,"message":"Internal error: quota exhausted","data":{"reason":"quota_exhausted"}}}`+"\n")
			}
		}
	}()

	if err := s.Send("hello", "msg-3", nil, nil); err == nil {
		t.Fatal("expected error")
	}
	if promptCalls != 1 {
		t.Fatalf("promptCalls = %d, want 1", promptCalls)
	}
}

func TestSetReasoningEffort_UpdatesActiveSessionLive(t *testing.T) {
	a, err := New(map[string]any{"command": "true"})
	if err != nil {
		t.Fatal(err)
	}
	agent := a.(*Agent)
	s, wResp, rReq := newTestSession(t, agent)
	s.absorbConfigOptions([]acpConfigOption{{
		ID:           "reasoning_effort",
		Category:     "thought_level",
		CurrentValue: "high",
		Options: []acpConfigOptionChoice{
			{Value: "medium", Name: "Medium"},
			{Value: "high", Name: "High"},
		},
	}})
	agent.reportActiveSession(s)

	scriptACP(t, rReq, wResp, func(method string, params json.RawMessage) (string, string) {
		if method != "session/set_config_option" {
			return "", "unexpected " + method
		}
		return `{"configOptions":[{"id":"reasoning_effort","category":"thought_level","currentValue":"medium","options":[{"value":"medium"},{"value":"high"}]}]}`, ""
	})

	agent.SetReasoningEffort("medium")
	if got := s.GetReasoningEffort(); got != "medium" {
		t.Fatalf("live session effort = %q, want medium", got)
	}
	if got := agent.GetReasoningEffort(); got != "medium" {
		t.Fatalf("agent effort = %q, want medium", got)
	}
}
