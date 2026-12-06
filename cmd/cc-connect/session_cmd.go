package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
)

func runSession(args []string) {
	if len(args) == 0 {
		printSessionUsage()
		return
	}

	switch args[0] {
	case "cancel", "stop":
		runSessionCancel(args[1:])
	case "steer":
		runSessionSteer(args[1:])
	case "--help", "-h", "help":
		printSessionUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown session subcommand: %s\n", args[0])
		printSessionUsage()
		os.Exit(1)
	}
}

func runSessionCancel(args []string) {
	var project, sessionKey, dataDir string
	var asJSON bool

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--project", "-p":
			if i+1 < len(args) {
				i++
				project = args[i]
			}
		case "--session-key", "--session", "-s":
			if i+1 < len(args) {
				i++
				sessionKey = args[i]
			}
		case "--data-dir":
			if i+1 < len(args) {
				i++
				dataDir = args[i]
			}
		case "--json":
			asJSON = true
		case "--help", "-h":
			printSessionCancelUsage()
			return
		default:
			fmt.Fprintf(os.Stderr, "Error: unknown argument %q\n", args[i])
			printSessionCancelUsage()
			os.Exit(1)
		}
	}

	if project == "" {
		project = os.Getenv("CC_PROJECT")
	}
	if sessionKey == "" {
		sessionKey = sessionKeyFromEnv()
	}

	status, body, err := postSessionControl(dataDir, "/session/cancel", map[string]any{
		"project":     project,
		"session_key": sessionKey,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if status != http.StatusOK {
		fmt.Fprintf(os.Stderr, "Error (%d): %s\n", status, strings.TrimSpace(string(body)))
		os.Exit(1)
	}
	if asJSON {
		fmt.Println(strings.TrimSpace(string(body)))
		return
	}
	var resp struct {
		Status     string `json:"status"`
		Cancelled  bool   `json:"cancelled"`
		Project    string `json:"project"`
		SessionKey string `json:"session_key"`
	}
	if json.Unmarshal(body, &resp) == nil {
		if resp.Cancelled {
			fmt.Printf("Cancelled active turn for %s (%s)\n", resp.SessionKey, resp.Project)
		} else {
			fmt.Printf("No active turn to cancel for %s (%s)\n", resp.SessionKey, resp.Project)
		}
		return
	}
	fmt.Println(strings.TrimSpace(string(body)))
}

func runSessionSteer(args []string) {
	var project, sessionKey, message, messageFile, dataDir string
	var asJSON bool
	var positional []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--project", "-p":
			if i+1 < len(args) {
				i++
				project = args[i]
			}
		case "--session-key", "--session", "-s":
			if i+1 < len(args) {
				i++
				sessionKey = args[i]
			}
		case "--message", "-m", "--prompt":
			if i+1 < len(args) {
				i++
				message = args[i]
			}
		case "--message-file", "-f":
			if i+1 < len(args) {
				i++
				messageFile = args[i]
			}
		case "--data-dir":
			if i+1 < len(args) {
				i++
				dataDir = args[i]
			}
		case "--json":
			asJSON = true
		case "--help", "-h":
			printSessionSteerUsage()
			return
		default:
			positional = append(positional, args[i])
		}
	}

	if project == "" {
		project = os.Getenv("CC_PROJECT")
	}
	if sessionKey == "" {
		sessionKey = sessionKeyFromEnv()
	}
	if messageFile != "" {
		raw, err := os.ReadFile(messageFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: read --message-file: %v\n", err)
			os.Exit(1)
		}
		message = string(raw)
	} else if message == "" && len(positional) > 0 {
		message = strings.Join(positional, " ")
	}
	if strings.TrimSpace(message) == "" {
		fmt.Fprintln(os.Stderr, "Error: --message, --message-file, or positional message text is required")
		printSessionSteerUsage()
		os.Exit(1)
	}

	status, body, err := postSessionControl(dataDir, "/session/steer", map[string]any{
		"project":     project,
		"session_key": sessionKey,
		"message":     message,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if status != http.StatusOK {
		fmt.Fprintf(os.Stderr, "Error (%d): %s\n", status, strings.TrimSpace(string(body)))
		os.Exit(1)
	}
	if asJSON {
		fmt.Println(strings.TrimSpace(string(body)))
		return
	}
	var resp struct {
		Status     string `json:"status"`
		Steered    bool   `json:"steered"`
		Project    string `json:"project"`
		SessionKey string `json:"session_key"`
	}
	if json.Unmarshal(body, &resp) == nil {
		if resp.Steered {
			fmt.Printf("Steered active turn for %s (%s)\n", resp.SessionKey, resp.Project)
		} else {
			fmt.Printf("Session is idle (not steered) for %s (%s)\n", resp.SessionKey, resp.Project)
		}
		return
	}
	fmt.Println(strings.TrimSpace(string(body)))
}

func postSessionControl(dataDir, endpoint string, payload map[string]any) (int, []byte, error) {
	sockPath := resolveSocketPath(dataDir)
	if _, err := os.Stat(sockPath); os.IsNotExist(err) {
		return 0, nil, fmt.Errorf("cc-connect is not running (socket not found: %s)", sockPath)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", sockPath)
			},
		},
	}
	resp, err := client.Post("http://unix"+endpoint, "application/json", bytes.NewReader(raw))
	if err != nil {
		return 0, nil, fmt.Errorf("connect to cc-connect: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

func printSessionUsage() {
	fmt.Println(`Usage: cc-connect session <subcommand> [options]

Control an individual live session without disturbing sibling chats sharing the same backend process.

Subcommands:
  steer   Inject mid-turn guidance into a running session
  cancel  Gracefully cancel only the target session's active turn`)
}

func printSessionCancelUsage() {
	fmt.Println(`Usage: cc-connect session cancel [options]

Options:
  -p, --project <name>       Project name (default: $CC_PROJECT or sole project)
  -s, --session-key <key>    Session key (default: $CC_SESSION_KEY / $CC_SESSION)
      --data-dir <path>      Data directory containing run/api.sock (default: $CC_DATA_DIR)
      --json                 Print raw JSON response`)
}

func printSessionSteerUsage() {
	fmt.Println(`Usage: cc-connect session steer [options] [message...]

Options:
  -p, --project <name>       Project name (default: $CC_PROJECT or sole project)
  -s, --session-key <key>    Session key (default: $CC_SESSION_KEY / $CC_SESSION)
  -m, --message <text>       Mid-turn steering message
  -f, --message-file <path>  Read steering message from a local file
      --data-dir <path>      Data directory containing run/api.sock (default: $CC_DATA_DIR)
      --json                 Print raw JSON response`)
}
