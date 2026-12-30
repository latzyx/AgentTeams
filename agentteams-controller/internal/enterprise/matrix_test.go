package enterprise

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func TestDashboardChatUsesOnlyVerifiedUser(t *testing.T) {
	f := setup(t)
	f.sync(departmentGrants())
	h := f.activate("alice")
	raw := f.login().Value
	f.svc.MatrixToken = func(ctx context.Context, actor *v1.Human) (string, error) {
		if actor.Name != h.Name {
			t.Error("different human")
		}
		return "matrix-for-alice", nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer matrix-for-alice" || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "since=x" {
			t.Error("unexpected credentials or query")
		}
		if r.URL.Path != "/_matrix/client/v3/sync" && r.URL.Path != "/_matrix/client/v3/rooms/!room:a/send/m.room.message/tx" {
			t.Error("invalid path")
		}
		w.Header().Set("Set-Cookie", "untrusted=from-upstream")
		send(w, map[string]string{"status": "ok"})
	}))
	defer server.Close()
	f.svc.MatrixURL = server.URL
	const root = "/matrix/_matrix/client/v3/"
	for _, token := range []string{"", "admin", "worker", "atep_123", "ates_invalid"} {
		f.call("GET", root+"sync", token, nil, 401)
	}
	for _, op := range []string{"login", "logout", "delete_devices", "refresh"} {
		f.call("POST", root+op, raw, nil, 404)
	}
	f.call("GET", root+"rooms/%2e%2e/messages", raw, nil, 400)
	req := httptest.NewRequest("GET", Base+root+"sync?since=x&access_token=bad&user_id=other&device_id=spoof", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	req.Header.Set("Cookie", "private=cookie")
	if res := f.do(req, 200); res.Header().Get("Set-Cookie") != "" {
		t.Error("leaked upstream cookie")
	}
	f.call("PUT", root+"rooms/%21room%3Aa/send/m.room.message/tx?since=x", raw, nil, 200)
	f.call("POST", "/logout", raw, nil, 204)
	f.do(req, 401)
}
