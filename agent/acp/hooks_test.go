package acp

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type stubChunkFilter struct {
	buf   string
	paths []string
}

func (f *stubChunkFilter) Push(chunk string) string {
	f.buf += chunk
	if strings.Contains(f.buf, "<END>") {
		out := strings.ReplaceAll(f.buf, "<END>", "[CLEAN]")
		f.buf = ""
		f.paths = append(f.paths, "/tmp/out.pdf")
		return out
	}
	return ""
}

func (f *stubChunkFilter) Flush() (string, []string) {
	tail := f.buf
	f.buf = ""
	paths := f.paths
	f.paths = nil
	return tail, paths
}

func TestSystemPrompt_PreservedAcrossPlatformPromptResetAndDedupedOnReplay(t *testing.T) {
	a := &Agent{SystemPrompt: "bridge instructions: cc-connect send --file"}
	a.SetPlatformPrompt("")

	fresh := &acpSession{
		createdFresh: true,
		systemPrompt: a.SystemPrompt,
		promptPrefix: a.promptPrefix,
	}
	got, _ := fresh.preparePrompt("hello", "", nil, nil)
	if !strings.Contains(got, "<system-reminder>\nbridge instructions: cc-connect send --file\n</system-reminder>") {
		t.Fatalf("fresh prompt missing systemPrompt: %q", got)
	}
	second, _ := fresh.preparePrompt("next", "", nil, nil)
	if strings.Contains(second, "<system-reminder>") {
		t.Fatalf("second turn duplicated systemPrompt: %q", second)
	}

	resumed := &acpSession{
		createdFresh: false,
		systemPrompt: a.SystemPrompt,
	}
	resumed.replaying.Store(true)
	resumed.onNotification("session/update", json.RawMessage(`{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"<system-reminder>\ncc-connect send --file\n</system-reminder>\n\nhi"}}}`))
	resumed.replaying.Store(false)
	afterReplay, _ := resumed.preparePrompt("continue", "", nil, nil)
	if strings.Contains(afterReplay, "<system-reminder>") {
		t.Fatalf("replayed session duplicated systemPrompt: %q", afterReplay)
	}

	cliResumed := &acpSession{
		createdFresh: false,
		systemPrompt: a.SystemPrompt,
	}
	firstOnBridge, _ := cliResumed.preparePrompt("continue from cli", "", nil, nil)
	if !strings.Contains(firstOnBridge, "<system-reminder>") {
		t.Fatalf("CLI-originated resumed session missed one-time systemPrompt: %q", firstOnBridge)
	}
}

func TestSoftPreemptMidTurn_CancelsAndContinuesInSameTurn(t *testing.T) {
	sess, wResp, rReq := newTestSession(t, nil)
	sess.softPreemptMidTurn = true
	sess.textFilter = &stubChunkFilter{}

	var mu sync.Mutex
	var prompts []string
	cancelSeen := make(chan struct{})
	firstStarted := make(chan struct{})

	go func() {
		var firstReqID json.RawMessage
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
					Prompt []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				}
				_ = json.Unmarshal(req.Params, &p)
				text := ""
				if len(p.Prompt) > 0 {
					text = p.Prompt[0].Text
				}
				mu.Lock()
				prompts = append(prompts, text)
				n := len(prompts)
				mu.Unlock()
				if n == 1 {
					firstReqID = req.ID
					close(firstStarted)
				} else {
					_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"test-session-id","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done <END>"}}}}`+"\n")
					_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":{"stopReason":"end_turn"}}`+"\n")
				}
			case "session/cancel":
				close(cancelSeen)
				_, _ = io.WriteString(wResp, `{"jsonrpc":"2.0","id":`+string(firstReqID)+`,"result":{"stopReason":"cancelled"}}`+"\n")
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		errCh <- sess.Send("initial task", "", nil, nil)
	}()

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first prompt never started")
	}

	if err := sess.Send("only write the first 3 sections", "", nil, nil); err != nil {
		t.Fatalf("mid-turn Send error = %v", err)
	}

	select {
	case <-cancelSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("session/cancel was not sent")
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("outer Send error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("outer Send did not finish")
	}

	var gotText string
	var resultCount int
	var gotResult core.Event
	for len(sess.events) > 0 {
		ev := <-sess.events
		if ev.Type == core.EventText {
			gotText += ev.Content
		}
		if ev.Type == core.EventResult {
			resultCount++
			gotResult = ev
		}
	}
	if resultCount != 1 {
		t.Fatalf("EventResult count = %d, want 1", resultCount)
	}
	if gotText != "done [CLEAN]" {
		t.Fatalf("gotText = %q, want %q", gotText, "done [CLEAN]")
	}
	if len(gotResult.AttachmentPaths) != 1 || gotResult.AttachmentPaths[0] != "/tmp/out.pdf" {
		t.Fatalf("AttachmentPaths = %#v, want [/tmp/out.pdf]", gotResult.AttachmentPaths)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 2 || !strings.Contains(prompts[1], "only write the first 3 sections") {
		t.Fatalf("prompts = %#v", prompts)
	}
}
