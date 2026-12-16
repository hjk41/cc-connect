package antigravity

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func dummyAgyBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		path := filepath.Join(dir, "fake-agy.cmd")
		if err := os.WriteFile(path, []byte("@exit /b 0\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := filepath.Join(dir, "fake-agy")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func stopAgentAndWaitModels(t *testing.T, a *Agent) {
	t.Helper()
	t.Cleanup(func() {
		_ = a.Stop()
		a.modelsMu.Lock()
		done := a.modelsFetching
		a.modelsMu.Unlock()
		if done != nil {
			<-done
		}
	})
}

func TestWorkspaceAgentOptions_PropagatesTimeoutAndCommand(t *testing.T) {
	bin := dummyAgyBinary(t)

	for _, tc := range []struct {
		name    string
		timeout any
		want    time.Duration
	}{
		{"omitted", nil, 0},
		{"zero", 0, 0},
		{"negative", int64(-5), 0},
		{"int", 7, 7 * time.Minute},
		{"int64", int64(60), 60 * time.Minute},
		{"float64", float64(3), 3 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original, err := New(map[string]any{
				"cmd":          []string{bin, "extra-arg"},
				"work_dir":     t.TempDir(),
				"timeout_mins": tc.timeout,
			})
			if err != nil {
				t.Fatal(err)
			}
			agent := original.(*Agent)
			stopAgentAndWaitModels(t, agent)

			opts := agent.WorkspaceAgentOptions()
			if _, ok := opts["work_dir"]; ok {
				t.Error("workspace snapshot must omit work_dir")
			}
			gotCmd, ok := opts["cmd"].([]string)
			if !ok || len(gotCmd) != 2 || gotCmd[0] != bin || gotCmd[1] != "extra-arg" {
				t.Errorf("cmd = %#v, want [%q extra-arg]", opts["cmd"], bin)
			}
			gotTimeout, ok := opts["timeout_mins"]
			if tc.want == 0 {
				if ok {
					t.Errorf("timeout_mins = %v, want omitted", gotTimeout)
				}
			} else if gotTimeout != int64(tc.want/time.Minute) {
				t.Errorf("timeout_mins = %v, want %d", gotTimeout, int64(tc.want/time.Minute))
			}

			opts["work_dir"] = t.TempDir()
			rebuilt, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			rebuiltAgent := rebuilt.(*Agent)
			stopAgentAndWaitModels(t, rebuiltAgent)
			if got := rebuiltAgent.timeout; got != tc.want {
				t.Errorf("rebuilt timeout = %v, want %v", got, tc.want)
			}
		})
	}
}
