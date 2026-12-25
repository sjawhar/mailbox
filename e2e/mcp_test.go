package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // the request count's Pacific date must not depend on system tzdata
)

// Each class's credential is a distinct bare token, so a call's bearer
// shows the class it used.
const (
	mcpReadToken  = "mcp-e2e-read-token-0001"
	mcpWriteToken = "mcp-e2e-write-token-0002"
	mcpSendToken  = "mcp-e2e-send-token-0003"
)

// mcpReplyHeadersWarning starts the warning a reply's preview, send output and
// --save-draft output carry on backend "mcp": Google sets no threading headers.
const mcpReplyHeadersWarning = "Google's MCP server sends this reply without In-Reply-To or References"

// mcpConfig is a backend "mcp" account whose read, write and send credentials
// come from environment variables.
const mcpConfig = `default_account = "personal"

[accounts.personal]
backend = "mcp"
addresses = ["me@example.com", "alias@example.com"]
read_credential_env = "MCP_E2E_READ"
write_credential_env = "MCP_E2E_WRITE"
send_credential_env = "MCP_E2E_SEND"
`

// mcpRig runs the built mailbox against a fake Gmail MCP server, with the fake
// REST Gmail API as MAILBOX_GMAIL_BASE_URL only to prove it gets nothing.
type mcpRig struct {
	mcp   *fakeMCP
	rest  *fakeGmail
	env   map[string]string
	state string
}

func newMCPRig(t *testing.T) *mcpRig {
	t.Helper()
	return newMCPRigWithConfig(t, mcpConfig)
}

// newMCPSendRig is newMCPRig with the fake refusing what Google's server
// refused live (enforceGoogleSendRules), so a send row also shows Google takes
// each call it makes.
func newMCPSendRig(t *testing.T) *mcpRig {
	t.Helper()
	rig := newMCPRig(t)
	rig.mcp.enforceGoogleSendRules()
	return rig
}

// newMCPRigWithConfig writes config as a 0600 file and points mailbox at it,
// at both fake servers, and at private cache, state and temporary
// directories. When the test ends it fails the test if the REST Gmail API got
// any request, or if any MCP call lacked mailbox's protocol headers and _meta.
func newMCPRigWithConfig(t *testing.T, config string) *mcpRig {
	t.Helper()
	rig := &mcpRig{mcp: newFakeMCP(t), rest: newFakeGmail(t), state: t.TempDir()}
	rig.env = map[string]string{
		"PATH":                   scrubbedPath,
		"TMPDIR":                 t.TempDir(),
		"MAILBOX_CONFIG":         writeE2EConfig(t, t.TempDir(), config),
		"MAILBOX_CACHE_DIR":      t.TempDir(),
		"MAILBOX_STATE_DIR":      rig.state,
		"MAILBOX_GMAIL_MCP_URL":  rig.mcp.server.URL,
		"MAILBOX_GMAIL_BASE_URL": rig.rest.server.URL,
		"MCP_E2E_READ":           mcpReadToken,
		"MCP_E2E_WRITE":          mcpWriteToken,
		"MCP_E2E_SEND":           mcpSendToken,
	}
	t.Cleanup(func() {
		if calls := rig.rest.recordedCalls(); len(calls) != 0 {
			t.Errorf("the REST Gmail API got %d request(s) from a backend \"mcp\" account: %+v", len(calls), calls)
		}
		rig.mcp.requireProtocol(t)
	})
	return rig
}

func (rig *mcpRig) run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	return runBinary(t, rig.env, args...)
}

// runJSON runs args, which select --json, requires exit code want, and
// returns stdout's one JSON document.
func (rig *mcpRig) runJSON(t *testing.T, want int, args ...string) map[string]any {
	t.Helper()
	code, stdout, stderr := rig.run(t, args...)
	if code != want {
		t.Fatalf("mailbox %q exit = %d, want %d; stdout %q, stderr %q", args, code, want, stdout, stderr)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(stdout), &document); err != nil {
		t.Fatalf("mailbox %q stdout is not one JSON document: %v: %q", args, err, stdout)
	}
	return document
}

// requireRefusal runs args, which select --json, and requires exit 1 with a
// JSON error of code whose message holds each fragment. It returns the error.
func (rig *mcpRig) requireRefusal(t *testing.T, args []string, code string, fragments ...string) map[string]any {
	t.Helper()
	failure, _ := rig.runJSON(t, 1, args...)["error"].(map[string]any)
	if failure["code"] != code {
		t.Fatalf("mailbox %q error = %#v, want code %s", args, failure, code)
	}
	message, _ := failure["message"].(string)
	for _, fragment := range fragments {
		if !strings.Contains(message, fragment) {
			t.Fatalf("mailbox %q error message %q lacks %q", args, message, fragment)
		}
	}
	return failure
}

// mcpStep is a tool call a row expects and the token it must carry.
type mcpStep struct {
	tool  string
	token string
}

// requireCalls fails t unless calls are exactly want, in order, each with its
// token as bearer.
func requireCalls(t *testing.T, calls []mcpCall, want ...mcpStep) {
	t.Helper()
	got := make([]mcpStep, len(calls))
	for index, call := range calls {
		got[index] = mcpStep{call.Tool, strings.TrimPrefix(call.Bearer, "Bearer ")}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("MCP calls (tool, bearer token) = %v, want %v", got, want)
	}
}

// requireArgs fails t unless call's arguments are exactly want.
func requireArgs(t *testing.T, call mcpCall, want map[string]any) {
	t.Helper()
	if !reflect.DeepEqual(call.Args, want) {
		t.Fatalf("%s arguments = %#v, want %#v", call.Tool, call.Args, want)
	}
}

// requireArgKeys fails t unless call's arguments have exactly keys.
func requireArgKeys(t *testing.T, call mcpCall, keys ...string) {
	t.Helper()
	got := make([]string, 0, len(call.Args))
	for key := range call.Args {
		got = append(got, key)
	}
	slices.Sort(got)
	keys = slices.Sorted(slices.Values(keys))
	if !slices.Equal(got, keys) {
		t.Fatalf("%s argument names = %v, want %v: %#v", call.Tool, got, keys, call.Args)
	}
}

// stringList returns a JSON array of strings, or nil for anything else.
func stringList(value any) []string {
	items, _ := value.([]any)
	var values []string
	for _, item := range items {
		text, _ := item.(string)
		values = append(values, text)
	}
	return values
}

// recipientAddresses returns the addresses of a send payload's recipient
// list field.
func recipientAddresses(payload map[string]any, field string) []string {
	items, _ := payload[field].([]any)
	var addresses []string
	for _, item := range items {
		recipient, _ := item.(map[string]any)
		address, _ := recipient["address"].(string)
		addresses = append(addresses, address)
	}
	return addresses
}

// requireForwardedOriginal fails t unless call carries exactly one
// attachment: original as original.eml of type application/octet-stream,
// since Google refuses message/rfc822, its content in base64.
func requireForwardedOriginal(t *testing.T, call mcpCall, original []byte) {
	t.Helper()
	attachments, _ := call.Args["attachments"].([]any)
	if len(attachments) != 1 {
		t.Fatalf("%s attachments = %#v, want the original alone", call.Tool, call.Args["attachments"])
	}
	attachment, _ := attachments[0].(map[string]any)
	if attachment["filename"] != "original.eml" || attachment["mimeType"] != "application/octet-stream" {
		t.Fatalf("%s attachment = %#v, want original.eml as application/octet-stream", call.Tool, attachment)
	}
	content, _ := attachment["content"].(string)
	decoded, err := base64.StdEncoding.DecodeString(content)
	if err != nil {
		t.Fatalf("%s attachment content is not base64: %v", call.Tool, err)
	}
	if string(decoded) != string(original) {
		t.Fatalf("%s attachment content = %q, want the raw original %q", call.Tool, decoded, original)
	}
}

// requireHTMLBody fails t unless call's htmlBody renders its Markdown body,
// holding fragment.
func requireHTMLBody(t *testing.T, call mcpCall, fragment string) {
	t.Helper()
	if html, _ := call.Args["htmlBody"].(string); !strings.Contains(html, fragment) {
		t.Fatalf("%s htmlBody = %#v, want it to hold %q", call.Tool, call.Args["htmlBody"], fragment)
	}
}

var pacific = func() *time.Location {
	location, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		panic(err)
	}
	return location
}()

// pacificDate is at's date in America/Los_Angeles, the day Google counts
// Gmail MCP requests by.
func pacificDate(at time.Time) string {
	return at.In(pacific).Format("2006-01-02")
}

func TestMCPInbox(t *testing.T) {
	rig := newMCPRig(t)
	inbox := rig.runJSON(t, 0, "inbox", "--json")
	want := map[string]any{"account": "personal", "threads": []any{
		map[string]any{"n": 1.0, "id": "t1", "subject": "Plans", "from": "Alice <alice@example.com>", "date": "2026-12-20T10:00:00Z", "snippet": "Hello from MCP", "unread": true, "labels": []any{"INBOX", "UNREAD"}},
		map[string]any{"n": 2.0, "id": "t2", "subject": "CI passed", "from": "GitHub <notifications@github.com>", "date": "2026-12-18T08:00:00Z", "snippet": "Build green", "unread": false, "labels": []any{"INBOX"}},
	}}
	if !reflect.DeepEqual(inbox, want) {
		t.Fatalf("inbox = %#v, want %#v", inbox, want)
	}
	// --unread and --max become the unread search operator and the page size.
	rig.runJSON(t, 0, "inbox", "--unread", "--max", "7", "--json")
	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"search_threads", mcpReadToken}, mcpStep{"search_threads", mcpReadToken})
	requireArgs(t, calls[0], map[string]any{"query": "in:inbox", "pageSize": 25.0, "view": "THREAD_VIEW_MINIMAL"})
	requireArgs(t, calls[1], map[string]any{"query": "in:inbox is:unread", "pageSize": 7.0, "view": "THREAD_VIEW_MINIMAL"})
}

func TestMCPSearch(t *testing.T) {
	rig := newMCPRig(t)
	search := rig.runJSON(t, 0, "search", "--json", "from:alice", "is:unread")
	threads, _ := search["threads"].([]any)
	if search["account"] != "personal" || len(threads) != 1 || threads[0].(map[string]any)["id"] != "t1" || threads[0].(map[string]any)["subject"] != "Plans" {
		t.Fatalf("search = %#v, want thread t1 alone", search)
	}
	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"search_threads", mcpReadToken})
	requireArgs(t, calls[0], map[string]any{"query": "from:alice is:unread", "pageSize": 25.0, "view": "THREAD_VIEW_MINIMAL"})

	// --filter keeps the listed threads that match: of t1 from Alice and t2
	// from GitHub, only t2.
	filtered := newMCPRigWithConfig(t, mcpConfig+"\n[filters.github]\nfrom = \"notifications@github\\\\.com\"\n")
	search = filtered.runJSON(t, 0, "search", "--filter", "github", "--json", "is:unread")
	threads, _ = search["threads"].([]any)
	if search["filter"] != "github" || len(threads) != 1 || threads[0].(map[string]any)["id"] != "t2" {
		t.Fatalf("filtered search = %#v, want the GitHub thread t2 alone", search)
	}
	calls = filtered.mcp.recorded()
	requireCalls(t, calls, mcpStep{"search_threads", mcpReadToken})
	if query := stringArg(calls[0].Args, "query"); query != "is:unread" {
		t.Fatalf("filtered search query = %q, want is:unread", query)
	}
}

func TestMCPRead(t *testing.T) {
	rig := newMCPRig(t)
	thread := rig.runJSON(t, 0, "read", "t1", "--json")
	messages, _ := thread["messages"].([]any)
	if thread["account"] != "personal" || thread["id"] != "t1" || thread["subject"] != "Plans" || len(messages) != 2 {
		t.Fatalf("read = %#v, want thread t1 with its two messages", thread)
	}
	newest, _ := messages[0].(map[string]any)
	oldest, _ := messages[1].(map[string]any)
	if newest["id"] != "m-t1" || newest["from"] != "Alice <alice@example.com>" || !strings.Contains(newest["markdown"].(string), "Hello from") {
		t.Fatalf("newest message = %#v, want m-t1 from Alice with its body", newest)
	}
	if oldest["id"] != "m-t0" || !strings.Contains(oldest["markdown"].(string), "Earlier note") {
		t.Fatalf("older message = %#v, want m-t0 with its body", oldest)
	}
	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_thread", mcpReadToken})
	requireArgs(t, calls[0], map[string]any{"threadId": "t1", "messageFormat": "MINIMAL"})
	requireArgs(t, calls[1], map[string]any{"threadId": "t1", "messageFormat": "FULL_CONTENT"})
}

func TestMCPOpen(t *testing.T) {
	rig := newMCPRig(t)
	stubs := t.TempDir()
	capture := filepath.Join(t.TempDir(), "opened")
	writeExecutable(t, filepath.Join(stubs, "xdg-open"), "#!/bin/sh\nprintf '%s' \"$1\" > '"+capture+"'\n")
	rig.env["PATH"] = stubs + ":" + scrubbedPath

	code, stdout, stderr := rig.run(t, "open", "t1", "--json")
	if code != 0 {
		t.Fatalf("open exit = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	var opened struct {
		Account   string `json:"account"`
		ThreadID  string `json:"threadId"`
		MessageID string `json:"messageId"`
		File      string `json:"file"`
	}
	if err := json.Unmarshal([]byte(stdout), &opened); err != nil {
		t.Fatalf("decode open JSON: %v: %q", err, stdout)
	}
	if opened.Account != "personal" || opened.ThreadID != "t1" || opened.MessageID != "m-t1" || filepath.Dir(opened.File) != rig.env["TMPDIR"] {
		t.Fatalf("open = %+v, want m-t1 of t1 written under TMPDIR", opened)
	}
	if !strings.Contains(stderr, "handed to opener: "+opened.File+"\n") {
		t.Fatalf("open stderr = %q, want the handoff of %s", stderr, opened.File)
	}
	target, err := os.ReadFile(capture)
	if err != nil || string(target) != opened.File {
		t.Fatalf("xdg-open argument = %q (%v), want %s", target, err, opened.File)
	}
	html, err := os.ReadFile(opened.File)
	if err != nil || !strings.Contains(string(html), "Hello from") || !strings.Contains(string(html), "MCP") {
		t.Fatalf("opened HTML = %q (%v), want m-t1's HTML body", html, err)
	}
	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_thread", mcpReadToken})
	requireArgs(t, calls[1], map[string]any{"threadId": "t1", "messageFormat": "FULL_CONTENT"})
}

// requireLabelWrite runs a label-changing command on thread t1 and requires
// its receipt and its calls: tools in order, every one under the write
// credential the command acquires, resolving t1 with get_thread and ending
// with one label change of t1 by label.
func requireLabelWrite(t *testing.T, args []string, action string, tools []string, label string) {
	t.Helper()
	rig := newMCPRig(t)
	receipt := rig.runJSON(t, 0, append(args, "--json")...)
	if want := map[string]any{"account": "personal", "action": action, "threadIds": []any{"t1"}, "ok": true}; !reflect.DeepEqual(receipt, want) {
		t.Fatalf("receipt = %#v, want %#v", receipt, want)
	}
	calls := rig.mcp.recorded()
	want := make([]mcpStep, len(tools))
	for index, tool := range tools {
		want[index] = mcpStep{tool, mcpWriteToken}
	}
	requireCalls(t, calls, want...)
	requireArgs(t, calls[len(calls)-2], map[string]any{"threadId": "t1", "messageFormat": "MINIMAL"})
	requireArgs(t, calls[len(calls)-1], map[string]any{"threadId": "t1", "labelIds": []any{label}})
}

func TestMCPArchive(t *testing.T) {
	requireLabelWrite(t, []string{"archive", "t1"}, "archive", []string{"get_thread", "unlabel_thread"}, "INBOX")
}

func TestMCPMark(t *testing.T) {
	t.Run("read", func(t *testing.T) {
		requireLabelWrite(t, []string{"mark", "read", "t1"}, "mark", []string{"get_thread", "unlabel_thread"}, "UNREAD")
	})
	t.Run("unread", func(t *testing.T) {
		requireLabelWrite(t, []string{"mark", "unread", "t1"}, "mark", []string{"get_thread", "label_thread"}, "UNREAD")
	})
}

func TestMCPLabel(t *testing.T) {
	t.Run("add", func(t *testing.T) {
		requireLabelWrite(t, []string{"label", "add", "Newsletters", "t1"}, "label", []string{"list_labels", "get_thread", "label_thread"}, "Label_7")
	})
	t.Run("rm", func(t *testing.T) {
		requireLabelWrite(t, []string{"label", "rm", "newsletters", "t1"}, "label", []string{"list_labels", "get_thread", "unlabel_thread"}, "Label_7")
	})
}

func TestMCPDrafts(t *testing.T) {
	rig := newMCPRig(t)
	drafts := rig.runJSON(t, 0, "drafts", "--json")
	want := map[string]any{"account": "personal", "drafts": []any{
		map[string]any{"draft_id": "d1", "thread_id": "t-d1", "to": "bob@example.com", "subject": "Old subject", "updated": "2026-12-21T10:00:00Z"},
		map[string]any{"draft_id": "d-att", "thread_id": "t-d-att", "to": "bob@example.com", "subject": "Report", "updated": "2026-12-01T10:00:00Z"},
	}}
	if !reflect.DeepEqual(drafts, want) {
		t.Fatalf("drafts = %#v, want %#v", drafts, want)
	}
	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"list_drafts", mcpReadToken})
	requireArgs(t, calls[0], map[string]any{"pageSize": 25.0, "view": "DRAFT_VIEW_FULL"})
}

func TestMCPStatus(t *testing.T) {
	rig := newMCPRig(t)
	today := pacificDate(time.Now())
	status := rig.runJSON(t, 0, "status", "--json")
	code, stdout, stderr := rig.run(t, "status", "--text")
	if after := pacificDate(time.Now()); after != today {
		t.Skipf("the Pacific date changed from %s to %s during the row", today, after)
	}
	accounts, _ := status["accounts"].([]any)
	if status["ok"] != true || len(accounts) != 1 {
		t.Fatalf("status = %#v, want one healthy account", status)
	}
	row, _ := accounts[0].(map[string]any)
	read, _ := row["read"].(map[string]any)
	write, _ := row["write"].(map[string]any)
	if row["name"] != "personal" || row["backend"] != "mcp" || read["kind"] != "env" || write["kind"] != "env" || row["error"] != "" {
		t.Fatalf("status row = %#v, want account personal on backend mcp with env credentials", row)
	}
	if addresses := stringList(row["addresses"]); !slices.Equal(addresses, []string{"me@example.com", "alias@example.com"}) {
		t.Fatalf("status addresses = %v, want the configured addresses", addresses)
	}
	if want := map[string]any{"date": today, "count": 0.0}; !reflect.DeepEqual(row["mcp_requests"], want) {
		t.Fatalf("status mcp_requests = %#v, want %#v", row["mcp_requests"], want)
	}

	if code != 0 {
		t.Fatalf("status --text exit = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for _, line := range []string{"account: personal (default)\n", "  backend: mcp\n", "  addresses: me@example.com, alias@example.com\n", "  mcp_requests: 0 on " + today + " (Pacific)\n"} {
		if !strings.Contains(stdout, line) {
			t.Fatalf("status --text = %q, want line %q", stdout, line)
		}
	}
	if strings.Contains(stdout, "profile:") {
		t.Fatalf("status --text = %q shows a Gmail profile for an MCP account", stdout)
	}
	requireCalls(t, rig.mcp.recorded())
}

func TestMCPSendDryRun(t *testing.T) {
	t.Run("compose", func(t *testing.T) {
		rig := newMCPRig(t)
		preview := rig.runJSON(t, 0, "send", "--to", "me@example.com", "--subject", "HOME-486 dry run", "--body", "test", "--json")
		if preview["mode"] != "compose" || preview["subject"] != "HOME-486 dry run" || preview["sendable"] != true || preview["sent"] != nil {
			t.Fatalf("compose preview = %#v, want a sendable, unsent compose", preview)
		}
		if to := recipientAddresses(preview, "to"); !slices.Equal(to, []string{"me@example.com"}) {
			t.Fatalf("compose preview to = %v", to)
		}
		requireCalls(t, rig.mcp.recorded())
	})
	t.Run("reply", func(t *testing.T) {
		rig := newMCPRig(t)
		preview := rig.runJSON(t, 0, "send", "--reply", "t1", "--body", "hi", "--json")
		if preview["mode"] != "reply" || preview["message"] != "m-t1" || preview["sendable"] != true || preview["sent"] != nil {
			t.Fatalf("reply preview = %#v, want a sendable, unsent reply to m-t1", preview)
		}
		requireCalls(t, rig.mcp.recorded(), mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken})
	})
}

func TestMCPAttachmentRefused(t *testing.T) {
	rig := newMCPRig(t)
	output := filepath.Join(t.TempDir(), "saved.bin")
	const message = `attachment is not available on backend "mcp": Google's Gmail MCP server has no attachment download tool`
	failure := rig.requireRefusal(t, []string{"attachment", "-o", output, "--json", "m-t1", "0"}, "unsupported_on_mcp")
	if failure["message"] != message || failure["account"] != "personal" {
		t.Fatalf("attachment refusal = %#v, want %q", failure, message)
	}
	code, stdout, stderr := rig.run(t, "attachment", "-o", output, "--text", "m-t1", "0")
	if code != 1 || stderr != "mailbox: "+message+"\n" {
		t.Fatalf("attachment --text = %d, stdout %q, stderr %q; want the refusal", code, stdout, stderr)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("refused attachment wrote %s: %v", output, err)
	}
	requireCalls(t, rig.mcp.recorded())
}

func TestMCPTrashRefused(t *testing.T) {
	rig := newMCPRig(t)
	const message = `trash is not available on backend "mcp": Google's trash_thread tool asks a person to approve every call`
	failure := rig.requireRefusal(t, []string{"trash", "t1", "--json"}, "unsupported_on_mcp")
	if failure["message"] != message || failure["account"] != "personal" {
		t.Fatalf("trash refusal = %#v, want %q", failure, message)
	}
	code, stdout, stderr := rig.run(t, "trash", "t1", "--text")
	if code != 1 || stderr != "mailbox: "+message+"\n" {
		t.Fatalf("trash --text = %d, stdout %q, stderr %q; want the refusal", code, stdout, stderr)
	}
	requireCalls(t, rig.mcp.recorded())
}

// requireNoApprovalAnswer fails t if any call answered an approval request.
func requireNoApprovalAnswer(t *testing.T, calls []mcpCall) {
	t.Helper()
	for _, call := range calls {
		for _, field := range []string{"inputResponses", "requestState"} {
			if _, ok := call.Params[field]; ok {
				t.Fatalf("%s call carries %s: mailbox answered Google's approval request: %#v", call.Tool, field, call.Params)
			}
		}
	}
}

func TestMCPInputRequired(t *testing.T) {
	const approval = "Google asked for a person's approval"
	t.Run("label write", func(t *testing.T) {
		rig := newMCPRig(t)
		rig.mcp.requireApproval("unlabel_thread")
		code, stdout, stderr := rig.run(t, "archive", "t1", "--text")
		if code != 1 || !strings.Contains(stderr, "unlabel_thread") || !strings.Contains(stderr, approval) {
			t.Fatalf("archive = %d, stdout %q, stderr %q; want the tool and Google's approval request named", code, stdout, stderr)
		}
		calls := rig.mcp.recorded()
		requireCalls(t, calls, mcpStep{"get_thread", mcpWriteToken}, mcpStep{"unlabel_thread", mcpWriteToken})
		requireNoApprovalAnswer(t, calls)
	})
	t.Run("send", func(t *testing.T) {
		rig := newMCPRig(t)
		rig.mcp.requireApproval("send_message")
		code, stdout, stderr := rig.run(t, "send", "--to", "ann@example.com", "--subject", "s", "--body", "b", "--send", "--text")
		if code != 1 || !strings.Contains(stderr, "send_message") || !strings.Contains(stderr, approval) {
			t.Fatalf("send = %d, stdout %q, stderr %q; want the tool and Google's approval request named", code, stdout, stderr)
		}
		calls := rig.mcp.recorded()
		requireCalls(t, calls, mcpStep{"send_message", mcpSendToken})
		requireNoApprovalAnswer(t, calls)
	})
}

func TestMCPEventStream(t *testing.T) {
	rig := newMCPRig(t)
	rig.mcp.answerWithEventStream()
	inbox := rig.runJSON(t, 0, "inbox", "--json")
	threads, _ := inbox["threads"].([]any)
	if len(threads) != 2 || threads[0].(map[string]any)["id"] != "t1" || threads[1].(map[string]any)["id"] != "t2" {
		t.Fatalf("inbox = %#v, want t1 and t2 from the event stream", inbox)
	}
	thread := rig.runJSON(t, 0, "read", "t1", "--json")
	messages, _ := thread["messages"].([]any)
	if thread["subject"] != "Plans" || len(messages) != 2 || !strings.Contains(messages[0].(map[string]any)["markdown"].(string), "Hello from") {
		t.Fatalf("read = %#v, want t1 from the event stream", thread)
	}
	receipt := rig.runJSON(t, 0, "archive", "t1", "--json")
	if receipt["ok"] != true {
		t.Fatalf("archive = %#v, want ok", receipt)
	}
	requireCalls(t, rig.mcp.recorded(),
		mcpStep{"search_threads", mcpReadToken},
		mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_thread", mcpReadToken},
		mcpStep{"get_thread", mcpWriteToken}, mcpStep{"unlabel_thread", mcpWriteToken})
}

// TestMCPFakeRefusesMissingMcpHeaders proves the fake refuses a tools/call as
// Google's MCP servers do when its Mcp-Method or Mcp-Name header is missing or
// wrong, so each other row that succeeds shows mailbox sends both headers.
func TestMCPFakeRefusesMissingMcpHeaders(t *testing.T) {
	fake := newFakeMCP(t)
	const body = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"list_labels","arguments":{}}}`
	post := func(t *testing.T, headers map[string]string) (int, mcpResponse) {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, fake.server.URL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response, err := fake.server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var answer mcpResponse
		if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
			t.Fatalf("HTTP %d answer is not JSON: %v", response.StatusCode, err)
		}
		return response.StatusCode, answer
	}
	for name, test := range map[string]struct {
		headers map[string]string
		message string
	}{
		"no headers":       {nil, "Header missing"},
		"no Mcp-Method":    {map[string]string{"Mcp-Name": "list_labels"}, "Header missing"},
		"no Mcp-Name":      {map[string]string{"Mcp-Method": "tools/call"}, "Header missing"},
		"wrong Mcp-Name":   {map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "get_thread"}, "Header mismatch"},
		"wrong Mcp-Method": {map[string]string{"Mcp-Method": "tools/list", "Mcp-Name": "list_labels"}, "Header mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			status, answer := post(t, test.headers)
			want := map[string]any{"code": -32020.0, "message": test.message}
			if status != http.StatusBadRequest || answer.JSONRPC != "2.0" || string(answer.ID) != "7" || answer.Result != nil || !reflect.DeepEqual(answer.Error, want) {
				t.Fatalf("answer = HTTP %d %#v, want HTTP 400 with JSON-RPC error %#v", status, answer, want)
			}
		})
	}
	t.Run("both headers", func(t *testing.T) {
		status, answer := post(t, map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "list_labels"})
		output, _ := answer.Result["structuredContent"].(map[string]any)
		if labels, _ := output["labels"].([]any); status != http.StatusOK || answer.Error != nil || len(labels) != 3 {
			t.Fatalf("answer = HTTP %d %#v, want HTTP 200 with list_labels' three labels", status, answer)
		}
	})
	if calls := fake.toolNames(); len(calls) != 6 {
		t.Fatalf("recorded calls = %v, want all six POSTs recorded", calls)
	}
}

func TestMCPSelfAddressesFromConfig(t *testing.T) {
	rig := newMCPSendRig(t)
	preview := rig.runJSON(t, 0, "send", "--reply", "t-self", "--body", "Following up", "--json")
	if preview["message"] != "m-self" {
		t.Fatalf("preview = %#v, want a reply to m-self", preview)
	}
	to, _ := preview["to"].([]any)
	if len(to) != 1 || to[0].(map[string]any)["address"] != "dana@example.com" || to[0].(map[string]any)["provenance"] != "To" {
		t.Fatalf("preview to = %#v, want the original To promoted: dana@example.com", preview["to"])
	}
	if cc := recipientAddresses(preview, "cc"); !slices.Equal(cc, []string{"erin@example.com"}) {
		t.Fatalf("preview cc = %v, want erin@example.com, without the account's addresses", cc)
	}

	rig.runJSON(t, 0, "send", "--reply", "t-self", "--message", "m-self", "--body", "Following up", "--send", "--json")
	calls := rig.mcp.recorded()
	requireCalls(t, calls,
		mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken},
		mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken}, mcpStep{"send_message", mcpSendToken})
	reply := calls[len(calls)-1]
	requireArgKeys(t, reply, "replyThreadId", "to", "cc", "subject", "body", "htmlBody")
	if reply.Args["replyThreadId"] != "t-self" || reply.Args["subject"] != "Re: Kickoff" ||
		!slices.Equal(stringList(reply.Args["to"]), []string{"dana@example.com"}) || !slices.Equal(stringList(reply.Args["cc"]), []string{"erin@example.com"}) {
		t.Fatalf("send_message arguments = %#v, want a reply in t-self to dana@example.com, copying erin@example.com", reply.Args)
	}
}

func TestMCPMissingAddresses(t *testing.T) {
	for name, addresses := range map[string]string{"missing": "", "empty": "addresses = []\n"} {
		t.Run(name, func(t *testing.T) {
			rig := newMCPRigWithConfig(t, "[accounts.personal]\nbackend = \"mcp\"\n"+addresses+"read_credential_env = \"MCP_E2E_READ\"\n")
			code, stdout, stderr := rig.run(t, "inbox", "--json")
			if code == 0 || !strings.Contains(stderr, "accounts.personal.addresses") {
				t.Fatalf("inbox = %d, stdout %q, stderr %q; want a config error naming accounts.personal.addresses", code, stdout, stderr)
			}
			requireCalls(t, rig.mcp.recorded())
		})
	}
}

func TestMCPRequestCount(t *testing.T) {
	rig := newMCPRig(t)
	day := pacificDate(time.Now())
	parsed, err := time.ParseInLocation("2006-01-02", day, pacific)
	if err != nil {
		t.Fatal(err)
	}
	// The day before holds 20 already: status --date reads it back.
	yesterday := parsed.AddDate(0, 0, -1).Format("2006-01-02")
	path := filepath.Join(rig.state, "mcp-usage.json")
	if err := os.WriteFile(path, []byte(`{"personal":{"`+yesterday+`":20}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"inbox", "--json"},
		{"search", "--json", "from:alice", "is:unread"},
		{"drafts", "--json"},
		{"read", "t1", "--json"},
		{"archive", "t1", "--json"},
		{"label", "add", "Newsletters", "t1", "--json"},
	} {
		rig.runJSON(t, 0, args...)
	}
	calls := rig.mcp.recorded()
	cost := 0
	for _, call := range calls {
		switch call.Tool {
		case "search_threads", "list_drafts":
			cost += 10
		default:
			cost++
		}
	}
	// 10 each for inbox, search and drafts; read gets the thread twice;
	// archive gets it and unlabels it; label add lists labels, gets the
	// thread and labels it.
	if cost != 37 {
		t.Fatalf("calls %v cost %d, want 37", rig.mcp.toolNames(), cost)
	}

	status := rig.runJSON(t, 0, "status", "--json")
	if today := pacificDate(time.Now()); today != day {
		t.Skipf("the Pacific date changed from %s to %s during the row", day, today)
	}
	row, _ := status["accounts"].([]any)[0].(map[string]any)
	if want := map[string]any{"date": day, "count": 37.0}; !reflect.DeepEqual(row["mcp_requests"], want) {
		t.Fatalf("status mcp_requests = %#v, want %#v", row["mcp_requests"], want)
	}
	code, stdout, stderr := rig.run(t, "status", "--text")
	if line := "  mcp_requests: 37 on " + day + " (Pacific)\n"; code != 0 || !strings.Contains(stdout, line) {
		t.Fatalf("status --text = %d, stdout %q, stderr %q; want line %q", code, stdout, stderr, line)
	}
	status = rig.runJSON(t, 0, "status", "--date", yesterday, "--json")
	row, _ = status["accounts"].([]any)[0].(map[string]any)
	if want := map[string]any{"date": yesterday, "count": 20.0}; !reflect.DeepEqual(row["mcp_requests"], want) {
		t.Fatalf("status --date %s mcp_requests = %#v, want %#v", yesterday, row["mcp_requests"], want)
	}
	code, stdout, stderr = rig.run(t, "status", "--date", yesterday, "--text")
	if line := "  mcp_requests: 20 on " + yesterday + " (Pacific)\n"; code != 0 || !strings.Contains(stdout, line) {
		t.Fatalf("status --date %s --text = %d, stdout %q, stderr %q; want line %q", yesterday, code, stdout, stderr, line)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("usage file %s = %v (%v), want mode 0600", path, info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var counts map[string]map[string]int
	if err := json.Unmarshal(data, &counts); err != nil || !reflect.DeepEqual(counts, map[string]map[string]int{"personal": {day: 37, yesterday: 20}}) {
		t.Fatalf("usage file = %s (%v), want personal's 37 on %s and 20 on %s", data, err, day, yesterday)
	}
	if len(rig.mcp.recorded()) != len(calls) {
		t.Fatalf("status made MCP calls: %v", rig.mcp.toolNames()[len(calls):])
	}
}

func TestMCPReplySendsPinnedMessageAndPreviewedRecipients(t *testing.T) {
	rig := newMCPSendRig(t)
	args := []string{"send", "--reply", "t1", "--bcc", "audit@example.com", "--body", "Thanks **all**"}
	preview := rig.runJSON(t, 0, append(args, "--json")...)
	pinned, _ := preview["message"].(string)
	if pinned != "m-t1" {
		t.Fatalf("preview message = %#v, want the newest message m-t1", preview["message"])
	}
	previewed := map[string][]string{}
	for field, want := range map[string][]string{"to": {"alice@example.com"}, "cc": {"bob@example.com", "carol@example.com"}, "bcc": {"audit@example.com"}} {
		previewed[field] = recipientAddresses(preview, field)
		if !slices.Equal(previewed[field], want) {
			t.Fatalf("preview %s = %v, want %v", field, previewed[field], want)
		}
	}
	// send_message sets no In-Reply-To or References, so neither the preview
	// nor the send output shows them, and both say recipients get none.
	_, hasInReplyTo := preview["inReplyTo"]
	_, hasReferences := preview["references"]
	if warning, _ := preview["warning"].(string); hasInReplyTo || hasReferences || !strings.HasPrefix(warning, mcpReplyHeadersWarning) {
		t.Fatalf("preview = %#v, want no threading headers and a warning of their absence", preview)
	}
	code, stdout, stderr := rig.run(t, append(args, "--text")...)
	if code != 0 || strings.Contains(stdout, "in-reply-to:") || strings.Contains(stdout, "references:") || !strings.Contains(stdout, "\nwarning: "+mcpReplyHeadersWarning) {
		t.Fatalf("text preview = %d, stdout %q, stderr %q; want no threading header lines and the warning line", code, stdout, stderr)
	}
	if len(rig.mcp.toolCalls("send_message")) != 0 {
		t.Fatal("the dry run sent the reply")
	}
	dryRuns := len(rig.mcp.recorded())

	sent := rig.runJSON(t, 0, "send", "--reply", "t1", "--message", pinned, "--bcc", "audit@example.com", "--body", "Thanks **all**", "--send", "--json")
	if want := map[string]any{"id": "s-mcp-1", "threadId": "t1"}; !reflect.DeepEqual(sent["sent"], want) {
		t.Fatalf("sent = %#v, want %#v", sent["sent"], want)
	}
	if _, hasInReplyTo := sent["inReplyTo"]; hasInReplyTo || !strings.HasPrefix(fmt.Sprint(sent["warning"]), mcpReplyHeadersWarning) {
		t.Fatalf("send output = %#v, want no threading headers and a warning of their absence", sent)
	}
	calls := rig.mcp.recorded()[dryRuns:]
	requireCalls(t, calls, mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken}, mcpStep{"send_message", mcpSendToken})
	requireCalls(t, rig.mcp.recorded()[:dryRuns],
		mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken},
		mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken})
	for _, read := range rig.mcp.toolCalls("get_message") {
		requireArgs(t, read, map[string]any{"messageId": "m-t1", "messageFormat": "RAW"})
	}
	// The reply names the pinned message's thread, not the message: Google
	// refuses replyToMessageId and the reply tool under gmail.send.
	reply := calls[len(calls)-1]
	requireArgKeys(t, reply, "replyThreadId", "to", "cc", "bcc", "subject", "body", "htmlBody")
	if reply.Args["replyThreadId"] != "t1" || reply.Args["subject"] != "Re: Plans" || reply.Args["body"] != "Thanks **all**" {
		t.Fatalf("send_message arguments = %#v, want a reply in t1 with the previewed subject and the body", reply.Args)
	}
	for field, want := range previewed {
		if got := stringList(reply.Args[field]); !slices.Equal(got, want) {
			t.Fatalf("send_message %s = %v, want the previewed %v", field, got, want)
		}
	}
	requireHTMLBody(t, reply, "<strong>all</strong>")
}

func TestMCPReplyR6RefusesRawReplyTo(t *testing.T) {
	rig := newMCPSendRig(t)
	for _, extra := range [][]string{nil, {"--send"}} {
		args := append([]string{"send", "--reply", "t-list", "--message", "m-list", "--body", "x", "--json"}, extra...)
		failure := rig.requireRefusal(t, args, "needs_explicit_recipient", "R6")
		if failure["rule"] != "R6" || !slices.Equal(recipientAddresses(failure, "replyTo"), []string{"list@example.com"}) || !slices.Equal(recipientAddresses(failure, "from"), []string{"alice@example.com"}) {
			t.Fatalf("%v refusal = %#v, want R6 naming Reply-To list@example.com and From alice@example.com", extra, failure)
		}
	}
	requireCalls(t, rig.mcp.recorded(),
		mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken},
		mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken})
}

func TestMCPReplyRawRefusedNeedsTo(t *testing.T) {
	rig := newMCPSendRig(t)
	rig.mcp.refuseRawForms()
	for _, extra := range [][]string{nil, {"--send"}} {
		args := append([]string{"send", "--reply", "t1", "--message", "m-t1", "--body", "x", "--json"}, extra...)
		rig.requireRefusal(t, args, "raw_unavailable", "no raw form of message m-t1", "R6", "--to")
	}
	if len(rig.mcp.toolCalls("send_message")) != 0 {
		t.Fatal("a refused reply was sent")
	}

	// Naming --to, the same reply goes on, read without its raw form.
	sent := rig.runJSON(t, 0, "send", "--reply", "t1", "--message", "m-t1", "--to", "dana@example.com", "--body", "x", "--send", "--json")
	if sent["sent"] == nil {
		t.Fatalf("reply naming --to = %#v, want it sent", sent)
	}
	replies := rig.mcp.toolCalls("send_message")
	if len(replies) != 1 || replies[0].Args["replyThreadId"] != "t1" || !slices.Equal(stringList(replies[0].Args["to"]), []string{"dana@example.com"}) {
		t.Fatalf("send_message calls = %#v, want a reply in t1 to the named dana@example.com", replies)
	}
	var formats []string
	for _, read := range rig.mcp.toolCalls("get_message") {
		formats = append(formats, stringArg(read.Args, "messageFormat"))
	}
	if want := []string{"RAW", "RAW", "RAW", "FULL_CONTENT"}; !slices.Equal(formats, want) {
		t.Fatalf("get_message formats = %v, want %v", formats, want)
	}
}

func TestMCPReplyEmptyToRefused(t *testing.T) {
	rig := newMCPSendRig(t)
	for _, extra := range [][]string{nil, {"--send"}, {"--save-draft"}} {
		args := append([]string{"send", "--reply", "t1", "--message", "m-t1", "--cc", "carol@example.com", "--body", "x", "--json"}, extra...)
		rig.requireRefusal(t, args, "needs_to_recipient", "resolves no To recipient", "--to")
	}
	for _, call := range rig.mcp.recorded() {
		read := call.Tool == "get_thread" || call.Tool == "get_message"
		if !read || call.Bearer != "Bearer "+mcpReadToken {
			t.Fatalf("refused replies made call %s with %q, want only reads", call.Tool, call.Bearer)
		}
	}
}

func TestMCPForwardSendsRawOriginal(t *testing.T) {
	rig := newMCPSendRig(t)
	sent := rig.runJSON(t, 0, "send", "--forward", "t1", "--message", "m-t1", "--to", "dest@example.com", "--body", "FYI", "--send", "--json")
	original := rig.mcp.raw("m-t1")
	disclosure := "attaches the complete original (" + strconv.Itoa(len(original)) + " bytes)"
	forward, _ := sent["forward"].(map[string]any)
	if text, _ := forward["disclosure"].(string); forward["originalBytes"] != float64(len(original)) || !strings.HasPrefix(text, disclosure) || sent["sent"] == nil {
		t.Fatalf("forward = %#v, want it sent with the %d-byte original disclosed", sent, len(original))
	}
	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken}, mcpStep{"send_message", mcpSendToken})
	requireArgs(t, calls[1], map[string]any{"messageId": "m-t1", "messageFormat": "RAW"})
	send := calls[2]
	requireArgKeys(t, send, "to", "subject", "body", "htmlBody", "attachments")
	if !slices.Equal(stringList(send.Args["to"]), []string{"dest@example.com"}) || send.Args["subject"] != "Fwd: Plans" || send.Args["body"] != "FYI" {
		t.Fatalf("send_message arguments = %#v, want the forward to dest@example.com", send.Args)
	}
	requireHTMLBody(t, send, "FYI")
	requireForwardedOriginal(t, send, original)

	code, stdout, stderr := rig.run(t, "send", "--forward", "t1", "--message", "m-t1", "--to", "dest@example.com", "--body", "FYI", "--text")
	if code != 0 || !strings.Contains(stdout, "\n"+disclosure) {
		t.Fatalf("text preview = %d, stdout %q, stderr %q; want the forward disclosure line", code, stdout, stderr)
	}
}

func TestMCPForwardRawRefused(t *testing.T) {
	for name, extra := range map[string][]string{"dry run": nil, "send": {"--send"}, "save draft": {"--save-draft"}} {
		t.Run(name, func(t *testing.T) {
			rig := newMCPSendRig(t)
			rig.mcp.refuseRawForms()
			args := append([]string{"send", "--forward", "t1", "--message", "m-t1", "--to", "dest@example.com", "--body", "FYI", "--json"}, extra...)
			rig.requireRefusal(t, args, "raw_unavailable", "no raw form of message m-t1", "cannot attach the original")
			requireCalls(t, rig.mcp.recorded(), mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken})
		})
	}
}

func TestMCPReplyDraftThroughCreateDraft(t *testing.T) {
	rig := newMCPSendRig(t)
	saved := rig.runJSON(t, 0, "send", "--reply", "t1", "--message", "m-t1", "--body", "Draft reply", "--save-draft", "--json")
	// create_draft sets no In-Reply-To or References either: the output shows
	// none and names their absence after Google's quote.
	const quote = "Google appends the quoted original to this reply draft's body"
	_, hasInReplyTo := saved["inReplyTo"]
	_, hasReferences := saved["references"]
	if warning, _ := saved["warning"].(string); saved["draft_id"] != "d-mcp-1" || hasInReplyTo || hasReferences || !strings.HasPrefix(warning, quote+"; "+mcpReplyHeadersWarning) {
		t.Fatalf("saved = %#v, want draft d-mcp-1, no threading headers, and Google's quote and their absence named", saved)
	}
	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken}, mcpStep{"create_draft", mcpWriteToken})
	create := calls[2]
	requireArgKeys(t, create, "replyToMessageId", "to", "cc", "subject", "body", "htmlBody")
	if create.Args["replyToMessageId"] != "m-t1" || create.Args["subject"] != "Re: Plans" || create.Args["body"] != "Draft reply" ||
		!slices.Equal(stringList(create.Args["to"]), []string{"alice@example.com"}) ||
		!slices.Equal(stringList(create.Args["cc"]), []string{"bob@example.com", "carol@example.com"}) {
		t.Fatalf("create_draft arguments = %#v, want a reply draft of m-t1", create.Args)
	}
	requireHTMLBody(t, create, "Draft reply")

	code, stdout, stderr := rig.run(t, "send", "--reply", "t1", "--message", "m-t1", "--body", "Draft reply", "--save-draft", "--text")
	if code != 0 || strings.Contains(stdout, "in-reply-to:") || strings.Contains(stdout, "references:") || !strings.Contains(stdout, "\ndraft: d-mcp-2\nwarning: "+quote+"; "+mcpReplyHeadersWarning) {
		t.Fatalf("text = %d, stdout %q, stderr %q; want the draft line, no threading header lines and both warnings", code, stdout, stderr)
	}
}

func TestMCPForwardDraftCarriesRawOriginal(t *testing.T) {
	rig := newMCPSendRig(t)
	saved := rig.runJSON(t, 0, "send", "--forward", "t1", "--message", "m-t1", "--to", "dest@example.com", "--body", "FYI", "--save-draft", "--json")
	if saved["draft_id"] != "d-mcp-1" || saved["warning"] != nil {
		t.Fatalf("saved = %#v, want draft d-mcp-1 without a warning", saved)
	}
	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"get_thread", mcpReadToken}, mcpStep{"get_message", mcpReadToken}, mcpStep{"create_draft", mcpWriteToken})
	create := calls[2]
	// No replyToMessageId and no thread: the forward draft starts its own.
	requireArgKeys(t, create, "to", "subject", "body", "htmlBody", "attachments")
	if !slices.Equal(stringList(create.Args["to"]), []string{"dest@example.com"}) || create.Args["subject"] != "Fwd: Plans" || create.Args["body"] != "FYI" {
		t.Fatalf("create_draft arguments = %#v, want the forward to dest@example.com", create.Args)
	}
	requireHTMLBody(t, create, "FYI")
	requireForwardedOriginal(t, create, rig.mcp.raw("m-t1"))
}

// TestMCPComposeAttachesEmlAsOctetStreamUnderGoogleRules: Google refuses an
// attachment of a composite type, so an attached .eml file (message/rfc822)
// goes as application/octet-stream, keeping its filename, and the preview and
// outputs show that type. The compose goes to send_message and create_draft
// with exactly the previewed recipients, subject, body and attachments.
func TestMCPComposeAttachesEmlAsOctetStreamUnderGoogleRules(t *testing.T) {
	if detected := mime.TypeByExtension(".eml"); !strings.HasPrefix(detected, "message/") {
		t.Skipf("this system's MIME tables type .eml as %q, not message/rfc822, so mailbox attaches no composite type", detected)
	}
	rig := newMCPSendRig(t)
	dir := t.TempDir()
	files := map[string][]byte{
		"notes.txt": []byte("attached notes"),
		"note.eml":  []byte("From: Bob <bob@example.com>\r\nSubject: Note\r\n\r\nSee you\r\n"),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{
		"send", "--to", "Ann <ann@example.com>", "--cc", "cc@example.com", "--bcc", "bcc@example.com",
		"--subject", "Note", "--body", "Hello **there**",
		"--attach", filepath.Join(dir, "notes.txt"), "--attach", filepath.Join(dir, "note.eml"),
	}
	// attachmentTypes returns "filename mime_type" of each attachment of a
	// send payload.
	attachmentTypes := func(payload map[string]any) []string {
		items, _ := payload["attachments"].([]any)
		var types []string
		for _, item := range items {
			attachment, _ := item.(map[string]any)
			types = append(types, fmt.Sprint(attachment["filename"], " ", attachment["mime_type"]))
		}
		return types
	}

	preview := rig.runJSON(t, 0, append(args, "--json")...)
	types := attachmentTypes(preview)
	if len(types) != 2 || !strings.HasPrefix(types[0], "notes.txt text/plain") || types[1] != "note.eml application/octet-stream" {
		t.Fatalf("preview attachments = %q, want notes.txt as text/plain and note.eml as application/octet-stream", types)
	}
	textType := strings.TrimPrefix(types[0], "notes.txt ")
	code, stdout, stderr := rig.run(t, append(args, "--text")...)
	if line := fmt.Sprintf("attachment: note.eml (%d bytes, application/octet-stream)", len(files["note.eml"])); code != 0 || !strings.Contains(stdout, line) {
		t.Fatalf("text preview = %d, stdout %q, stderr %q; want line %q", code, stdout, stderr, line)
	}
	if calls := rig.mcp.recorded(); len(calls) != 0 {
		t.Fatalf("the dry runs made MCP calls %v", rig.mcp.toolNames())
	}

	sent := rig.runJSON(t, 0, append(args, "--send", "--json")...)
	if got := attachmentTypes(sent); sent["sent"] == nil || !slices.Equal(got, types) {
		t.Fatalf("send output = %#v, want it sent with attachments %q", sent, types)
	}
	saved := rig.runJSON(t, 0, append(args, "--save-draft", "--json")...)
	if got := attachmentTypes(saved); saved["draft_id"] == nil || saved["warning"] != nil || !slices.Equal(got, types) {
		t.Fatalf("--save-draft output = %#v, want a draft with attachments %q and no warning", saved, types)
	}

	calls := rig.mcp.recorded()
	requireCalls(t, calls, mcpStep{"send_message", mcpSendToken}, mcpStep{"create_draft", mcpWriteToken})
	encoded := func(name, mimeType string) map[string]any {
		return map[string]any{"filename": name, "mimeType": mimeType, "content": base64.StdEncoding.EncodeToString(files[name])}
	}
	wantAttachments := []any{encoded("notes.txt", textType), encoded("note.eml", "application/octet-stream")}
	for _, call := range calls {
		requireArgKeys(t, call, "to", "cc", "bcc", "subject", "body", "htmlBody", "attachments")
		if !slices.Equal(stringList(call.Args["to"]), []string{"ann@example.com"}) || !slices.Equal(stringList(call.Args["cc"]), []string{"cc@example.com"}) ||
			!slices.Equal(stringList(call.Args["bcc"]), []string{"bcc@example.com"}) || call.Args["subject"] != "Note" || call.Args["body"] != "Hello **there**" {
			t.Fatalf("%s arguments = %#v, want the previewed compose with plain addresses", call.Tool, call.Args)
		}
		requireHTMLBody(t, call, "<strong>there</strong>")
		if !reflect.DeepEqual(call.Args["attachments"], wantAttachments) {
			t.Fatalf("%s attachments = %#v, want %#v", call.Tool, call.Args["attachments"], wantAttachments)
		}
	}
}

// TestMCPDraftPreviewWarnsOfUnreadParts previews a draft Google gives no raw
// form of, with and without an override: each preview warns of the parts it
// does not show, and reads only.
func TestMCPDraftPreviewWarnsOfUnreadParts(t *testing.T) {
	rig := newMCPSendRig(t)
	for subject, overrides := range map[string][]string{"Report": nil, "New": {"--subject", "New"}} {
		preview := rig.runJSON(t, 0, append([]string{"send", "--draft", "d-att", "--json"}, overrides...)...)
		if warning, _ := preview["warning"].(string); preview["message"] != "m-d-att" || preview["subject"] != subject || !strings.Contains(warning, "may hold attachments") {
			t.Fatalf("preview %v = %#v, want m-d-att, subject %q, and a warning of parts the preview does not show", overrides, preview, subject)
		}
	}
	calls := rig.mcp.recorded()
	requireCalls(t, calls,
		mcpStep{"get_draft", mcpReadToken}, mcpStep{"get_draft", mcpReadToken},
		mcpStep{"get_draft", mcpReadToken}, mcpStep{"get_draft", mcpReadToken})
	for index, call := range calls {
		format := "RAW"
		if index%2 == 1 {
			format = "FULL_CONTENT"
		}
		requireArgs(t, call, map[string]any{"draftId": "d-att", "messageFormat": format})
	}
}

// TestMCPDraftSendRefused: Google sends a draft by its id only under
// gmail.compose or gmail.modify, and the send credential holds gmail.send, so
// mailbox refuses a draft send before it acquires the write or send
// credential or calls any tool. The dry run still previews the draft.
func TestMCPDraftSendRefused(t *testing.T) {
	rig := newMCPSendRig(t)
	preview := rig.runJSON(t, 0, "send", "--draft", "d1", "--subject", "New subject", "--json")
	if preview["message"] != "m-d1" || preview["subject"] != "New subject" || preview["warning"] != nil {
		t.Fatalf("preview = %#v, want m-d1 with the new subject", preview)
	}
	// The preview with an override reads the draft and writes nothing.
	requireCalls(t, rig.mcp.recorded(), mcpStep{"get_draft", mcpReadToken})
	dryRun := len(rig.mcp.recorded())

	// Without the write and send credentials, acquiring either would end the
	// command with another error, so the refusal shows neither was acquired.
	delete(rig.env, "MCP_E2E_WRITE")
	delete(rig.env, "MCP_E2E_SEND")
	const message = `send --draft --send is not available on backend "mcp": Google sends a draft by its id only with the gmail.compose or gmail.modify scope, ` +
		`and the send credential holds gmail.send; send the message with a fresh 'mailbox send' instead`
	for _, args := range [][]string{
		{"send", "--draft", "d1", "--send", "--message", "m-d1", "--json"},
		{"send", "--draft", "d1", "--subject", "New subject", "--send", "--message", "m-d1", "--json"},
		{"send", "--draft", "d-att", "--to", "carol@example.com", "--send", "--message", "m-d-att", "--json"},
	} {
		failure := rig.requireRefusal(t, args, "draft_send_needs_compose_scope")
		if failure["message"] != message || failure["account"] != "personal" {
			t.Fatalf("mailbox %q refusal = %#v, want %q", args, failure, message)
		}
	}
	code, stdout, stderr := rig.run(t, "send", "--draft", "d1", "--send", "--message", "m-d1", "--text")
	if code != 1 || stderr != "mailbox: "+message+"\n" {
		t.Fatalf("draft send --text = %d, stdout %q, stderr %q; want the refusal", code, stdout, stderr)
	}
	if calls := rig.mcp.recorded()[dryRun:]; len(calls) != 0 {
		t.Fatalf("refused draft sends made MCP calls %v, want none", rig.mcp.toolNames()[dryRun:])
	}
}
