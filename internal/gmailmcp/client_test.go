package gmailmcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/sjawhar/mailbox/internal/gmail"
)

func TestListThreadsBuildsQueryAndPagesToMax(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		size := argNumber(call, "pageSize")
		page := argString(call, "pageToken")
		start := 0
		if page != "" {
			fmt.Sscanf(page, "page-%d", &start)
		}
		threads := make([]any, size)
		for index := range threads {
			threads[index] = minimalThread(fmt.Sprintf("t%d", start+index), "INBOX", "UNREAD")
		}
		writeResult(t, w, call, map[string]any{"threads": threads, "nextPageToken": fmt.Sprintf("page-%d", start+size)})
	})
	client := newTestClient(t, server)

	listed, err := client.ListThreads(context.Background(), gmail.ListOptions{LabelIDs: []string{"INBOX", "UNREAD"}, MaxResults: 120})
	if err != nil {
		t.Fatal(err)
	}
	calls := server.recorded()
	var sizes []int
	var tokens []string
	for _, call := range calls {
		if call.Name != "search_threads" || argString(call, "query") != "in:inbox is:unread" || argString(call, "view") != "THREAD_VIEW_MINIMAL" {
			t.Fatalf("call = %s %#v, want search_threads of the inbox unread query in the minimal view", call.Name, call.Arguments)
		}
		sizes = append(sizes, argNumber(call, "pageSize"))
		tokens = append(tokens, argString(call, "pageToken"))
	}
	if !reflect.DeepEqual(sizes, []int{50, 50, 20}) || !reflect.DeepEqual(tokens, []string{"", "page-50", "page-100"}) {
		t.Fatalf("page sizes = %v, tokens = %v; want 50, 50, 20 following each nextPageToken", sizes, tokens)
	}
	if len(listed.Threads) != 120 || listed.Threads[119].ID != "t119" || listed.NextPageToken != "page-120" {
		t.Fatalf("listed %d threads ending %q, next %q", len(listed.Threads), listed.Threads[len(listed.Threads)-1].ID, listed.NextPageToken)
	}
	if client.usage.total() != 30 {
		t.Fatalf("usage = %d, want three search_threads calls at 10", client.usage.total())
	}
}

func TestListThreadsPassesSearchQueryAndStopsAtLastPage(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeResult(t, w, call, map[string]any{"threads": []any{minimalThread("t1"), minimalThread("t2")}})
	})
	client := newTestClient(t, server)
	listed, err := client.ListThreads(context.Background(), gmail.ListOptions{Query: "from:alice -label:promotions", MaxResults: 25})
	if err != nil {
		t.Fatal(err)
	}
	calls := server.recorded()
	if len(calls) != 1 || argString(calls[0], "query") != "from:alice -label:promotions" || argNumber(calls[0], "pageSize") != 25 {
		t.Fatalf("calls = %#v, want one page of the verbatim query", calls)
	}
	if !reflect.DeepEqual(threadIDs(listed.Threads), []string{"t1", "t2"}) || listed.NextPageToken != "" {
		t.Fatalf("listed = %v next %q", threadIDs(listed.Threads), listed.NextPageToken)
	}
	if listed.Threads[0].Snippet != "snippet t1" {
		t.Fatalf("thread snippet = %q, want the newest message's snippet", listed.Threads[0].Snippet)
	}
}

func TestListThreadsRefusesLabelWithoutSearchOperator(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		t.Fatalf("unexpected %s call", call.Name)
	})
	client := newTestClient(t, server)
	if _, err := client.ListThreads(context.Background(), gmail.ListOptions{LabelIDs: []string{"Label_7"}}); err == nil {
		t.Fatal("ListThreads accepted a label it cannot search for")
	}
}

func TestGetThreadsMetadataServesListedThreads(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		switch call.Name {
		case "search_threads":
			writeResult(t, w, call, map[string]any{"threads": []any{minimalThread("t1", "INBOX"), minimalThread("t2", "INBOX")}})
		case "get_thread":
			if argString(call, "threadId") != "t3" || argString(call, "messageFormat") != "MINIMAL" {
				t.Errorf("get_thread %#v, want t3 MINIMAL", call.Arguments)
			}
			writeResult(t, w, call, minimalThread("t3", "INBOX"))
		default:
			t.Errorf("unexpected %s call", call.Name)
		}
	})
	client := newTestClient(t, server)
	if _, err := client.ListThreads(context.Background(), gmail.ListOptions{LabelIDs: []string{"INBOX"}, MaxResults: 2}); err != nil {
		t.Fatal(err)
	}
	threads, err := client.GetThreadsMetadata(context.Background(), []string{"t2", "t3", "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(threadIDs(threads), []string{"t2", "t3", "t1"}) {
		t.Fatalf("threads = %v, want request order", threadIDs(threads))
	}
	if got := len(server.recorded()); got != 2 {
		t.Fatalf("calls = %d, want the listing plus one get_thread for the unlisted thread", got)
	}
	if !threads[1].Messages[0].HasLabel("INBOX") || threads[1].Messages[0].Header("Subject") != "Subject t3" {
		t.Fatalf("fetched thread = %#v", threads[1].Messages[0])
	}
}

func TestGetThreadMapsFormats(t *testing.T) {
	for format, want := range map[string]string{"full": "FULL_CONTENT", "metadata": "MINIMAL", "minimal": "MINIMAL"} {
		t.Run(format, func(t *testing.T) {
			server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
				if got := argString(call, "messageFormat"); got != want {
					t.Errorf("messageFormat = %q, want %q", got, want)
				}
				writeResult(t, w, call, map[string]any{"id": "t1", "messages": []any{map[string]any{"id": "m1", "plaintextBody": "hello"}}})
			})
			client := newTestClient(t, server)
			thread, err := client.GetThread(context.Background(), "t1", format)
			if err != nil {
				t.Fatal(err)
			}
			if thread.ID != "t1" || len(thread.Messages) != 1 || thread.Messages[0].ThreadID != "t1" {
				t.Fatalf("thread = %#v, want messages carrying the thread id", thread)
			}
		})
	}
}

func TestGetThreadKeepsMinimalResults(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeResult(t, w, call, minimalThread("t1", "INBOX"))
	})
	client := newTestClient(t, server)
	ctx := context.Background()
	if _, err := client.ResolveThreadID(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	thread, err := client.GetThread(ctx, "t1", "metadata")
	if err != nil || thread.ID != "t1" {
		t.Fatalf("GetThread = %#v, %v; want t1", thread, err)
	}
	if _, err := client.GetThread(ctx, "t1", "full"); err != nil {
		t.Fatal(err)
	}
	var formats []string
	for _, call := range server.recorded() {
		formats = append(formats, argString(call, "messageFormat"))
	}
	if !reflect.DeepEqual(formats, []string{"MINIMAL", "FULL_CONTENT"}) {
		t.Fatalf("get_thread formats = %v, want one MINIMAL call, then FULL_CONTENT", formats)
	}
}

func TestResolveThreadIDFallsBackToMessage(t *testing.T) {
	cases := []struct {
		name        string
		threadFound bool
		messageCode int
		want        string
		wantErr     string
	}{
		{name: "thread id", threadFound: true, want: "t1"},
		{name: "message id", want: "t-parent"},
		{name: "neither", messageCode: 404, wantErr: "no thread or message with id 'x1' in account"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
				switch {
				case call.Name == "get_thread" && tc.threadFound:
					writeResult(t, w, call, minimalThread("t1"))
				case call.Name == "get_thread":
					writeToolError(t, w, call, 404, "NOT_FOUND", "notFound", "Requested entity was not found.")
				case call.Name == "get_message" && tc.messageCode != 0:
					writeToolError(t, w, call, tc.messageCode, "NOT_FOUND", "notFound", "Requested entity was not found.")
				case call.Name == "get_message":
					if argString(call, "messageFormat") != "METADATA_ONLY" {
						t.Errorf("get_message format = %q, want METADATA_ONLY", argString(call, "messageFormat"))
					}
					writeResult(t, w, call, map[string]any{"id": "x1", "threadId": "t-parent"})
				}
			})
			client := newTestClient(t, server)
			id := "t1"
			if !tc.threadFound {
				id = "x1"
			}
			got, err := client.ResolveThreadID(context.Background(), id)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ResolveThreadID = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// TestResolveThreadIDKeepsGooglesMessage: only Google's not-found answer to
// get_message means the id names nothing; any other failure is returned with
// Google's message.
func TestResolveThreadIDKeepsGooglesMessage(t *testing.T) {
	const scope = "Request had insufficient authentication scopes."
	const missing = "Requested entity was not found."
	cases := []struct {
		name        string
		threadCode  int
		threadText  string
		messageCode int
		messageText string
	}{
		{name: "scope error without structured detail", threadText: scope, messageText: scope},
		{name: "scope error after a missing thread", threadCode: 404, threadText: missing, messageText: scope},
		{name: "malformed id", threadCode: 404, threadText: missing, messageCode: 400, messageText: "Invalid id value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
				if call.Name == "get_thread" {
					writeToolError(t, w, call, tc.threadCode, "NOT_FOUND", "notFound", tc.threadText)
					return
				}
				writeToolError(t, w, call, tc.messageCode, "INVALID_ARGUMENT", "badRequest", tc.messageText)
			})
			client := newTestClient(t, server)
			_, err := client.ResolveThreadID(context.Background(), "x1")
			var failure *ToolError
			if !errors.As(err, &failure) || failure.Tool != "get_message" || failure.Message != tc.messageText || strings.Contains(err.Error(), "no thread or message") {
				t.Fatalf("err = %v, want get_message's tool error %q kept, not a missing id", err, tc.messageText)
			}
		})
	}
	t.Run("not found without structured detail", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 0, "", "", missing)
		})
		client := newTestClient(t, server)
		if _, err := client.ResolveThreadID(context.Background(), "x1"); err == nil || err.Error() != "no thread or message with id 'x1' in account" {
			t.Fatalf("err = %v, want the id named as missing", err)
		}
	})
}

func TestResolveThreadIDPropagatesNonLookupFailures(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeUnauthorized(w)
	})
	client := newTestClient(t, server)
	if _, err := client.ResolveThreadID(context.Background(), "t1"); !gmail.IsStillUnauthorized(err) {
		t.Fatalf("err = %v, want the credential failure, not a message lookup", err)
	}
}

func TestModifyThreadsReceiptsCallsEachThreadAndDirection(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		if argString(call, "threadId") == "t2" {
			writeToolError(t, w, call, 404, "NOT_FOUND", "notFound", "Thread not found.")
			return
		}
		writeResult(t, w, call, map[string]any{})
	})
	client := newTestClient(t, server)
	receipts, err := client.ModifyThreadsReceipts(context.Background(), []string{"t1", "t2", "t1", "t3"}, []string{"Label_7"}, []string{"INBOX"})
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, call := range server.recorded() {
		if call.Header.Get("Authorization") != "Bearer write-token" {
			t.Fatalf("%s used %q, want the write credential", call.Name, call.Header.Get("Authorization"))
		}
		calls = append(calls, fmt.Sprintf("%s %s %v", call.Name, argString(call, "threadId"), argStrings(call, "labelIds")))
	}
	want := []string{
		"label_thread t1 [Label_7]", "unlabel_thread t1 [INBOX]",
		"label_thread t2 [Label_7]",
		"label_thread t3 [Label_7]", "unlabel_thread t3 [INBOX]",
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
	if !reflect.DeepEqual(receipts.Succeeded, []string{"t1", "t3"}) || len(receipts.Failed) != 1 {
		t.Fatalf("receipts = %#v", receipts)
	}
	failure := receipts.Failed[0]
	if failure.ID != "t2" || failure.Status != 404 || failure.Reason != "notFound" || !gmail.IsNotFound(failure.Err) {
		t.Fatalf("failure = %#v, want t2 with Google's code and reason", failure)
	}
}

func TestModifyThreadsArchiveRemovesInboxOnly(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeResult(t, w, call, map[string]any{})
	})
	client := newTestClient(t, server)
	if err := client.ModifyThreads(context.Background(), []string{"t1"}, nil, []string{"INBOX"}); err != nil {
		t.Fatal(err)
	}
	calls := server.recorded()
	if len(calls) != 1 || calls[0].Name != "unlabel_thread" || !reflect.DeepEqual(argStrings(calls[0], "labelIds"), []string{"INBOX"}) {
		t.Fatalf("calls = %#v, want one unlabel_thread of INBOX", calls)
	}
}

func TestModifyThreadsReportsFailures(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		if argString(call, "threadId") == "t1" {
			writeResult(t, w, call, map[string]any{})
			return
		}
		writeToolError(t, w, call, 400, "INVALID_ARGUMENT", "badRequest", "Invalid label.")
	})
	client := newTestClient(t, server)
	err := client.ModifyThreads(context.Background(), []string{"t1", "t2"}, []string{"Label_7"}, nil)
	if err == nil || !strings.Contains(err.Error(), "t2 (400 badRequest)") {
		t.Fatalf("err = %v, want the failed thread named", err)
	}
	single := client.ModifyThreads(context.Background(), []string{"t2"}, []string{"Label_7"}, nil)
	var failure *ToolError
	if !errors.As(single, &failure) || failure.Tool != "label_thread" {
		t.Fatalf("single-thread err = %v, want the tool error itself", single)
	}
}

func TestRefusalsSendNoRequest(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		t.Fatalf("unexpected %s call", call.Name)
	})
	client := newTestClient(t, server)
	ctx := context.Background()
	_, attachmentErr := client.GetAttachment(ctx, "m1", "a1")
	_, receiptsErr := client.TrashThreadsReceipts(ctx, []string{"t1"})
	draftDeleteErr := client.DeleteDraft(ctx, "d1")
	cases := []struct {
		err  error
		want string
	}{
		{attachmentErr, `attachment is not available on backend "mcp": Google's Gmail MCP server has no attachment download tool`},
		{client.TrashThreads(ctx, []string{"t1"}), `trash is not available on backend "mcp": Google's trash_thread tool asks a person to approve every call`},
		{receiptsErr, `trash is not available on backend "mcp": Google's trash_thread tool asks a person to approve every call`},
		{draftDeleteErr, `draft delete is not available on backend "mcp": Google's Gmail MCP server has no draft delete tool`},
	}
	for _, tc := range cases {
		var refusal *RefusalError
		if !errors.As(tc.err, &refusal) || !strings.Contains(tc.err.Error(), tc.want) {
			t.Errorf("err = %v, want refusal %q", tc.err, tc.want)
		}
	}
	if len(client.usage.adds) != 0 {
		t.Fatalf("usage = %#v, want no counted requests", client.usage.adds)
	}
}

func TestSelfAddressesComeFromConfig(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		t.Fatalf("unexpected %s call", call.Name)
	})
	client := newTestClient(t, server)
	addresses, err := client.SelfAddresses(context.Background())
	if err != nil || !reflect.DeepEqual(addresses, []string{"me@example.com", "alias@example.com"}) {
		t.Fatalf("SelfAddresses = %v, %v", addresses, err)
	}
}

func TestDraftsMapToGmailDrafts(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		switch call.Name {
		case "list_drafts":
			if argString(call, "view") != "DRAFT_VIEW_FULL" || argNumber(call, "pageSize") != 3 {
				t.Errorf("list_drafts %#v, want DRAFT_VIEW_FULL pageSize 3", call.Arguments)
			}
			writeResult(t, w, call, map[string]any{"drafts": []any{
				map[string]any{"id": "d1", "threadId": "t1", "subject": "First", "toRecipients": []string{"bob@example.com"}, "date": "2026-12-20T10:00:00Z", "plaintextBody": "body"},
				map[string]any{"id": "d2", "threadId": "t2", "subject": "Second", "toRecipients": []string{"carol@example.com", "dan@example.com"}, "date": "2026-12-21T10:00:00Z"},
			}})
		case "get_draft":
			if argString(call, "draftId") != "d9" || argString(call, "messageFormat") != "FULL_CONTENT" {
				t.Errorf("get_draft %#v, want d9 FULL_CONTENT", call.Arguments)
			}
			writeResult(t, w, call, map[string]any{"id": "d9", "messageId": "m9", "threadId": "t9", "subject": "Ninth", "date": "2026-12-22T10:00:00Z"})
		default:
			t.Errorf("unexpected %s call", call.Name)
		}
	})
	client := newTestClient(t, server)
	ctx := context.Background()
	drafts, err := client.ListDrafts(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := client.GetDraftsMetadata(ctx, []string{"d2", "d9", "d1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 2 || len(metadata) != 3 || len(server.recorded()) != 2 {
		t.Fatalf("drafts = %d, metadata = %d, calls = %d; want listed drafts served without new calls", len(drafts), len(metadata), len(server.recorded()))
	}
	second := metadata[0]
	if second.ID != "d2" || second.Message.ThreadID != "t2" || second.Message.Header("To") != "carol@example.com, dan@example.com" || second.Message.Header("Subject") != "Second" {
		t.Fatalf("d2 = %#v", second.Message)
	}
	if second.Message.InternalDate != mustTime(t, "2026-12-21T10:00:00Z").UnixMilli() {
		t.Fatalf("d2 internal date = %d, want the draft date", second.Message.InternalDate)
	}
	if metadata[1].ID != "d9" || metadata[1].Message.ID != "m9" {
		t.Fatalf("d9 = %#v, want the fetched draft and its message id", metadata[1])
	}
	if client.usage.total() != 11 {
		t.Fatalf("usage = %d, want list_drafts at 10 plus get_draft at 1", client.usage.total())
	}
}
