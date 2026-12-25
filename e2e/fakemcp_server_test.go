package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// mcpProtocolVersion is the MCP revision mailbox declares on every call, in
// the MCP-Protocol-Version header and in the request's _meta.
const mcpProtocolVersion = "2026-07-28"

// mcpCall is one POST the fake Gmail MCP server received.
type mcpCall struct {
	HTTPMethod string
	Header     http.Header
	// Bearer is the whole Authorization header, "Bearer <token>".
	Bearer  string
	JSONRPC string
	Method  string
	ID      json.RawMessage
	Tool    string
	Args    map[string]any
	// Params is the whole params object, so a test sees any field beyond
	// name, arguments and _meta, such as an answer to an approval request.
	Params map[string]any
	Meta   map[string]any
}

// mcpFixture is a message or draft the fake serves: its fields as Google's
// tools return them, and its raw form, empty for one Google gives no raw form
// of.
type mcpFixture struct {
	fields map[string]any
	raw    []byte
}

// fakeMCP is an httptest Gmail MCP server. It decodes each JSON-RPC
// tools/call POST, records it, refuses it as Google does when its Mcp-Method
// or Mcp-Name header is missing or wrong, and answers from its fixtures. A
// test can switch it to answer in text/event-stream form, to answer a tool
// with input_required, or to refuse every RAW read with Google's tool error.
type fakeMCP struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	calls    []mcpCall
	threads  map[string][]string // thread id: message ids, oldest first
	listing  []string            // search_threads answer for a query searches lacks
	searches map[string][]string // search_threads answer by query
	messages map[string]mcpFixture
	labels   []map[string]any
	drafts   map[string]mcpFixture
	order    []string // list_drafts answer order

	eventStream bool
	approval    map[string]bool
	rawRefused  bool
	sendRules   bool
	serial      int
}

// mcpOriginal is the raw form of m-t1, the newest message of thread t1:
// Alice wrote to the account and Bob, copying Carol and the account's alias.
const mcpOriginal = "From: Alice <alice@example.com>\r\n" +
	"To: me@example.com, Bob <bob@example.com>\r\n" +
	"Cc: Carol <carol@example.com>, alias@example.com\r\n" +
	"Subject: Plans\r\n" +
	"Message-ID: <orig@example.com>\r\n" +
	"References: <root@example.com>\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: text/plain; charset=UTF-8\r\n" +
	"\r\n" +
	"Hello from MCP\r\n"

// mcpListOriginal is m-list, the only message of thread t-list: Alice's
// message whose Reply-To names a list, not her.
var mcpListOriginal = strings.Replace(mcpOriginal, "Subject: Plans\r\n", "Reply-To: Lists <list@example.com>\r\nSubject: Plans\r\n", 1)

// mcpSelfOriginal is m-self, the only message of thread t-self: the account
// wrote from its alias to Dana and its own primary address, copying Erin.
const mcpSelfOriginal = "From: Me <alias@example.com>\r\n" +
	"To: Dana <dana@example.com>, me@example.com\r\n" +
	"Cc: Erin <erin@example.com>\r\n" +
	"Subject: Kickoff\r\n" +
	"Message-ID: <self@example.com>\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: text/plain; charset=UTF-8\r\n" +
	"\r\n" +
	"See you there\r\n"

// mcpDraftOriginal is the raw form of draft d1, a body-only draft.
const mcpDraftOriginal = "To: Bob <bob@example.com>\r\n" +
	"Subject: Old subject\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: text/plain; charset=UTF-8\r\n" +
	"\r\n" +
	"draft body"

func newFakeMCP(t *testing.T) *fakeMCP {
	t.Helper()
	f := &fakeMCP{
		t: t,
		threads: map[string][]string{
			"t1":     {"m-t0", "m-t1"},
			"t2":     {"m-t2"},
			"t-list": {"m-list"},
			"t-self": {"m-self"},
		},
		listing:  []string{"t1", "t2"},
		searches: map[string][]string{"from:alice is:unread": {"t1"}},
		messages: map[string]mcpFixture{
			"m-t0":   {fields: mcpMessage("m-t0", "t1", "Plans", "bob@example.com", "Bob", "2026-12-19T09:00:00Z", "Earlier note", "", "INBOX")},
			"m-t1":   {fields: mcpMessage("m-t1", "t1", "Plans", "alice@example.com", "Alice", "2026-12-20T10:00:00Z", "Hello from MCP", "<p>Hello from <b>MCP</b></p>", "INBOX", "UNREAD"), raw: []byte(mcpOriginal)},
			"m-t2":   {fields: mcpMessage("m-t2", "t2", "CI passed", "notifications@github.com", "GitHub", "2026-12-18T08:00:00Z", "Build green", "", "INBOX")},
			"m-list": {fields: mcpMessage("m-list", "t-list", "Plans", "alice@example.com", "Alice", "2026-12-16T10:00:00Z", "Hello from MCP", "", "INBOX"), raw: []byte(mcpListOriginal)},
			"m-self": {fields: mcpMessage("m-self", "t-self", "Kickoff", "alias@example.com", "Me", "2026-12-17T10:00:00Z", "See you there", "", "SENT"), raw: []byte(mcpSelfOriginal)},
		},
		labels: []map[string]any{
			{"labelId": "INBOX", "name": "INBOX", "labelType": "SYSTEM"},
			{"labelId": "UNREAD", "name": "UNREAD", "labelType": "SYSTEM"},
			{"labelId": "Label_7", "name": "Newsletters", "labelType": "USER"},
		},
		drafts: map[string]mcpFixture{
			"d1": {fields: map[string]any{
				"id": "d1", "messageId": "m-d1", "threadId": "t-d1", "subject": "Old subject",
				"toRecipients": []string{"bob@example.com"}, "date": "2026-12-21T10:00:00Z",
				"snippet": "draft body", "plaintextBody": "draft body",
			}, raw: []byte(mcpDraftOriginal)},
			// d-att holds an attachment, so Google gives no raw form of it.
			"d-att": {fields: map[string]any{
				"id": "d-att", "messageId": "m-d-att", "threadId": "t-d-att", "subject": "Report",
				"toRecipients": []string{"bob@example.com"}, "date": "2026-12-01T10:00:00Z",
				"snippet": "see attached", "plaintextBody": "see attached",
			}},
		},
		order:    []string{"d-att", "d1"},
		approval: map[string]bool{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

// mcpMessage returns a message's fields as get_message FULL_CONTENT gives
// them, addressed to the account's primary address.
func mcpMessage(id, threadID, subject, sender, senderName, date, text, html string, labels ...string) map[string]any {
	fields := map[string]any{
		"id":                  id,
		"threadId":            threadID,
		"snippet":             text,
		"subject":             subject,
		"sender":              sender,
		"toRecipients":        []string{"me@example.com"},
		"date":                date,
		"labelIds":            labels,
		"addressDisplayNames": []any{map[string]any{"emailAddress": sender, "displayName": senderName}},
		"plaintextBody":       text,
	}
	if html != "" {
		fields["htmlBody"] = html
	}
	return fields
}

// answerWithEventStream makes every later answer a text/event-stream body.
func (f *fakeMCP) answerWithEventStream() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.eventStream = true
}

// requireApproval makes tool answer input_required, as Google does for a
// call it pauses for a person's approval.
func (f *fakeMCP) requireApproval(tool string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approval[tool] = true
}

// refuseRawForms makes every RAW get_message and get_draft fail with the
// tool error Google gives for a message or draft with non-body parts.
func (f *fakeMCP) refuseRawForms() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rawRefused = true
}

// enforceGoogleSendRules makes the fake refuse three calls as Google's Gmail
// MCP server refuses them: reply under a token with no read scope,
// send_message with a draftId under a token with no compose or modify scope,
// and any attachment of a composite type (message/* or multipart/*), such as
// message/rfc822. mcpTokenScopes gives the scope each e2e class token stands
// for.
func (f *fakeMCP) enforceGoogleSendRules() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendRules = true
}

// mcpTokenScopes is the one Gmail scope each e2e class token stands for: the
// scope of mailbox's credential class of that name (README, Authentication).
var mcpTokenScopes = map[string]string{
	mcpReadToken:  "https://www.googleapis.com/auth/gmail.readonly",
	mcpWriteToken: "https://www.googleapis.com/auth/gmail.modify",
	mcpSendToken:  "https://www.googleapis.com/auth/gmail.send",
}

// sendRuleRefusal returns Google's tool error for call under
// enforceGoogleSendRules, with the message Google gave live, or nil when
// Google took such a call. The caller holds f.mu.
func (f *fakeMCP) sendRuleRefusal(call mcpCall) map[string]any {
	if !f.sendRules {
		return nil
	}
	const gmail = "https://www.googleapis.com/auth/gmail."
	scope := mcpTokenScopes[strings.TrimPrefix(call.Bearer, "Bearer ")]
	holds := func(scopes ...string) bool {
		for _, want := range scopes {
			if scope == want {
				return true
			}
		}
		return false
	}
	switch {
	case call.Tool == "reply" && !holds("https://mail.google.com/", gmail+"modify", gmail+"readonly", gmail+"messages", gmail+"messages.readonly"):
		return toolFailure(http.StatusForbidden, "PERMISSION_DENIED", "Replying to a message requires message read permissions. Caller's OAuth token does not have any of the required scopes: [https://mail.google.com/, "+gmail+"modify, "+gmail+"readonly, "+gmail+"messages, "+gmail+"messages.readonly].")
	case call.Tool == "send_message" && stringArg(call.Args, "draftId") != "" && !holds("https://mail.google.com/", gmail+"modify", gmail+"compose"):
		return toolFailure(http.StatusForbidden, "PERMISSION_DENIED", "Sending an existing draft using draft_id requires draft send permissions. Caller's OAuth token does not have any of the required scopes: [https://mail.google.com/, "+gmail+"modify, "+gmail+"compose].")
	}
	attachments, _ := call.Args["attachments"].([]any)
	for _, item := range attachments {
		attachment, _ := item.(map[string]any)
		mimeType, _ := attachment["mimeType"].(string)
		if mediaType := strings.ToLower(mimeType); strings.HasPrefix(mediaType, "message/") || strings.HasPrefix(mediaType, "multipart/") {
			return toolFailure(http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid attachment mime_type: composite MIME type '"+mimeType+"' is not supported")
		}
	}
	return nil
}

// raw returns the raw form the fake serves for message id.
func (f *fakeMCP) raw(id string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.messages[id].raw
}

func (f *fakeMCP) recorded() []mcpCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mcpCall(nil), f.calls...)
}

// toolCalls returns the recorded calls of tool, in order.
func (f *fakeMCP) toolCalls(tool string) []mcpCall {
	var calls []mcpCall
	for _, call := range f.recorded() {
		if call.Tool == tool {
			calls = append(calls, call)
		}
	}
	return calls
}

// toolNames returns the tool of each recorded call, in order.
func (f *fakeMCP) toolNames() []string {
	names := []string{}
	for _, call := range f.recorded() {
		names = append(names, call.Tool)
	}
	return names
}

// requireProtocol fails t unless every recorded call was a JSON-RPC 2.0
// tools/call POST with mailbox's MCP headers (Mcp-Name naming the call's
// tool), a bearer token, and a _meta that declares the protocol version,
// mailbox as client, and form elicitation.
func (f *fakeMCP) requireProtocol(t *testing.T) {
	t.Helper()
	for index, call := range f.recorded() {
		where := fmt.Sprintf("MCP call %d (%s)", index, call.Tool)
		if call.HTTPMethod != http.MethodPost || call.JSONRPC != "2.0" || call.Method != "tools/call" || len(call.ID) == 0 || string(call.ID) == "null" {
			t.Errorf("%s = %s jsonrpc %q method %q id %s, want a JSON-RPC 2.0 tools/call POST with an id", where, call.HTTPMethod, call.JSONRPC, call.Method, call.ID)
		}
		if got := call.Header.Get("MCP-Protocol-Version"); got != mcpProtocolVersion {
			t.Errorf("%s MCP-Protocol-Version = %q, want %q", where, got, mcpProtocolVersion)
		}
		if got := call.Header.Get("Mcp-Method"); got != "tools/call" {
			t.Errorf("%s Mcp-Method = %q, want tools/call", where, got)
		}
		if got := call.Header.Get("Mcp-Name"); got == "" || got != call.Tool {
			t.Errorf("%s Mcp-Name = %q, want %q", where, got, call.Tool)
		}
		if got := call.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("%s Content-Type = %q, want application/json", where, got)
		}
		if accept := call.Header.Get("Accept"); !strings.Contains(accept, "application/json") || !strings.Contains(accept, "text/event-stream") {
			t.Errorf("%s Accept = %q, want JSON and event streams", where, accept)
		}
		if token, ok := strings.CutPrefix(call.Bearer, "Bearer "); !ok || token == "" {
			t.Errorf("%s Authorization = %q, want a bearer token", where, call.Bearer)
		}
		if got := call.Meta["io.modelcontextprotocol/protocolVersion"]; got != mcpProtocolVersion {
			t.Errorf("%s _meta protocolVersion = %#v, want %q", where, got, mcpProtocolVersion)
		}
		client, _ := call.Meta["io.modelcontextprotocol/clientInfo"].(map[string]any)
		if client["name"] != "mailbox" {
			t.Errorf("%s _meta clientInfo = %#v, want mailbox", where, call.Meta["io.modelcontextprotocol/clientInfo"])
		}
		capabilities, _ := call.Meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
		elicitation, _ := capabilities["elicitation"].(map[string]any)
		if _, form := elicitation["form"].(map[string]any); !form {
			t.Errorf("%s _meta clientCapabilities = %#v, want form elicitation declared", where, call.Meta["io.modelcontextprotocol/clientCapabilities"])
		}
	}
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  map[string]any  `json:"params"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  map[string]any  `json:"result,omitempty"`
	Error   map[string]any  `json:"error,omitempty"`
}

func (f *fakeMCP) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("fake MCP: read request: %v", err)
		http.Error(w, "unreadable request", http.StatusBadRequest)
		return
	}
	var request mcpRequest
	if err := json.Unmarshal(body, &request); err != nil {
		f.t.Errorf("fake MCP: decode request %q: %v", body, err)
		http.Error(w, "invalid JSON-RPC request", http.StatusBadRequest)
		return
	}
	call := mcpCall{
		HTTPMethod: r.Method,
		Header:     r.Header.Clone(),
		Bearer:     r.Header.Get("Authorization"),
		JSONRPC:    request.JSONRPC,
		Method:     request.Method,
		ID:         request.ID,
		Params:     request.Params,
	}
	call.Tool, _ = request.Params["name"].(string)
	call.Args, _ = request.Params["arguments"].(map[string]any)
	call.Meta, _ = request.Params["_meta"].(map[string]any)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	if refusal := mcpHeaderRefusal(r.Header, call.Tool); refusal != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(mcpResponse{JSONRPC: "2.0", ID: request.ID, Error: map[string]any{"code": -32020, "message": refusal}})
		return
	}
	response := mcpResponse{JSONRPC: "2.0", ID: request.ID}
	switch {
	case request.Method != "tools/call":
		f.t.Errorf("fake MCP: unexpected method %q", request.Method)
		response.Error = map[string]any{"code": -32601, "message": "method not found"}
	case f.approval[call.Tool]:
		response.Result = inputRequired(call.Tool)
	case f.sendRuleRefusal(call) != nil:
		response.Result = f.sendRuleRefusal(call)
	default:
		result, known := f.answer(call.Tool, call.Args)
		if !known {
			f.t.Errorf("fake MCP: unexpected tool %q", call.Tool)
			response.Error = map[string]any{"code": -32602, "message": "unknown tool " + call.Tool}
		}
		response.Result = result
	}
	payload, err := json.Marshal(response)
	if err != nil {
		f.t.Errorf("fake MCP: encode answer: %v", err)
		http.Error(w, "unencodable answer", http.StatusInternalServerError)
		return
	}
	if !f.eventStream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
		return
	}
	// An event stream as the MCP transport spec allows: a progress notification,
	// a comment, then the response, its JSON split across two data lines.
	w.Header().Set("Content-Type", "text/event-stream")
	head, tail, _ := strings.Cut(string(payload), `"jsonrpc":"2.0",`)
	fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n")
	fmt.Fprint(w, ": keep-alive\n\n")
	fmt.Fprintf(w, "event: message\nid: 1\ndata: %s\"jsonrpc\":\"2.0\",\ndata: %s\n\n", head, tail)
}

// mcpHeaderRefusal returns the message of the JSON-RPC error -32020 Google's
// MCP servers answer a tools/call with when its Mcp-Method header is not
// tools/call or its Mcp-Name header does not name tool, and "" when both are
// right.
func mcpHeaderRefusal(header http.Header, tool string) string {
	method, name := header.Get("Mcp-Method"), header.Get("Mcp-Name")
	switch {
	case method == "" || name == "":
		return "Header missing"
	case method != "tools/call" || name != tool:
		return "Header mismatch"
	}
	return ""
}

// answer returns tool's result for args, and false for a tool the fake does
// not serve. The caller holds f.mu.
func (f *fakeMCP) answer(tool string, args map[string]any) (map[string]any, bool) {
	switch tool {
	case "search_threads":
		ids, ok := f.searches[stringArg(args, "query")]
		if !ok {
			ids = f.listing
		}
		threads := []any{}
		for _, id := range ids {
			if size := intArg(args, "pageSize"); size > 0 && len(threads) == size {
				break
			}
			threads = append(threads, f.thread(id, false))
		}
		return complete(map[string]any{"threads": threads}), true
	case "get_thread":
		id := stringArg(args, "threadId")
		if _, ok := f.threads[id]; !ok {
			return notFound(), true
		}
		return complete(f.thread(id, stringArg(args, "messageFormat") == "FULL_CONTENT")), true
	case "get_message":
		message, ok := f.messages[stringArg(args, "messageId")]
		if !ok {
			return notFound(), true
		}
		if stringArg(args, "messageFormat") == "RAW" {
			return f.rawAnswer(message, "messages"), true
		}
		return complete(withBodies(message.fields, stringArg(args, "messageFormat") == "FULL_CONTENT")), true
	case "list_labels":
		return complete(map[string]any{"labels": f.labels}), true
	case "label_thread", "unlabel_thread":
		id := stringArg(args, "threadId")
		if _, ok := f.threads[id]; !ok {
			return notFound(), true
		}
		return complete(map[string]any{"id": id}), true
	case "list_drafts":
		drafts := []any{}
		for _, id := range f.order {
			if size := intArg(args, "pageSize"); size > 0 && len(drafts) == size {
				break
			}
			drafts = append(drafts, withBodies(f.drafts[id].fields, true))
		}
		return complete(map[string]any{"drafts": drafts}), true
	case "get_draft":
		draft, ok := f.drafts[stringArg(args, "draftId")]
		if !ok {
			return notFound(), true
		}
		if stringArg(args, "messageFormat") == "RAW" {
			return f.rawAnswer(draft, "drafts"), true
		}
		return complete(withBodies(draft.fields, stringArg(args, "messageFormat") == "FULL_CONTENT")), true
	case "create_draft":
		id := f.next("d-mcp")
		threadID := "t-" + id
		if replied, ok := f.messages[stringArg(args, "replyToMessageId")]; ok {
			threadID, _ = replied.fields["threadId"].(string)
		}
		return complete(map[string]any{"id": id, "messageId": "m-" + id, "threadId": threadID}), true
	case "send_message":
		id := f.next("s-mcp")
		threadID := "t-" + id
		if replied := stringArg(args, "replyThreadId"); replied != "" {
			if _, ok := f.threads[replied]; !ok {
				return notFound(), true
			}
			threadID = replied
		}
		return complete(map[string]any{"id": id, "threadId": threadID}), true
	}
	return nil, false
}

// thread returns thread id with its messages, their bodies only when
// withBody is set.
func (f *fakeMCP) thread(id string, withBody bool) map[string]any {
	messages := []any{}
	for _, messageID := range f.threads[id] {
		messages = append(messages, withBodies(f.messages[messageID].fields, withBody))
	}
	return map[string]any{"id": id, "messages": messages}
}

// rawAnswer answers a RAW read of fixture, or refuses it as Google does when
// the fixture has non-body parts or the fake refuses every raw form.
func (f *fakeMCP) rawAnswer(fixture mcpFixture, kind string) map[string]any {
	if f.rawRefused || len(fixture.raw) == 0 {
		return toolFailure(http.StatusBadRequest, "INVALID_ARGUMENT", "RAW format is only supported for body-only "+kind+".")
	}
	answer := map[string]any{"raw": base64.RawURLEncoding.EncodeToString(fixture.raw)}
	for _, field := range []string{"id", "messageId", "threadId"} {
		if value, ok := fixture.fields[field]; ok {
			answer[field] = value
		}
	}
	return complete(answer)
}

func (f *fakeMCP) next(prefix string) string {
	f.serial++
	return fmt.Sprintf("%s-%d", prefix, f.serial)
}

// withBodies returns a copy of fields, without the bodies unless withBody is
// set.
func withBodies(fields map[string]any, withBody bool) map[string]any {
	copied := maps.Clone(fields)
	if !withBody {
		delete(copied, "plaintextBody")
		delete(copied, "htmlBody")
	}
	return copied
}

func complete(output map[string]any) map[string]any {
	text, _ := json.Marshal(output)
	return map[string]any{
		"resultType":        "complete",
		"content":           []any{map[string]any{"type": "text", "text": string(text)}},
		"structuredContent": output,
	}
}

// toolFailure is a tool error with Google's error detail in _meta.
func toolFailure(code int, status, message string) map[string]any {
	return map[string]any{
		"resultType": "complete",
		"isError":    true,
		"content":    []any{map[string]any{"type": "text", "text": message}},
		"_meta":      map[string]any{"google.com/error": map[string]any{"code": code, "status": status, "message": message}},
	}
}

func notFound() map[string]any {
	return toolFailure(http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
}

// inputRequired is Google's answer to a call it pauses for a person's
// approval: a form elicitation and the state an answer would carry back.
func inputRequired(tool string) map[string]any {
	return map[string]any{
		"resultType": "input_required",
		"inputRequests": map[string]any{"approval": map[string]any{
			"method": "elicitation/create",
			"params": map[string]any{
				"mode":            "form",
				"message":         "Allow " + tool + "?",
				"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"approve": map[string]any{"type": "boolean"}}},
			},
		}},
		"requestState": "approval-state-" + tool,
	}
}

func stringArg(args map[string]any, name string) string {
	value, _ := args[name].(string)
	return value
}

func intArg(args map[string]any, name string) int {
	value, _ := args[name].(float64)
	return int(value)
}
