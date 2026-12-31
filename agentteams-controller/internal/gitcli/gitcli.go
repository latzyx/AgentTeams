// Package gitcli implements the Worker-side agentteams-git helper command used
// to drive the GitBroker API (prepare/status/diff/commit). It only talks to
// the Controller; it never runs git itself and never receives credentials.
package gitcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
)

const usage = `agentteams-git — Worker-side GitBroker helper (prepare/status/diff/commit)

Environment:
  AGENTTEAMS_CONTROLLER_URL      Controller base URL (default http://localhost:8090)
  AGENTTEAMS_AUTH_TOKEN          Bearer token
  AGENTTEAMS_AUTH_TOKEN_FILE     Path to bearer token file
  AGENTTEAMS_PROCESS_ID          Native execution process id (sent as X-AgentTeams-Process-ID)

Commands:
  prepare <task-id> --repo <repo> [--base-ref <ref>] [--execution-id <id>]
  status  <task-id> [--repo <repo>] [--execution-id <id>]
  diff    <task-id> [--repo <repo>] [--execution-id <id>]
  commit  <task-id> --repo <repo> --message <text>|--message-file <path> [--paths a,b] [--execution-id <id>]
`

type client struct {
	baseURL string
	token   string
	process string
	http    *http.Client
}

func newClient() *client {
	base := strings.TrimSpace(os.Getenv("AGENTTEAMS_CONTROLLER_URL"))
	if base == "" {
		base = "http://localhost:8090"
	}
	token := os.Getenv("AGENTTEAMS_AUTH_TOKEN")
	if token == "" {
		path := os.Getenv("AGENTTEAMS_AUTH_TOKEN_FILE")
		if path == "" {
			path = backend.DefaultAuthTokenFile
		}
		if data, err := os.ReadFile(path); err == nil {
			token = strings.TrimSpace(string(data))
		}
	}
	return &client{
		baseURL: strings.TrimRight(base, "/"),
		token:   token,
		process: strings.TrimSpace(os.Getenv("AGENTTEAMS_PROCESS_ID")),
		http:    &http.Client{Timeout: 2 * time.Minute},
	}
}

func (c *client) do(method, path string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.process != "" {
		req.Header.Set("X-AgentTeams-Process-ID", c.process)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("git API %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}

// Run executes the CLI with args (excluding argv[0]) and returns an exit code.
func Run(args []string, out, errOut io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, usage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	if err := run(args, out); err != nil {
		fmt.Fprintln(errOut, "agentteams-git:", err)
		return 1
	}
	return 0
}

func run(args []string, out io.Writer) error {
	cmd := args[0]
	rest := args[1:]
	if len(rest) < 1 {
		return errors.New("missing <task-id>")
	}
	taskID := rest[0]
	fs := flag.NewFlagSet("agentteams-git "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var repo, executionID, baseRef, message, messageFile, paths string
	fs.StringVar(&repo, "repo", "", "registered repository name")
	fs.StringVar(&executionID, "execution-id", "", "execution id (defaults to task id)")
	fs.StringVar(&baseRef, "base-ref", "", "base ref for prepare")
	fs.StringVar(&message, "message", "", "commit message")
	fs.StringVar(&messageFile, "message-file", "", "read commit message from file")
	fs.StringVar(&paths, "paths", "", "comma-separated repository-relative paths for commit")
	if err := fs.Parse(rest[1:]); err != nil {
		return err
	}
	c := newClient()
	taskPath := "/api/v1/tasks/" + url.PathEscape(taskID) + "/git/"
	switch cmd {
	case "prepare":
		if repo == "" {
			return errors.New("--repo is required")
		}
		data, err := c.do(http.MethodPost, taskPath+"prepare", map[string]any{
			"repo": repo, "executionId": executionID, "baseRef": baseRef,
		})
		if err != nil {
			return err
		}
		_, err = out.Write(append(bytes.TrimSpace(data), '\n'))
		return err
	case "status", "diff":
		q := url.Values{}
		if repo != "" {
			q.Set("repo", repo)
		}
		if executionID != "" {
			q.Set("executionId", executionID)
		}
		target := taskPath + cmd
		if len(q) > 0 {
			target += "?" + q.Encode()
		}
		data, err := c.do(http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		_, err = out.Write(append(bytes.TrimSpace(data), '\n'))
		return err
	case "commit":
		if repo == "" {
			return errors.New("--repo is required")
		}
		if messageFile != "" {
			if message != "" {
				return errors.New("use --message or --message-file, not both")
			}
			data, err := os.ReadFile(messageFile)
			if err != nil {
				return err
			}
			message = string(data)
		}
		if strings.TrimSpace(message) == "" {
			return errors.New("--message or --message-file is required")
		}
		var list []string
		for _, p := range strings.Split(paths, ",") {
			if p = strings.TrimSpace(p); p != "" {
				list = append(list, p)
			}
		}
		body := map[string]any{"repo": repo, "executionId": executionID, "message": message}
		if len(list) > 0 {
			body["paths"] = list
		}
		data, err := c.do(http.MethodPost, taskPath+"commit", body)
		if err != nil {
			return err
		}
		_, err = out.Write(append(bytes.TrimSpace(data), '\n'))
		return err
	default:
		return fmt.Errorf("unknown command %q (expected prepare|status|diff|commit)", cmd)
	}
}
