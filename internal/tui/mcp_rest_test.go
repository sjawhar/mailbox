package tui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMCPAccountOpensOnREST(t *testing.T) {
	const token = "mcp-tui-read-token-0001"
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("request = %s %s, authorization %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/gmail/v1/users/me/threads":
			calls++
			_, _ = io.WriteString(w, `{"threads":[]}`)
		case "/gmail/v1/users/me/labels":
			_, _ = io.WriteString(w, `{"labels":[]}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()
	t.Setenv("MAILBOX_TOKEN", "")
	t.Setenv("TEST_PERSONAL", token)
	t.Setenv("MAILBOX_GMAIL_BASE_URL", server.URL)
	t.Setenv("MAILBOX_CACHE_DIR", t.TempDir())
	acct := mcpAccount("personal")
	ctx, err := newAccountCtx(testConfigWithAccounts(acct), acct)
	if err != nil {
		t.Fatal(err)
	}
	model := newApp(ctx)
	model.loading = true
	model = drainCommands(t, model, model.Init())
	if calls != 1 || !model.listLoaded || len(model.list.rows) != 0 {
		t.Fatalf("calls = %d, list loaded = %v, rows = %d, status = %q", calls, model.listLoaded, len(model.list.rows), model.status)
	}
}
