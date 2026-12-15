package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func doctorPlistFixture(work string) string {
	return fmt.Sprintf(`<plist version="1.0"><dict><key>Label</key><string>com.cc-connect.service</string><key>ProgramArguments</key><array><string>/bin/cc-connect</string></array><key>WorkingDirectory</key><string>%s</string><key>EnvironmentVariables</key><dict><key>HOME</key><string>/daemon-home</string><key>PATH</key><string>/same-path</string><key>API_TOKEN</key><string>sentinel-secret</string></dict></dict></plist>`, work)
}

func doctorWindowsFixture(work string) string {
	return "$ErrorActionPreference = 'Stop'\r\n$env:PATH = '/same-path'\r\n$env:Api_Token = 'sentinel''secret'\r\nSet-Location -LiteralPath '" + strings.ReplaceAll(work, "'", "''") + "'\r\nwhile ($true) {\r\n  & 'C:\\cc-connect.exe'\r\n  $exitCode = $LASTEXITCODE\r\n  if ($exitCode -eq 0) { exit 0 }\r\n  Start-Sleep -Seconds 10\r\n}\r\n"
}

func doctorWindowsVBSFixture(work string) string {
	return "Option Explicit\r\nDim shell, processEnv, exitCode\r\nSet shell = CreateObject(\"WScript.Shell\")\r\nSet processEnv = shell.Environment(\"Process\")\r\nprocessEnv(\"PATH\") = \"/same-path\"\r\nprocessEnv(\"Api_Token\") = \"sentinel\"\"secret\"\r\nshell.CurrentDirectory = \"" + strings.ReplaceAll(work, "\"", "\"\"") + "\"\r\nDo\r\n  exitCode = shell.Run(Chr(34) & \"C:\\cc-connect.exe\" & Chr(34), 0, True)\r\n  If exitCode = 0 Then WScript.Quit 0\r\n  WScript.Sleep 10000\r\nLoop\r\n"
}

func TestDoctorServiceDefinitionRecordsIntentWithoutValues(t *testing.T) {
	for _, tc := range []struct {
		name, goos, relPath string
		fixture             func(string) string
	}{
		{"darwin", "darwin", filepath.Join("Library", "LaunchAgents", "com.cc-connect.service.plist"), doctorPlistFixture},
		{"windows-vbs", "windows", filepath.Join(".cc-connect", "cc-connect-daemon.vbs"), doctorWindowsVBSFixture},
		{"windows-ps1", "windows", filepath.Join(".cc-connect", "cc-connect-daemon.ps1"), doctorWindowsFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			work := t.TempDir()
			config := filepath.Join(work, "config.toml")
			if err := os.WriteFile(config, []byte("# config"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(home, tc.relPath)
			body := tc.fixture(work)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			r := inspectDefinitionFor(tc.goos, home, config, []string{"API_TOKEN", "MISSING"}, func(key string) string {
				if key == "PATH" {
					return "/same-path"
				}
				return "/terminal-home"
			})
			if r.Status != "observed" || r.Reason != "installation_intent_only_runtime_unverified" {
				t.Fatalf("report=%+v", r)
			}
			checks := map[string]string{}
			for _, c := range r.Checks {
				checks[c.Name] = c.Status
			}
			if checks["PATH"] != "recorded_same" || checks["API_TOKEN"] != "recorded_present" || checks["MISSING"] != "not_recorded" || checks["config_candidate"] != "recorded_same" {
				t.Fatalf("checks=%v", checks)
			}
			if tc.goos == "darwin" && checks["HOME"] != "recorded_different" {
				t.Fatal(checks)
			}
			if tc.goos == "windows" && checks["USERPROFILE"] != "not_recorded" {
				t.Fatal(checks)
			}
			encoded, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"sentinel-secret", "sentinel'secret", "sentinel\"secret", "/daemon-home", "/same-path", work} {
				if strings.Contains(string(encoded), secret) {
					t.Fatalf("value leaked: %s", encoded)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != body {
				t.Fatal("inspection changed definition")
			}
		})
	}
}

func TestDoctorDefinitionRejectsAmbiguousOrCustomFiles(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"com.cc-connect.service.plist", "com.cc-connect.retry.plist"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(doctorPlistFixture("/work")), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := inspectDefinitionFor("darwin", home, "missing", nil, func(string) string { return "" })
	if r.Status != "unknown" || r.Reason != "multiple_service_definitions" {
		t.Fatal(r)
	}
	for _, body := range []string{
		strings.Replace(doctorPlistFixture("/work"), "</dict></plist>", "<key>Program</key><string>/bin/sh</string></dict></plist>", 1),
		doctorPlistFixture("/work") + doctorPlistFixture("/other"),
		strings.Replace(doctorPlistFixture("/work"), "<key>PATH</key>", "<key>HOME</key>", 1),
	} {
		if parseDoctorPlist([]byte(body), nil) != nil {
			t.Fatal("custom/ambiguous plist accepted")
		}
	}
	winDir := filepath.Join(home, ".cc-connect")
	if err := os.MkdirAll(winDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(winDir, "cc-connect-daemon.vbs"), []byte(doctorWindowsVBSFixture("/work")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(winDir, "cc-connect-daemon.ps1"), []byte(doctorWindowsFixture("/work")), 0600); err != nil {
		t.Fatal(err)
	}
	if r := inspectDefinitionFor("windows", home, "missing", nil, func(string) string { return "" }); r.Status != "unknown" || r.Reason != "multiple_service_definitions" {
		t.Fatal(r)
	}
	for _, body := range []string{
		doctorWindowsFixture("/work") + "Write-Output 'secret'\n",
		strings.Replace(doctorWindowsFixture("/work"), "'/same-path'", "$env:PATH", 1),
		doctorWindowsVBSFixture("/work") + "WScript.Echo \"secret\"\r\n",
		strings.Replace(doctorWindowsVBSFixture("/work"), `"/same-path"`, `processEnv("PATH")`, 1),
	} {
		if parseDoctorWindowsScript([]byte(body), nil) != nil {
			t.Fatal("custom script accepted")
		}
	}
	if parseDoctorWindowsScript([]byte("\ufeff"+doctorWindowsFixture("/work")), nil) == nil {
		t.Fatal("UTF8 BOM rejected for ps1")
	}
	if parseDoctorWindowsScript([]byte("\ufeff"+doctorWindowsVBSFixture("/work")), nil) == nil {
		t.Fatal("UTF8 BOM rejected for vbs")
	}
}

func TestDoctorDefinitionWindowsLiteralAndCase(t *testing.T) {
	d := parseDoctorWindowsScript([]byte(strings.Replace(doctorWindowsFixture("C:\\O'Brien"), "Set-Location", "$env:path = '/last-path'\r\nSet-Location", 1)), []string{"API_TOKEN"})
	if d == nil || d.paths["PATH"] != "/last-path" || d.workDir != "C:\\O'Brien" || !d.present["API_TOKEN"] {
		t.Fatal("ps1 literal or case-insensitive environment parsing failed")
	}
	vbs := parseDoctorWindowsScript([]byte(strings.Replace(doctorWindowsVBSFixture(`C:\Users\O'Brien "work"`), "shell.CurrentDirectory", "processEnv(\"path\") = \"/last-path\"\r\nshell.CurrentDirectory", 1)), []string{"API_TOKEN"})
	if vbs == nil || vbs.paths["PATH"] != "/last-path" || vbs.workDir != `C:\Users\O'Brien "work"` || vbs.binary != `C:\cc-connect.exe` || !vbs.present["API_TOKEN"] {
		t.Fatal("vbs literal or case-insensitive environment parsing failed")
	}
	for _, value := range []string{"'bad'quote'", "'unterminated", "\"expanded\""} {
		if _, ok := doctorPowerShellLiteral(value); ok {
			t.Fatalf("accepted nonliteral %q", value)
		}
	}
	for _, value := range []string{`"bad"quote"`, `"unterminated`, `'single'`, `"a" & "b"`} {
		if _, ok := doctorVBScriptLiteral(value); ok {
			t.Fatalf("accepted nonliteral vbs %q", value)
		}
	}
}
