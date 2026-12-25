package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

const mcpConfig = "[accounts.personal]\nbackend = \"mcp\"\naddresses = [\"me@example.com\", \"alias@example.com\"]\nread_credential_env = \"CLI_READ\"\n"

type mcpCall struct {
	Name string
	Args map[string]any
}

// fakeMCP answers tools/call POSTs from per-tool handlers that return the
// JSON-RPC result object.
type fakeMCP struct {
	t        *testing.T
	server   *httptest.Server
	mu       sync.Mutex
	calls    []mcpCall
	handlers map[string]func(args map[string]any) map[string]any
}

func newFakeMCP(t *testing.T) *fakeMCP {
	t.Helper()
	f := &fakeMCP{t: t, handlers: map[string]func(map[string]any) map[string]any{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     int64 `json:"id"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode MCP request %s: %v", body, err)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, mcpCall{Name: request.Params.Name, Args: request.Params.Arguments})
		handler := f.handlers[request.Params.Name]
		f.mu.Unlock()
		if handler == nil {
			t.Errorf("unexpected MCP tool %s", request.Params.Name)
			http.Error(w, "unexpected tool", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": handler(request.Params.Arguments)})
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeMCP) handle(tool string, handler func(args map[string]any) map[string]any) {
	f.handlers[tool] = handler
}

func (f *fakeMCP) recorded() []mcpCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mcpCall(nil), f.calls...)
}

func (f *fakeMCP) names() []string {
	var names []string
	for _, call := range f.recorded() {
		names = append(names, fmt.Sprintf("%s %v", call.Name, call.Args["threadId"]))
	}
	return names
}

func complete(output any) map[string]any {
	return map[string]any{"resultType": "complete", "structuredContent": output}
}

func mcpThreadFixture(id string, labels ...string) map[string]any {
	return map[string]any{"id": id, "messages": []any{map[string]any{
		"id":                  "m-" + id,
		"threadId":            id,
		"snippet":             "Snippet " + id,
		"subject":             "Subject " + id,
		"sender":              "alice@example.com",
		"toRecipients":        []string{"me@example.com"},
		"date":                "2026-12-20T10:00:00Z",
		"labelIds":            labels,
		"addressDisplayNames": []any{map[string]any{"emailAddress": "alice@example.com", "displayName": "Alice"}},
		"plaintextBody":       "Hello from MCP",
		"htmlBody":            "<p>Hello from MCP</p>",
	}}}
}

// forbidRESTGmail fails the test on any request to the REST Gmail API.
func forbidRESTGmail(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("MCP account reached the REST Gmail API: %s %s", r.Method, r.URL.Path)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	t.Setenv("MAILBOX_GMAIL_BASE_URL", server.URL)
}

// prepareMCPEnv points mailbox at config, the fake MCP server, and private
// cache and state directories, and fails on any REST Gmail request.
func prepareMCPEnv(t *testing.T, f *fakeMCP, config string) {
	t.Helper()
	setCLIConfigContents(t, config)
	forbidRESTGmail(t)
	t.Setenv("MAILBOX_GMAIL_MCP_URL", f.server.URL)
	if os.Getenv("MAILBOX_CACHE_DIR") == "" {
		t.Setenv("MAILBOX_CACHE_DIR", t.TempDir())
	}
	if os.Getenv("MAILBOX_STATE_DIR") == "" {
		t.Setenv("MAILBOX_STATE_DIR", t.TempDir())
	}
}

func runMCPCLI(t *testing.T, f *fakeMCP, config string, args ...string) (int, string, string) {
	t.Helper()
	prepareMCPEnv(t, f, config)
	t.Setenv("MAILBOX_TOKEN", "test-token")
	return runConfiguredSend(args...)
}

func decodeJSONDocument(t *testing.T, stdout string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(stdout), &value); err != nil {
		t.Fatalf("decode JSON stdout %q: %v", stdout, err)
	}
	return value
}

func TestMCPFilterArchiveChangesEveryMatchingInboxThread(t *testing.T) {
	f := newFakeMCP(t)
	f.handle("search_threads", func(args map[string]any) map[string]any {
		if args["query"] != "in:inbox" || args["pageSize"] != float64(50) {
			t.Errorf("search_threads args = %#v", args)
		}
		if args["pageToken"] == nil {
			github := mcpThreadFixture("t1", "INBOX")
			github["messages"].([]any)[0].(map[string]any)["sender"] = "notifications@github.com"
			return complete(map[string]any{"threads": []any{github, mcpThreadFixture("t2", "INBOX")}, "nextPageToken": "next"})
		}
		github := mcpThreadFixture("t3", "INBOX")
		github["messages"].([]any)[0].(map[string]any)["sender"] = "notifications@github.com"
		return complete(map[string]any{"threads": []any{github}})
	})
	f.handle("unlabel_thread", func(map[string]any) map[string]any { return complete(map[string]any{}) })
	config := mcpConfig + "\n[filters.github]\nfrom = \"notifications@github\\\\.com\"\n"
	code, stdout, stderr := runMCPCLI(t, f, config, "archive", "--filter", "github", "--json")
	if code != 0 {
		t.Fatalf("archive --filter = %d, stderr %q", code, stderr)
	}
	value := decodeJSONDocument(t, stdout)
	if value["matched"] != float64(2) || !reflect.DeepEqual(value["succeeded"], []any{"t1", "t3"}) || value["ok"] != true {
		t.Fatalf("receipt = %#v", value)
	}
	if want := []string{"search_threads <nil>", "search_threads <nil>", "unlabel_thread t1", "unlabel_thread t3"}; !reflect.DeepEqual(f.names(), want) {
		t.Fatalf("calls = %q, want %q", f.names(), want)
	}
}

func TestMCPRefusesAttachmentTrashAndDraftSendBeforeCredentials(t *testing.T) {
	const draftSend = `send --draft --send is not available on backend "mcp": Google sends a draft by its id only with the gmail.compose or gmail.modify scope, ` +
		`and the send credential holds gmail.send; send the message with a fresh 'mailbox send' instead`
	cases := []struct {
		args    []string
		code    string
		message string
	}{
		{[]string{"attachment", "m1"}, "unsupported_on_mcp", `attachment is not available on backend "mcp": Google's Gmail MCP server has no attachment download tool`},
		{[]string{"attachment", "m1", "0", "-o", "-"}, "unsupported_on_mcp", `attachment is not available on backend "mcp": Google's Gmail MCP server has no attachment download tool`},
		{[]string{"trash", "t1", "t2"}, "unsupported_on_mcp", `trash is not available on backend "mcp": Google's trash_thread tool asks a person to approve every call`},
		{[]string{"trash", "--filter", "github"}, "unsupported_on_mcp", `trash is not available on backend "mcp": Google's trash_thread tool asks a person to approve every call`},
		{[]string{"send", "--draft", "d1", "--send", "--message", "m-d1"}, "draft_send_needs_compose_scope", draftSend},
		{[]string{"send", "--draft", "d1", "--subject", "New", "--send", "--message", "m-d1"}, "draft_send_needs_compose_scope", draftSend},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			helpers := t.TempDir()
			marker := filepath.Join(helpers, "spawned")
			for _, name := range []string{"read-helper", "write-helper", "send-helper"} {
				script := "#!/bin/sh\necho \"$0\" >> " + marker + "\nexit 7\n"
				if err := os.WriteFile(filepath.Join(helpers, name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			config := fmt.Sprintf("[accounts.personal]\nbackend = \"mcp\"\naddresses = [\"me@example.com\"]\nread_credential_cmd = [%q]\nwrite_credential_cmd = [%q]\nsend_credential_cmd = [%q]\n\n[filters.github]\nfrom = \"github\"\n",
				filepath.Join(helpers, "read-helper"), filepath.Join(helpers, "write-helper"), filepath.Join(helpers, "send-helper"))
			f := newFakeMCP(t)
			prepareMCPEnv(t, f, config)
			clearTestEnv(t, "MAILBOX_TOKEN")

			for _, format := range []string{"--text", "--json"} {
				code, stdout, stderr := runConfiguredSend(append(append([]string{}, tc.args...), format)...)
				if code != 1 {
					t.Fatalf("%s exit = %d, stdout %q, stderr %q", format, code, stdout, stderr)
				}
				if format == "--text" {
					if stderr != "mailbox: "+tc.message+"\n" {
						t.Fatalf("stderr = %q, want %q", stderr, tc.message)
					}
					continue
				}
				want := map[string]any{"error": map[string]any{"code": tc.code, "account": "personal", "message": tc.message}}
				if got := decodeJSONDocument(t, stdout); !reflect.DeepEqual(got, want) {
					t.Fatalf("envelope = %#v, want %#v", got, want)
				}
			}
			if len(f.recorded()) != 0 {
				t.Fatalf("MCP calls = %#v, want none", f.recorded())
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("a credential helper ran before the refusal")
			}
		})
	}
}

func TestStatusRESTRowNamesBackend(t *testing.T) {
	g := newGmailTestServer(t)
	code, value, _ := runJSON(t, g, "status", "--json")
	row := value["accounts"].([]any)[0].(map[string]any)
	if code != 0 || row["backend"] != "rest" || row["mcp_requests"] != nil || row["addresses"] != nil {
		t.Fatalf("status = %d %#v, want a rest row without MCP fields", code, row)
	}
	code, stdout, _ := runCLI(t, g, "status", "--text")
	if code != 0 || !strings.Contains(stdout, "  backend: rest\n") || !strings.Contains(stdout, "  profile: user@example.com\n") {
		t.Fatalf("status --text = %d %q", code, stdout)
	}
}

func TestStatusDateMustBeACalendarDate(t *testing.T) {
	for _, date := range []string{"2026-13-01", "2026-02-30", "12/22/2026", "2026-1-5"} {
		var stdout, stderr bytes.Buffer
		if code := Run([]string{"status", "--date", date, "--json"}, &stdout, &stderr); code != 2 {
			t.Fatalf("status --date %s = %d, want usage error", date, code)
		}
		if !strings.Contains(stdout.String(), `"code":"usage"`) || !strings.Contains(stderr.String(), "--date") {
			t.Fatalf("status --date %s stdout %q stderr %q", date, stdout.String(), stderr.String())
		}
	}
}
