package enterprise

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

const (
	endpointPath = "/endpoints/support"
	invokePath   = endpointPath + "/v1/chat/completions"
	targetSecret = "upstream-test-credential"
)

type receipt struct {
	endpoint
	APIKey string `json:"apiKey"`
}

func (f *harness) mutate(rev string, in change) receipt {
	f.t.Helper()
	in.Revision = rev
	res := f.call("POST", endpointPath, "admin", in, 200)
	if strings.Contains(res.Body.String(), targetSecret) || strings.Contains(res.Body.String(), "workerKeys") || strings.Contains(res.Body.String(), "hashes") {
		f.t.Fatal("unexpected credential disclosure")
	}
	rec := decode[receipt](f.t, res)
	if rec.Revision == "" || rec.Revision == rev {
		f.t.Fatal("mutation did not advance revision")
	}
	return rec
}

func prompt(stream bool) chatRequest {
	return chatRequest{Model: "support", Messages: []chatMessage{{Role: "user", Content: "你好"}}, Stream: stream}
}

func (f *harness) upstream() *atomic.Int32 {
	t := f.t
	var hits atomic.Int32
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+targetSecret || r.Header.Get("Cookie") != "" || r.Header.Get("X-Mse-Consumer") != "" {
			t.Error("wrong upstream headers")
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(204)
		case "/unhealthy":
			w.WriteHeader(503)
		case "/redirect":
			http.Redirect(w, r, "/health", 302)
		case "/chat":
			hits.Add(1)
			var in chatRequest
			if json.NewDecoder(r.Body).Decode(&in) != nil || r.Method != "POST" || !strings.HasPrefix(in.Model, "agent-") || len(in.Messages) == 0 {
				t.Error("upstream payload mismatch")
				w.WriteHeader(400)
				return
			}
			if in.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"model\":\"internal\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			} else {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Set-Cookie", "secret=private")
				fmt.Fprintf(w, `{"id":"id","model":"internal","choices":[{"message":{"role":"assistant","content":"reply from %s"}}],"credential":"%s"}`, in.Model, targetSecret)
			}
		default:
			t.Error("unexpected path")
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(service.Close)
	f.svc.http.Transport = service.Client().Transport
	for _, name := range []string{"blue", "green", "unhealthy", "redirect"} {
		health := "/health"
		if name == "unhealthy" || name == "redirect" {
			health = "/" + name
		}
		f.svc.Targets[name] = Target{Kind: "remote", URL: service.URL + "/chat", HealthURL: service.URL + health, Token: targetSecret, Model: "agent-" + name}
	}
	return &hits
}

func TestPublishRollbackKeyLifecycleAndDrift(t *testing.T) {
	f := setup(t)
	hits := f.upstream()
	a := f.mutate("", change{Action: "stage", Version: "v1", Target: "blue"})
	if a.Enabled || len(a.Versions) != 1 {
		t.Fatal("staging made endpoint live")
	}
	f.call("POST", invokePath, "admin", prompt(false), 404)
	f.call("POST", endpointPath, "admin", change{Revision: a.Revision, Action: "stage", Version: "v1", Target: "green"}, 409)
	f.call("POST", endpointPath, "admin", change{Revision: "stale", Action: "publish", Version: "v1"}, 409)
	f.call("POST", endpointPath, "admin", change{Revision: a.Revision, Action: "stage", Version: "v2", Target: "https://other.invalid"}, 409)
	a = f.mutate(a.Revision, change{Action: "publish", Version: "v1"})
	a = f.mutate(a.Revision, change{Action: "key-create", Label: "integration", ExpiresInDays: 3})
	key, id := a.APIKey, a.Keys[0].ID
	if !strings.HasPrefix(key, keyPrefix) {
		t.Fatal("no one-time key")
	}
	f.call("POST", invokePath, "", prompt(false), 401)
	f.call("POST", invokePath, keyPrefix+"invalid", prompt(false), 403)
	f.call("POST", invokePath, "worker", prompt(false), 403)
	f.call("POST", invokePath, "manager", prompt(false), 403)
	f.call("POST", invokePath, key, map[string]any{"model": "support", "tools": []string{"x"}}, 400)
	f.call("POST", invokePath, key, chatRequest{Model: "unknown", Messages: prompt(false).Messages}, 400)
	if hits.Load() != 0 {
		t.Fatalf("unapproved traffic reached upstream %d", hits.Load())
	}
	r := f.call("POST", invokePath, key, prompt(false), 200)
	if r.Header().Get("Set-Cookie") != "" || !strings.Contains(r.Body.String(), "reply from agent-blue") || !strings.Contains(r.Body.String(), `"model":"support"`) || strings.Contains(r.Body.String(), targetSecret) {
		t.Fatalf("invalid public response %s", r.Body)
	}
	for _, bad := range []string{"unhealthy", "redirect"} {
		a = f.mutate(a.Revision, change{Action: "stage", Version: bad, Target: bad})
		f.call("POST", endpointPath, "admin", change{Revision: a.Revision, Action: "publish", Version: bad}, 409)
		if got := f.call("POST", invokePath, key, prompt(false), 200).Header().Get("X-AgentTeams-Version"); got != "v1" {
			t.Fatalf("failed promotion changed traffic to %s", got)
		}
	}
	a = f.mutate(a.Revision, change{Action: "stage", Version: "v2", Target: "green"})
	a = f.mutate(a.Revision, change{Action: "publish", Version: "v2"})
	if a.Previous != "v1" || a.Active != "v2" || !a.Enabled {
		t.Fatal("production pointer not advanced")
	}
	if r := f.call("POST", invokePath, key, prompt(false), 200); !strings.Contains(r.Body.String(), "reply from agent-green") {
		t.Fatal("new version unused")
	}
	stream := f.call("POST", invokePath, key, prompt(true), 200)
	if !strings.Contains(stream.Body.String(), "data: [DONE]") || !strings.Contains(stream.Body.String(), `"model":"support"`) || strings.Contains(stream.Body.String(), "internal") {
		t.Fatal("incorrect SSE relay")
	}
	a = f.mutate(a.Revision, change{Action: "rollback"})
	if a.Active != "v1" || a.Previous != "v2" {
		t.Fatal("rollback did not restore v1")
	}
	a = f.mutate(a.Revision, change{Action: "key-create", Label: "new", ExpiresInDays: 2})
	replacement := a.APIKey
	if key == replacement {
		t.Fatal("reused key")
	}
	f.call("POST", invokePath, key, prompt(false), 200)
	f.call("POST", invokePath, replacement, prompt(false), 200)
	a = f.mutate(a.Revision, change{Action: "key-revoke", KeyID: id})
	f.call("POST", invokePath, key, prompt(false), 403)
	if body := f.call("GET", "/endpoints", "admin", nil, 200).Body.String(); strings.Contains(body, replacement) || strings.Contains(body, targetSecret) || strings.Contains(body, digest(replacement)) {
		t.Fatal("secret material exposed")
	}
	secrets, err := f.svc.list(t.Context(), "endpoint")
	if err != nil || len(secrets) != 1 || strings.Contains(string(secrets[0].Data[documentKey]), replacement) {
		t.Fatal("plaintext invocation key persisted")
	}
	a = f.mutate(a.Revision, change{Action: "disable"})
	f.call("POST", invokePath, replacement, prompt(false), 404)
	a = f.mutate(a.Revision, change{Action: "publish", Version: "v1"})
	f.now = f.now.Add(48 * time.Hour)
	f.call("POST", invokePath, replacement, prompt(false), 403)
	f.svc.Targets["blue"] = f.svc.Targets["green"]
	f.call("POST", invokePath, "admin", prompt(false), 503)
	f.call("POST", endpointPath, "admin", change{Revision: a.Revision, Action: "publish", Version: "v1"}, 409)
}

func TestDepartmentAndConcurrencyGates(t *testing.T) {
	f := setup(t)
	hits := f.upstream()
	f.sync(nil)
	f.activate("alice")
	f.activate("bob")
	alice := f.login().Value
	f.source.subject = f.source.directory.Members[1]
	bob := f.login().Value
	a := f.mutate("", change{Action: "stage", Version: "v1", Target: "blue", Note: "internal note"})
	a = f.mutate(a.Revision, change{Action: "publish", Version: "v1"})
	f.call("POST", invokePath, alice, prompt(false), 403)
	f.call("POST", endpointPath, "admin", change{Action: "access", Revision: a.Revision, Departments: []int64{55}, MaxConcurrent: 1}, 400)
	a = f.mutate(a.Revision, change{Action: "access", Departments: []int64{2}, MaxConcurrent: 1})
	visible := f.call("GET", "/endpoints", alice, nil, 200).Body.String()
	if strings.Contains(visible, "internal note") || strings.Contains(visible, "blue") || !strings.Contains(visible, "support") {
		t.Fatalf("invalid member view %s", visible)
	}
	if got := decode[[]endpoint](t, f.call("GET", "/endpoints", bob, nil, 200)); len(got) != 0 {
		t.Fatal("child department inherited endpoint")
	}
	f.call("POST", invokePath, bob, prompt(false), 403)
	done := f.svc.acquire(endpointRecord{endpoint: a.endpoint})
	f.call("POST", invokePath, alice, prompt(false), 429)
	done()
	f.call("POST", invokePath, alice, prompt(false), 200)
	if hits.Load() != 1 {
		t.Fatal("unexpected upstream request")
	}
	f.mutate(a.Revision, change{Action: "access", MaxConcurrent: 3})
	f.call("POST", invokePath, alice, prompt(false), 403)
}

func TestDepartmentIDReuseCannotRestoreProductionAccess(t *testing.T) {
	f := setup(t)
	f.upstream()
	f.sync(nil)
	f.activate("bob")
	f.source.subject = f.source.directory.Members[1]
	bob := f.login().Value
	a := f.mutate("", change{Action: "stage", Version: "v1", Target: "blue"})
	a = f.mutate(a.Revision, change{Action: "publish", Version: "v1"})
	a = f.mutate(a.Revision, change{Action: "access", Departments: []int64{3}, MaxConcurrent: 2})
	f.source.directory.Departments[2].Name = "新审批部"
	f.sync(nil)
	f.call("POST", invokePath, bob, prompt(false), 200)
	full := f.source.directory
	f.source.directory.Departments = full.Departments[:2]
	f.source.directory.Members = full.Members[:1]
	if p := f.sync(nil); !p.NeedsConfirmation || len(p.Removed) != 1 {
		t.Fatal("unreviewed removal")
	}
	f.source.directory = full
	f.sync(nil)
	bob = f.login().Value
	f.call("POST", invokePath, bob, prompt(false), 403)
	if e := decode[[]endpoint](t, f.call("GET", "/endpoints", "admin", nil, 200)); len(e) != 1 || len(e[0].Departments) > 0 {
		t.Fatal("stale grant shown as active")
	}
	f.mutate(a.Revision, change{Action: "access", Departments: []int64{3}, MaxConcurrent: 2})
	f.call("POST", invokePath, bob, prompt(false), 200)
}

func TestHigressWorkerReleasePinsUIDAndSpec(t *testing.T) {
	f := setup(t)
	secret := "atw_" + strings.Repeat("a", 64)
	hg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "design.chat.example.com" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+secret {
			w.WriteHeader(403)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if string(b) == "{}" {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"code":"invalid_request_error"}}`)
			return
		}
		if !strings.Contains(string(b), `"model":"design"`) {
			t.Error("expected Worker model")
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer hg.Close()
	f.svc.GatewayURL = hg.URL
	f.svc.WorkerReady = func(ctx context.Context, worker, domain string) error { return nil }
	a := f.mutate("", change{Action: "stage", Worker: "design", WorkerKey: secret, Version: "v1"})
	a = f.mutate(a.Revision, change{Action: "publish", Version: "v1"})
	if strings.Contains(f.call("GET", "/endpoints", "admin", nil, 200).Body.String(), secret) {
		t.Fatal("Worker API credential exposed")
	}
	f.call("POST", endpointPath, "admin", change{Action: "worker-key", Version: "v1", Revision: a.Revision, WorkerKey: "atw_" + strings.Repeat("b", 64)}, 409)
	f.call("POST", invokePath, "admin", prompt(false), 200)
	worker, err := f.svc.getWorker(t.Context(), "design")
	if err != nil {
		t.Fatal(err)
	}
	worker.Spec.Image = "registry.example.test/changed@sha256:" + strings.Repeat("c", 64)
	if err := f.svc.Client.Update(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	f.call("POST", invokePath, "admin", prompt(false), 503)
	f.call("POST", endpointPath, "admin", change{Action: "publish", Version: "v1", Revision: a.Revision}, 409)
	f.mutate(a.Revision, change{Action: "stage", Version: "v2", Worker: worker.Name, WorkerKey: secret})
	if worker.Annotations[v1.WorkerAPIDomain] == "" {
		t.Fatal("publication marker lost")
	}
}
