package gitcli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunPrepareAndCommit(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-AgentTeams-Process-ID") != "proc-1" {
			t.Errorf("missing auth/process headers: %v", r.Header)
		}
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/v1/tasks/t1/git/prepare":
			var in map[string]any
			_ = json.Unmarshal(body, &in)
			if in["repo"] != "acme-web" || in["baseRef"] != "main" {
				t.Errorf("prepare body: %s", body)
			}
			_, _ = w.Write([]byte(`{"taskId":"parent","executionId":"t1","repo":"acme-web","branch":"agentteams/alpha/parent/t1","baseSha":"` + strings.Repeat("a", 40) + `","headSha":"` + strings.Repeat("a", 40) + `","worktree":"/tmp/wt","state":"prepared"}`))
		case "/api/v1/tasks/t1/git/commit":
			var in map[string]any
			_ = json.Unmarshal(body, &in)
			paths, _ := in["paths"].([]any)
			if in["message"] != "feat: x" || in["repo"] != "acme-web" || len(paths) != 2 {
				t.Errorf("commit body: %s", body)
			}
			_, _ = w.Write([]byte(`{"commit":{"sha":"` + strings.Repeat("b", 40) + `"}}`))
		case "/api/v1/tasks/t1/git/status":
			_, _ = w.Write([]byte(`{"version":2,"repositories":[]}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "tok")
	t.Setenv("AGENTTEAMS_AUTH_TOKEN_FILE", "")
	t.Setenv("AGENTTEAMS_PROCESS_ID", "proc-1")

	var out, errOut bytes.Buffer
	if code := Run([]string{"prepare", "t1", "--repo", "acme-web", "--base-ref", "main"}, &out, &errOut); code != 0 {
		t.Fatalf("prepare exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "agentteams/alpha/parent/t1") {
		t.Fatalf("prepare output: %s", out.String())
	}
	out.Reset()
	if code := Run([]string{"commit", "t1", "--repo", "acme-web", "--message", "feat: x", "--paths", "a.txt, b.txt"}, &out, &errOut); code != 0 {
		t.Fatalf("commit exit %d: %s", code, errOut.String())
	}
	out.Reset()
	if code := Run([]string{"status", "t1", "--repo", "acme-web", "--execution-id", "t1"}, &out, &errOut); code != 0 {
		t.Fatalf("status exit %d: %s", code, errOut.String())
	}
	if len(calls) != 3 || !strings.Contains(calls[2], "repo=acme-web") {
		t.Fatalf("calls: %v", calls)
	}
	errOut.Reset()
	if code := Run([]string{"commit", "t1", "--repo", "acme-web"}, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "message") {
		t.Fatalf("expected message error, code=%d err=%s", code, errOut.String())
	}
	if code := Run([]string{"nope", "t1"}, &out, &errOut); code == 0 {
		t.Fatal("unknown command should fail")
	}
}
