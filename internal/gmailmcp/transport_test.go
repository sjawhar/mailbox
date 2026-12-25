package gmailmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/mailbox/internal/gmail"
)

func TestCallSendsOnePostWithProtocolHeadersAndMeta(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeResult(t, w, call, map[string]any{"labels": []any{}})
	})
	client := newTestClient(t, server)

	if _, err := client.ListLabels(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := server.recorded()
	if len(calls) != 1 || calls[0].Method != http.MethodPost {
		t.Fatalf("calls = %#v, want one POST", calls)
	}
	call := calls[0]
	for name, want := range map[string]string{
		"Authorization":        "Bearer read-token",
		"Content-Type":         "application/json",
		"Accept":               "application/json, text/event-stream",
		"Mcp-Protocol-Version": "2026-07-28",
		"Mcp-Method":           "tools/call",
		"Mcp-Name":             "list_labels",
	} {
		if got := call.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if call.Body["jsonrpc"] != "2.0" || call.Body["method"] != "tools/call" || call.ID == 0 {
		t.Fatalf("envelope = %#v, want a JSON-RPC 2.0 tools/call with an id", call.Body)
	}
	params := call.Body["params"].(map[string]any)
	if params["name"] != "list_labels" || !reflect.DeepEqual(params["arguments"], map[string]any{}) {
		t.Fatalf("params = %#v, want list_labels with {} arguments", params)
	}
	meta := params["_meta"].(map[string]any)
	if meta["io.modelcontextprotocol/protocolVersion"] != "2026-07-28" {
		t.Errorf("protocolVersion = %#v", meta["io.modelcontextprotocol/protocolVersion"])
	}
	info := meta["io.modelcontextprotocol/clientInfo"].(map[string]any)
	if info["name"] != "mailbox" || info["version"] == "" {
		t.Errorf("clientInfo = %#v, want mailbox and a version", info)
	}
	wantCapabilities := map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}
	if !reflect.DeepEqual(meta["io.modelcontextprotocol/clientCapabilities"], wantCapabilities) {
		t.Errorf("clientCapabilities = %#v, want %#v", meta["io.modelcontextprotocol/clientCapabilities"], wantCapabilities)
	}
	if !reflect.DeepEqual(client.usage.adds, []usageAdd{{"work", 1}}) {
		t.Fatalf("usage = %#v, want one list_labels request at cost 1", client.usage.adds)
	}
}

func TestCallDecodesEveryAnswerShape(t *testing.T) {
	labels := `{"labels":[{"labelId":"Label_7","name":"Newsletters","labelType":"USER"}]}`
	cases := []struct {
		name   string
		answer func(w http.ResponseWriter, call toolCall)
		want   []gmail.Label
	}{
		{
			name: "structured content",
			answer: func(w http.ResponseWriter, call toolCall) {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"structuredContent":%s,"content":[{"type":"text","text":"ignored"}]}}`, call.ID, labels)
			},
			want: []gmail.Label{{ID: "Label_7", Name: "Newsletters", Type: "user"}},
		},
		{
			name: "JSON text content",
			answer: func(w http.ResponseWriter, call toolCall) {
				text, _ := json.Marshal(labels)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"resultType":"complete","content":[{"type":"text","text":%s}]}}`, call.ID, text)
			},
			want: []gmail.Label{{ID: "Label_7", Name: "Newsletters", Type: "user"}},
		},
		{
			name: "server-sent events after a notification",
			answer: func(w http.ResponseWriter, call toolCall) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: message\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\r\n\r\n")
				fmt.Fprintf(w, ": keep-alive\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\ndata: \"result\":{\"structuredContent\":%s}}\n\n", call.ID, labels)
			},
			want: []gmail.Label{{ID: "Label_7", Name: "Newsletters", Type: "user"}},
		},
		{
			name: "server-sent events after a priming event",
			answer: func(w http.ResponseWriter, call toolCall) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "id: 0\ndata: \n\n")
				fmt.Fprintf(w, "id: 1\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"structuredContent\":%s}}\n\n", call.ID, labels)
			},
			want: []gmail.Label{{ID: "Label_7", Name: "Newsletters", Type: "user"}},
		},
		{
			name: "server-sent events after events that answer nothing",
			answer: func(w http.ResponseWriter, call toolCall) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: not json\n\n")
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"result\":{\"structuredContent\":{\"labels\":[]}}}\n\n")
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"structuredContent\":{\"labels\":[]}}}\n\n", call.ID+1)
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"structuredContent\":%s}}\n\n", call.ID, labels)
			},
			want: []gmail.Label{{ID: "Label_7", Name: "Newsletters", Type: "user"}},
		},
		{
			name: "empty object means zero items",
			answer: func(w http.ResponseWriter, call toolCall) {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"structuredContent":{},"content":[{"type":"text","text":"{}"}]}}`, call.ID)
			},
			want: []gmail.Label{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t, tc.answer)
			client := newTestClient(t, server)
			got, err := client.ListLabels(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("labels = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestCallInputRequiredRefusesWithoutAnswering(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      call.ID,
			"result": map[string]any{
				"resultType": "input_required",
				"inputRequests": map[string]any{"approval_choice": map[string]any{
					"method": "elicitation/create",
					"params": map[string]any{"mode": "form", "message": "Add label?"},
				}},
				"requestState": `{"elicitationId":"e1","requestBinding":"b1"}`,
			},
		})
	})
	client := newTestClient(t, server)

	err := client.ModifyThreads(context.Background(), []string{"t1", "t2"}, []string{"Label_7"}, nil)
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Tool != "label_thread" {
		t.Fatalf("err = %v, want an approval refusal naming label_thread", err)
	}
	if message := err.Error(); !strings.Contains(message, "label_thread") || !strings.Contains(message, "Google asked for a person's approval") {
		t.Fatalf("message = %q, want the tool and Google's approval request named", message)
	}
	calls := server.recorded()
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want one call and no answer or further thread", len(calls))
	}
	if _, answered := calls[0].Body["params"].(map[string]any)["inputResponses"]; answered {
		t.Fatal("request carried inputResponses")
	}
}

func TestCallToolErrorCarriesGoogleError(t *testing.T) {
	t.Run("structured not found", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 404, "NOT_FOUND", "notFound", "Requested entity was not found.")
		})
		client := newTestClient(t, server)
		_, err := client.GetThread(context.Background(), "t-missing", "full")
		var failure *ToolError
		if !errors.As(err, &failure) || failure.Tool != "get_thread" || failure.Code != 404 || failure.Reason != "notFound" {
			t.Fatalf("err = %#v, want get_thread tool error with Google's code and reason", err)
		}
		if !gmail.IsNotFound(err) || !strings.Contains(err.Error(), "Requested entity was not found.") {
			t.Fatalf("err = %v, want gmail.IsNotFound and Google's message", err)
		}
	})
	t.Run("message only", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 0, "", "", "Action could not be completed.")
		})
		client := newTestClient(t, server)
		_, err := client.ListLabels(context.Background())
		var failure *ToolError
		if !errors.As(err, &failure) || failure.Code != 0 || failure.Message != "Action could not be completed." {
			t.Fatalf("err = %#v, want a tool error carrying the content text", err)
		}
	})
	t.Run("user denied", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 400, "FAILED_PRECONDITION", "UserDeniedAction", "Action canceled. The user declined the confirmation request.")
		})
		client := newTestClient(t, server)
		_, err := client.ListLabels(context.Background())
		if err == nil || !strings.Contains(err.Error(), "UserDeniedAction") {
			t.Fatalf("err = %v, want the denial reason named", err)
		}
	})
}

func TestCallJSONRPCErrorKeepsCodeAndMessage(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      call.ID,
			"error": map[string]any{
				"code":    -32021,
				"message": "Action could not be completed. This action requires user confirmation, which this client does not support.",
				"data":    map[string]any{"requiredCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}},
			},
		})
	})
	client := newTestClient(t, server)
	_, err := client.ListLabels(context.Background())
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32021 || !strings.Contains(err.Error(), "-32021") || !strings.Contains(err.Error(), "requires user confirmation") {
		t.Fatalf("err = %v, want JSON-RPC code and message", err)
	}
}

// TestCallHTTPJSONRPCErrorKeepsCodeAndMessage covers Google's answer to a call
// without the Mcp-Method or Mcp-Name header: HTTP 400 with a JSON-RPC error.
func TestCallHTTPJSONRPCErrorKeepsCodeAndMessage(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeJSON(t, w, http.StatusBadRequest, map[string]any{
			"jsonrpc": "2.0",
			"id":      call.ID,
			"error":   map[string]any{"code": -32020, "message": "Header missing"},
		})
	})
	client := newTestClient(t, server)
	_, err := client.ListLabels(context.Background())
	var apiErr *gmail.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "JSON-RPC error -32020: Header missing") {
		t.Fatalf("err = %v, want HTTP 400 naming JSON-RPC error -32020 and its message", err)
	}
	if calls := len(server.recorded()); calls != 1 {
		t.Fatalf("calls = %d, want one POST, not retried", calls)
	}
}

// TestCallHTTPErrorEventStreamSkipsEventsThatAnswerNothing reads an HTTP error
// sent as an event stream from the first event that carries an error, after a
// priming event and a notification.
func TestCallHTTPErrorEventStreamSkipsEventsThatAnswerNothing(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, "id: 0\ndata: \n\n")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"error\":{\"code\":-32020,\"message\":\"Header missing\"}}\n\n", call.ID)
	})
	client := newTestClient(t, server)
	_, err := client.ListLabels(context.Background())
	var apiErr *gmail.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "JSON-RPC error -32020: Header missing") {
		t.Fatalf("err = %v, want HTTP 400 naming JSON-RPC error -32020 and its message", err)
	}
}

// TestCallHTTPErrorEventStreamWithoutIDRetriesRateLimit reads Google's error
// object, which names no request id, from an event stream: its reason makes
// the 403 a rate limit, so the call is retried as for a JSON body.
func TestCallHTTPErrorEventStreamWithoutIDRetriesRateLimit(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "id: 0\ndata: \n\n")
		fmt.Fprint(w, "data: not json\n\n")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		fmt.Fprint(w, "data: {\"error\":{\"code\":403,\"message\":\"User rate limit exceeded\",\"errors\":[{\"reason\":\"userRateLimitExceeded\"}]}}\n\n")
	})
	client := newTestClient(t, server)
	_, err := client.ListLabels(context.Background())
	var apiErr *gmail.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || apiErr.Reason != "userRateLimitExceeded" || !strings.Contains(apiErr.Message, "User rate limit exceeded") {
		t.Fatalf("err = %v, want HTTP 403 keeping reason userRateLimitExceeded", err)
	}
	if calls := len(server.recorded()); calls != gmail.MaxRateLimitRetries+1 || len(client.sleeps) != gmail.MaxRateLimitRetries {
		t.Fatalf("calls = %d, sleeps = %d; want %d attempts with a wait before each retry", calls, len(client.sleeps), gmail.MaxRateLimitRetries+1)
	}
}

// TestCallHTTPErrorEventStreamWithoutIDKeepsToolResultMessage reads a bare
// tool result, which names no request id, from an event stream, as Google
// sends for a rejected token.
func TestCallHTTPErrorEventStreamWithoutIDKeepsToolResultMessage(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, "id: 0\ndata: \n\n")
		fmt.Fprint(w, "data: {\"result\":{\"content\":[{\"text\":\"Request had invalid authentication credentials.\",\"type\":\"text\"}],\"isError\":true}}\n\n")
	})
	client := newTestClient(t, server)
	_, err := client.ListLabels(context.Background())
	var apiErr *gmail.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Message != "Request had invalid authentication credentials." {
		t.Fatalf("err = %v, want HTTP 400 keeping the tool result's message", err)
	}
	if calls := len(server.recorded()); calls != 1 {
		t.Fatalf("calls = %d, want one POST, not retried", calls)
	}
}

func TestCallEventStreamWithoutAResponseFails(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "id: 0\ndata: \n\n")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"structuredContent\":{\"labels\":[]}}}\n\n", call.ID+1)
	})
	client := newTestClient(t, server)
	if _, err := client.ListLabels(context.Background()); err == nil || !strings.Contains(err.Error(), "event stream ended without a JSON-RPC response") {
		t.Fatalf("err = %v, want the missing response named", err)
	}
}

// writeUnauthorized answers with the HTTP 401 and body Google sends for an
// invalid access token.
func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("WWW-Authenticate", `Bearer realm="https://accounts.google.com/", error="invalid_token"`)
	w.WriteHeader(http.StatusUnauthorized)
	fmt.Fprint(w, `{"result":{"content":[{"text":"Request had invalid authentication credentials. Expected OAuth 2 access token.","type":"text"}],"isError":true}}`)
}

func TestCallUnauthorizedRemintsOnceThenRetries(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		if call.Header.Get("Authorization") == "Bearer read-token" {
			writeUnauthorized(w)
			return
		}
		writeResult(t, w, call, map[string]any{"labels": []any{}})
	})
	client := newTestClient(t, server)
	if _, err := client.ListLabels(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := server.recorded()
	if client.read.invalidations != 1 || len(calls) != 2 || calls[1].Header.Get("Authorization") != "Bearer read-token-2" {
		t.Fatalf("invalidations = %d, calls = %d, want one re-mint and a retry with the new token", client.read.invalidations, len(calls))
	}
	if client.usage.total() != 2 {
		t.Fatalf("usage = %d, want both POSTs counted", client.usage.total())
	}
}

func TestCallUnauthorizedTwiceIsStillUnauthorized(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeUnauthorized(w)
	})
	client := newTestClient(t, server)
	_, err := client.ListLabels(context.Background())
	if !gmail.IsStillUnauthorized(err) {
		t.Fatalf("err = %v, want gmail.ErrStillUnauthorized", err)
	}
	if client.read.invalidations != 1 || len(server.recorded()) != 2 || client.usage.total() != 2 {
		t.Fatalf("invalidations = %d, calls = %d, usage = %d; want one re-mint, two counted POSTs", client.read.invalidations, len(server.recorded()), client.usage.total())
	}
}

func TestCallInsufficientScopeNamesRequiredScope(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeJSON(t, w, http.StatusForbidden, map[string]any{"error": map[string]any{
			"code":    403,
			"message": "Request had insufficient authentication scopes.",
			"status":  "PERMISSION_DENIED",
			"details": []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "ACCESS_TOKEN_SCOPE_INSUFFICIENT"}},
		}})
	})
	client := newTestClient(t, server)
	receipts, err := client.ModifyThreadsReceipts(context.Background(), []string{"t1", "t2"}, nil, []string{"INBOX"})
	var scoped *gmail.ErrInsufficientScope
	if !gmail.IsInsufficientScope(err) || !errors.As(err, &scoped) || scoped.Scope != "gmail.modify" || scoped.Account != "work" {
		t.Fatalf("err = %v, want insufficient gmail.modify scope for work", err)
	}
	if len(server.recorded()) != 1 || len(receipts.Succeeded) != 0 || len(receipts.Failed) != 0 {
		t.Fatalf("calls = %d, receipts = %#v; want the write stopped at the first thread", len(server.recorded()), receipts)
	}
	if server.recorded()[0].Header.Get("Authorization") != "Bearer write-token" {
		t.Fatalf("unlabel_thread used %q, want the write credential", server.recorded()[0].Header.Get("Authorization"))
	}
}

func TestCallRetriesRateLimitAndServerErrors(t *testing.T) {
	statuses := []int{http.StatusTooManyRequests, http.StatusServiceUnavailable}
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		if len(statuses) > 0 {
			status := statuses[0]
			statuses = statuses[1:]
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			writeJSON(t, w, status, map[string]any{"error": map[string]any{"code": status, "message": "slow down"}})
			return
		}
		writeResult(t, w, call, map[string]any{"threads": []any{}})
	})
	client := newTestClient(t, server)
	if _, err := client.ListThreads(context.Background(), gmail.ListOptions{Query: "x", MaxResults: 5}); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{time.Second, 500 * time.Millisecond}; !reflect.DeepEqual(client.sleeps, want) {
		t.Fatalf("sleeps = %v, want %v", client.sleeps, want)
	}
	if len(server.recorded()) != 3 || client.usage.total() != 30 {
		t.Fatalf("calls = %d, usage = %d; want three search_threads POSTs counted at 10 each", len(server.recorded()), client.usage.total())
	}
}

func TestCallStopsRetryingAfterBound(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeJSON(t, w, http.StatusBadGateway, map[string]any{"error": map[string]any{"code": 502, "message": "bad gateway"}})
	})
	client := newTestClient(t, server)
	_, err := client.ListLabels(context.Background())
	var apiErr *gmail.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadGateway || !strings.Contains(apiErr.Message, "bad gateway") {
		t.Fatalf("err = %v, want the final 502", err)
	}
	if calls := len(server.recorded()); calls != gmail.MaxRateLimitRetries+1 || client.usage.total() != gmail.MaxRateLimitRetries+1 {
		t.Fatalf("calls = %d, usage = %d; want %d counted attempts", calls, client.usage.total(), gmail.MaxRateLimitRetries+1)
	}
}

func TestCallSummarizesOversizedErrorBodies(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeJSON(t, w, http.StatusForbidden, map[string]any{"result": map[string]any{"tools": strings.Repeat("schema ", 2000)}})
	})
	client := newTestClient(t, server)
	_, err := client.ListLabels(context.Background())
	var apiErr *gmail.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || len(err.Error()) > 2*maxErrorMessageBytes {
		t.Fatalf("err = %v (%d bytes), want a bounded 403", err, len(fmt.Sprint(err)))
	}
}
