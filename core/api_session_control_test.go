package core

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

type apiControlStubSession struct {
	mu           sync.Mutex
	events       chan Event
	alive        atomic.Bool
	activeTurn   bool
	steeredMsgs  []string
	cancelCalls  int
	closeCalls   int
	steerErr     error
	cancelErr    error
	supportSteer bool
}

func newAPIControlStubSession(activeTurn, supportSteer bool) *apiControlStubSession {
	s := &apiControlStubSession{
		events:       make(chan Event, 8),
		activeTurn:   activeTurn,
		supportSteer: supportSteer,
	}
	s.alive.Store(true)
	return s
}

func (s *apiControlStubSession) Send(string, string, []ImageAttachment, []FileAttachment) error {
	return nil
}
func (s *apiControlStubSession) RespondPermission(string, PermissionResult) error { return nil }
func (s *apiControlStubSession) Events() <-chan Event                             { return s.events }
func (s *apiControlStubSession) CurrentSessionID() string                         { return "ctrl-sid" }
func (s *apiControlStubSession) Alive() bool                                      { return s.alive.Load() }
func (s *apiControlStubSession) Close() error {
	s.mu.Lock()
	s.closeCalls++
	s.mu.Unlock()
	s.alive.Store(false)
	return nil
}
func (s *apiControlStubSession) CancelTurn() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelCalls++
	if s.cancelErr != nil {
		return s.cancelErr
	}
	s.activeTurn = false
	return nil
}

// apiSteerableStubSession wraps apiControlStubSession to opt into UserInputSteerer.
type apiSteerableStubSession struct {
	*apiControlStubSession
}

func (s *apiSteerableStubSession) SteerUserInput(prompt string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steerErr != nil {
		return false, s.steerErr
	}
	if !s.activeTurn {
		return false, nil
	}
	s.steeredMsgs = append(s.steeredMsgs, prompt)
	return true, nil
}

func newTestControlAPIServer(t *testing.T, multiWorkspace bool) (*APIServer, *Engine) {
	t.Helper()
	e := NewEngine("agy_cli_bot", &stubAgent{}, nil, "", LangEnglish)
	e.multiWorkspace = multiWorkspace
	srv := &APIServer{
		mux:     http.NewServeMux(),
		engines: map[string]*Engine{"agy_cli_bot": e},
	}
	srv.mux.HandleFunc("/session/cancel", srv.handleSessionCancel)
	srv.mux.HandleFunc("/session/steer", srv.handleSessionSteer)
	return srv, e
}

func postAPIJSON(t *testing.T, srv *APIServer, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func TestAPISessionSteer_ActiveIdleAndSiblingIsolation(t *testing.T) {
	srv, e := newTestControlAPIServer(t, true)
	s1 := &apiSteerableStubSession{newAPIControlStubSession(true, true)}
	s2 := &apiSteerableStubSession{newAPIControlStubSession(true, true)}
	sNoSteer := newAPIControlStubSession(true, false)

	e.interactiveMu.Lock()
	e.interactiveStates["/Users/hct/finsearch:feishu:chat-1:u1"] = &interactiveState{agentSession: s1}
	e.interactiveStates["/Users/hct/finsearch:feishu:chat-2:u2"] = &interactiveState{agentSession: s2}
	e.interactiveStates["/Users/hct/biz:feishu:chat-3:u3"] = &interactiveState{agentSession: sNoSteer}
	e.interactiveMu.Unlock()

	// 1. Steer chat-1 using unprefixed session key: only s1 receives the guidance.
	rec := postAPIJSON(t, srv, "/session/steer", SessionSteerRequest{
		Project:    "agy_cli_bot",
		SessionKey: "feishu:chat-1:u1",
		Message:    "fix universal AST parser",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("steer active status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status     string `json:"status"`
		Steered    bool   `json:"steered"`
		SessionKey string `json:"session_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "steered" || !resp.Steered || resp.SessionKey != "/Users/hct/finsearch:feishu:chat-1:u1" {
		t.Fatalf("unexpected steer response: %+v", resp)
	}
	s1.mu.Lock()
	gotS1 := append([]string(nil), s1.steeredMsgs...)
	s1.mu.Unlock()
	s2.mu.Lock()
	gotS2 := append([]string(nil), s2.steeredMsgs...)
	s2.mu.Unlock()
	if len(gotS1) != 1 || gotS1[0] != "fix universal AST parser" {
		t.Fatalf("s1 steeredMsgs = %v", gotS1)
	}
	if len(gotS2) != 0 {
		t.Fatalf("sibling s2 should not be steered, got %v", gotS2)
	}

	// 2. Idle session reports status=idle, steered=false without error.
	s1.mu.Lock()
	s1.activeTurn = false
	s1.mu.Unlock()
	rec = postAPIJSON(t, srv, "/session/steer", SessionSteerRequest{
		Project:    "agy_cli_bot",
		SessionKey: "feishu:chat-1:u1",
		Message:    "check again",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("steer idle status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "idle" || resp.Steered {
		t.Fatalf("unexpected idle steer response: %+v", resp)
	}

	// 3. Session without UserInputSteerer returns 501 Not Implemented.
	rec = postAPIJSON(t, srv, "/session/steer", SessionSteerRequest{
		Project:    "agy_cli_bot",
		SessionKey: "feishu:chat-3:u3",
		Message:    "hello",
	})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("unsupported steer status = %d, want 501 (body=%s)", rec.Code, rec.Body.String())
	}

	// 4. Ambiguous empty session_key with multiple active sessions fails closed with 400.
	rec = postAPIJSON(t, srv, "/session/steer", SessionSteerRequest{
		Project: "agy_cli_bot",
		Message: "ambiguous",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous steer status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestAPISessionCancel_CancelsOnlyTargetSession(t *testing.T) {
	srv, e := newTestControlAPIServer(t, true)
	s1 := &apiSteerableStubSession{newAPIControlStubSession(true, true)}
	s2 := &apiSteerableStubSession{newAPIControlStubSession(true, true)}

	e.interactiveMu.Lock()
	e.interactiveStates["/Users/hct/finsearch:feishu:chat-s9:u1"] = &interactiveState{agentSession: s1}
	e.interactiveStates["/Users/hct/finsearch:feishu:chat-answer:u1"] = &interactiveState{agentSession: s2}
	e.interactiveMu.Unlock()

	rec := postAPIJSON(t, srv, "/session/cancel", SessionCancelRequest{
		Project:    "agy_cli_bot",
		SessionKey: "feishu:chat-s9:u1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status     string `json:"status"`
		Cancelled  bool   `json:"cancelled"`
		SessionKey string `json:"session_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "cancelled" || !resp.Cancelled || resp.SessionKey != "/Users/hct/finsearch:feishu:chat-s9:u1" {
		t.Fatalf("unexpected cancel response: %+v", resp)
	}

	s1.mu.Lock()
	s1Cancels, s1Closes := s1.cancelCalls, s1.closeCalls
	s1.mu.Unlock()
	s2.mu.Lock()
	s2Cancels, s2Closes := s2.cancelCalls, s2.closeCalls
	s2.mu.Unlock()

	if s1Cancels != 1 || s1Closes != 0 || !s1.Alive() {
		t.Fatalf("target s1 expected graceful CancelTurn=1 Close=0 Alive=true; got cancel=%d close=%d alive=%v", s1Cancels, s1Closes, s1.Alive())
	}
	if s2Cancels != 0 || s2Closes != 0 || !s2.Alive() {
		t.Fatalf("sibling answer session s2 must be untouched; got cancel=%d close=%d alive=%v", s2Cancels, s2Closes, s2.Alive())
	}

	// Cancelling a non-existent session is idempotent and returns status=idle.
	rec = postAPIJSON(t, srv, "/session/cancel", SessionCancelRequest{
		Project:    "agy_cli_bot",
		SessionKey: "feishu:unknown:u9",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel idle status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "idle" || resp.Cancelled {
		t.Fatalf("unexpected cancel idle response: %+v", resp)
	}
}
