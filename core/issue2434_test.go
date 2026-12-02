package core

import (
	"strings"
	"testing"
	"time"
)

// A standalone marker in the last assistant segment must not attach to the
// previous narration and become visible to the user.
func TestIssue2434_StandaloneNoReplyAfterNarration(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	key := "test:issue2434"
	session := e.sessions.GetOrCreateActive(key)
	agentSession := newControllableSession("issue2434")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state
	agentSession.events <- Event{Type: EventText, Content: "I started the background checks."}
	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventResult, Done: true}
	e.processInteractiveEvents(state, session, e.sessions, key, "m-issue2434", time.Now(), nil, nil, state.replyCtx, 0)
	joined := strings.Join(p.getSent(), "\n")
	if !strings.Contains(joined, "I started the background checks.") {
		t.Fatalf("visible narration was lost: %q", joined)
	}
	if strings.Contains(joined, "NO_REPLY") {
		t.Fatalf("standalone silent marker leaked into chat: %q", joined)
	}
}

func TestIssue2434_QuotedNoReplyAcrossTextEvents(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	key := "test:issue2434-quoted"
	session := e.sessions.GetOrCreateActive(key)
	agentSession := newControllableSession("issue2434-quoted")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state
	agentSession.events <- Event{Type: EventText, Content: "The token \""}
	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventText, Content: "\" is reserved."}
	agentSession.events <- Event{Type: EventResult, Done: true}
	e.processInteractiveEvents(state, session, e.sessions, key, "m-issue2434-quoted", time.Now(), nil, nil, state.replyCtx, 0)
	if joined := strings.Join(p.getSent(), "\n"); !strings.Contains(joined, "The token \"NO_REPLY\" is reserved.") {
		t.Fatalf("quoted marker was lost: %q", joined)
	}
}

func TestStripSilentLines(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		want      string
		wantStrip bool
	}{
		{
			name:      "leading repeated NO_REPLY lines",
			in:        "NO_REPLY\n\nNO_REPLY\n\nFinal report",
			want:      "Final report",
			wantStrip: true,
		},
		{
			name:      "mid-turn repeated NO_REPLY lines between paragraphs",
			in:        "Step 1 done.\n\nNO_REPLY\n\nNO_REPLY\n\nStep 2 done.",
			want:      "Step 1 done.\n\nStep 2 done.",
			wantStrip: true,
		},
		{
			name:      "trailing repeated NO_REPLY lines",
			in:        "All done.\n\nNO_REPLY\n\nNO_REPLY",
			want:      "All done.",
			wantStrip: true,
		},
		{
			name:      "pure repeated NO_REPLY lines",
			in:        "NO_REPLY\n\n  no_reply  \n",
			want:      "",
			wantStrip: true,
		},
		{
			name:      "inline quoted NO_REPLY preserved",
			in:        `The token "NO_REPLY" is reserved.`,
			want:      `The token "NO_REPLY" is reserved.`,
			wantStrip: false,
		},
		{
			name:      "fenced code block NO_REPLY preserved",
			in:        "Example:\n```\nNO_REPLY\n```\nDone.",
			want:      "Example:\n```\nNO_REPLY\n```\nDone.",
			wantStrip: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, stripped := stripSilentLines(tc.in)
			if got != tc.want || stripped != tc.wantStrip {
				t.Fatalf("stripSilentLines(%q) = (%q, %v), want (%q, %v)", tc.in, got, stripped, tc.want, tc.wantStrip)
			}
		})
	}
}

func TestCouldBeSilentPrefix_MultipleLines(t *testing.T) {
	for _, s := range []string{"", "NO_", "NO_REPLY", "NO_REPLY\n\n", "NO_REPLY\n\nNO_", "NO_REPLY\n\nNO_REPLY"} {
		if !couldBeSilentPrefix(s) {
			t.Errorf("couldBeSilentPrefix(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"Note", "NO_REPLY\n\nDone", "Hello\nNO_REPLY"} {
		if couldBeSilentPrefix(s) {
			t.Errorf("couldBeSilentPrefix(%q) = true, want false", s)
		}
	}
}

func TestProcessInteractiveEvents_SuppressesMidTurnNoReplyBeforeToolUse(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode:             "full",
		CardMode:         "legacy",
		ThinkingMessages: false,
		ToolMessages:     true,
	})

	key := "test:midturn-noreply"
	session := e.sessions.GetOrCreateActive(key)
	agentSession := newControllableSession("midturn-noreply")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state

	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventToolUse, ToolName: "run_command", ToolInput: "echo 1"}
	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventToolUse, ToolName: "run_command", ToolInput: "echo 2"}
	agentSession.events <- Event{Type: EventText, Content: "Final report ready."}
	agentSession.events <- Event{Type: EventResult, Done: true}

	e.processInteractiveEvents(state, session, e.sessions, key, "m-midturn", time.Now(), nil, nil, state.replyCtx, 0)

	sent := p.getSent()
	joined := strings.Join(sent, "\n")
	if strings.Contains(joined, "NO_REPLY") {
		t.Fatalf("mid-turn NO_REPLY leaked into sent messages: %#v", sent)
	}
	if !strings.Contains(joined, "Final report ready.") {
		t.Fatalf("final report missing from sent messages: %#v", sent)
	}
	for _, h := range session.GetHistory(0) {
		if h.Role == "assistant" && strings.Contains(h.Content, "NO_REPLY") {
			t.Fatalf("mid-turn NO_REPLY leaked into assistant history: %q", h.Content)
		}
	}
}

func TestProcessInteractiveEvents_SuppressesEmbeddedMultiLineNoReply(t *testing.T) {
	cases := []struct {
		name     string
		chunks   []string
		wantText string
	}{
		{
			name:     "leading repeated markers",
			chunks:   []string{"NO_REPLY\n\nNO_REPLY\n\nAll checks passed."},
			wantText: "All checks passed.",
		},
		{
			name:     "mid-response repeated markers",
			chunks:   []string{"Starting deploy.\n\nNO_REPLY\n\nNO_REPLY\n\nDeploy complete."},
			wantText: "Starting deploy.\n\nDeploy complete.",
		},
		{
			name:     "multiple bare segments then content",
			chunks:   []string{"NO_REPLY", "NO_REPLY", "Done."},
			wantText: "Done.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
			defer e.cancel()
			key := "test:multiline-" + tc.name
			session := e.sessions.GetOrCreateActive(key)
			agentSession := newControllableSession("ml-" + tc.name)
			state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx"}
			e.interactiveStates[key] = state

			for _, ch := range tc.chunks {
				agentSession.events <- Event{Type: EventText, Content: ch}
			}
			agentSession.events <- Event{Type: EventResult, Done: true}

			e.processInteractiveEvents(state, session, e.sessions, key, "m-ml", time.Now(), nil, nil, state.replyCtx, 0)

			sent := p.getSent()
			joined := strings.Join(sent, "\n")
			if strings.Contains(joined, "NO_REPLY") {
				t.Fatalf("NO_REPLY leaked into output: %#v", sent)
			}
			if !strings.Contains(joined, tc.wantText) {
				t.Fatalf("output = %q, want substring %q", joined, tc.wantText)
			}
		})
	}
}

func TestProcessInteractiveEvents_PureMultipleNoReplyAcrossToolsStaysSilent(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.SetDisplayConfig(DisplayCfg{
		Mode:             "quiet",
		CardMode:         "legacy",
		ThinkingMessages: false,
		ToolMessages:     false,
	})

	key := "test:pure-multi-noreply"
	session := e.sessions.GetOrCreateActive(key)
	agentSession := newControllableSession("pure-multi-noreply")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "ctx"}
	e.interactiveStates[key] = state

	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventToolUse, ToolName: "run_command", ToolInput: "check"}
	agentSession.events <- Event{Type: EventText, Content: "NO_REPLY"}
	agentSession.events <- Event{Type: EventResult, Done: true}

	e.processInteractiveEvents(state, session, e.sessions, key, "m-pure", time.Now(), nil, nil, state.replyCtx, 0)

	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("expected silent turn with zero messages, got %#v", sent)
	}
}
