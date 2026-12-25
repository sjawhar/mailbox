package gmailmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/mailbox/internal/gmail"
)

// fakeCredentials hands out tokens[i] after i invalidations.
type fakeCredentials struct {
	tokens        []string
	invalidations int
}

func (f *fakeCredentials) AccessToken(context.Context) (string, error) {
	return f.tokens[min(f.invalidations, len(f.tokens)-1)], nil
}

func (f *fakeCredentials) Invalidate(context.Context) error {
	f.invalidations++
	return nil
}

type usageAdd struct {
	account string
	cost    int
}

type recordedUsage struct {
	mu   sync.Mutex
	adds []usageAdd
}

func (r *recordedUsage) Add(account string, cost int, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adds = append(r.adds, usageAdd{account, cost})
	return nil
}

func (r *recordedUsage) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, add := range r.adds {
		total += add.cost
	}
	return total
}

// toolCall is one decoded tools/call POST.
type toolCall struct {
	ID        int64
	Method    string
	Name      string
	Arguments map[string]any
	Header    http.Header
	Body      map[string]any
}

type testServer struct {
	t      *testing.T
	server *httptest.Server
	mu     sync.Mutex
	calls  []toolCall
	answer func(w http.ResponseWriter, call toolCall)
}

func newTestServer(t *testing.T, answer func(w http.ResponseWriter, call toolCall)) *testServer {
	t.Helper()
	s := &testServer{t: t, answer: answer}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Errorf("decode request %s: %v", body, err)
			return
		}
		var envelope struct {
			ID     int64 `json:"id"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Errorf("decode request envelope %s: %v", body, err)
			return
		}
		call := toolCall{ID: envelope.ID, Method: r.Method, Name: envelope.Params.Name, Arguments: envelope.Params.Arguments, Header: r.Header.Clone(), Body: decoded}
		s.mu.Lock()
		s.calls = append(s.calls, call)
		s.mu.Unlock()
		s.answer(w, call)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *testServer) recorded() []toolCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]toolCall(nil), s.calls...)
}

type testClient struct {
	*Client
	read   *fakeCredentials
	write  *fakeCredentials
	usage  *recordedUsage
	sleeps []time.Duration
}

func newTestClient(t *testing.T, server *testServer) *testClient {
	t.Helper()
	t.Setenv("MAILBOX_GMAIL_MCP_URL", server.server.URL)
	read := &fakeCredentials{tokens: []string{"read-token", "read-token-2"}}
	write := &fakeCredentials{tokens: []string{"write-token", "write-token-2"}}
	usage := &recordedUsage{}
	client := &testClient{read: read, write: write, usage: usage}
	client.Client = NewClient(ClientConfig{
		ClientConfig: gmail.ClientConfig{Read: read, Write: write, Account: "work"},
		Addresses:    []string{"me@example.com", "alias@example.com"},
		Usage:        usage,
	})
	client.Client.sleep = func(_ context.Context, delay time.Duration) error {
		client.sleeps = append(client.sleeps, delay)
		return nil
	}
	client.Client.jitter = func(time.Duration) time.Duration { return 0 }
	return client
}

// writeResult answers call with a complete result whose output object is
// both structuredContent and the JSON text content.
func writeResult(t *testing.T, w http.ResponseWriter, call toolCall, output any) {
	t.Helper()
	text, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	writeJSON(t, w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      call.ID,
		"result": map[string]any{
			"resultType":        "complete",
			"content":           []map[string]any{{"type": "text", "text": string(text)}},
			"structuredContent": output,
		},
	})
}

// writeToolError answers call with result.isError and Google's error metadata.
func writeToolError(t *testing.T, w http.ResponseWriter, call toolCall, code int, status, reason, message string) {
	t.Helper()
	result := map[string]any{
		"resultType": "complete",
		"isError":    true,
		"content":    []map[string]any{{"type": "text", "text": message}},
	}
	if code != 0 {
		result["_meta"] = map[string]any{"google.com/error": map[string]any{
			"code": code, "message": message, "status": status,
			"details": []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": reason, "domain": "mcp.googleapis.com"}},
		}}
	}
	writeJSON(t, w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
}

func writeJSON(t *testing.T, w http.ResponseWriter, status int, value any) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func minimalThread(id string, labels ...string) map[string]any {
	return map[string]any{
		"id": id,
		"messages": []map[string]any{{
			"id":           "m-" + id,
			"snippet":      "snippet " + id,
			"subject":      "Subject " + id,
			"sender":       "alice@example.com",
			"toRecipients": []string{"me@example.com"},
			"date":         "2026-12-20T10:00:00Z",
			"labelIds":     labels,
		}},
	}
}

func threadIDs(threads []*gmail.Thread) []string {
	ids := make([]string, len(threads))
	for index, thread := range threads {
		ids[index] = thread.ID
	}
	return ids
}

func argString(call toolCall, name string) string {
	value, _ := call.Arguments[name].(string)
	return value
}

func argNumber(call toolCall, name string) int {
	value, _ := call.Arguments[name].(float64)
	return int(value)
}

func argStrings(call toolCall, name string) []string {
	raw, _ := call.Arguments[name].([]any)
	values := make([]string, len(raw))
	for index, item := range raw {
		values[index] = fmt.Sprint(item)
	}
	return values
}
