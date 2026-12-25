package gmailmcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/sjawhar/mailbox/internal/gmail"
	"github.com/sjawhar/mailbox/internal/send"
)

const sendTestBody = "Hello **there**\n\n- one\n- two\n"

// newSendTestClient is newTestClient with a send credential too.
func newSendTestClient(t *testing.T, server *testServer) *testClient {
	t.Helper()
	client := newTestClient(t, server)
	client.Client.send = &fakeCredentials{tokens: []string{"send-token"}}
	return client
}

func recipients(addresses ...string) []send.Recipient {
	out := make([]send.Recipient, len(addresses))
	for index, address := range addresses {
		out[index] = send.Recipient{Address: address, Display: "Name " + address, Provenance: send.ProvenanceExplicit}
	}
	return out
}

func testAttachment(t *testing.T, name, content string) send.Attachment {
	t.Helper()
	attachment, refusal := send.NewCarriedAttachment(name, 0, []byte(content))
	if refusal != nil {
		t.Fatal(refusal)
	}
	return attachment
}

func finalized(t *testing.T, envelope *send.Envelope, original []byte) *send.Outbound {
	t.Helper()
	outbound, refusal, err := send.FinalizeOutbound(envelope, original)
	if err != nil || refusal != nil {
		t.Fatalf("FinalizeOutbound = %v, %v", refusal, err)
	}
	return outbound
}

func renderedHTML(t *testing.T, markdown string) string {
	t.Helper()
	html, err := send.RenderHTML(markdown)
	if err != nil {
		t.Fatal(err)
	}
	return html
}

func encodedAttachment(name, mimeType string, content []byte) map[string]any {
	return map[string]any{"filename": name, "mimeType": mimeType, "content": base64.StdEncoding.EncodeToString(content)}
}

func TestSendComposeAndSaveDraftArguments(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		switch call.Name {
		case "send_message":
			writeResult(t, w, call, map[string]any{"id": "sent-1", "threadId": "thread-1"})
		case "create_draft":
			writeResult(t, w, call, map[string]any{"id": "draft-1", "messageId": "m-draft-1", "threadId": "thread-2"})
		default:
			t.Errorf("unexpected %s call", call.Name)
		}
	})
	client := newSendTestClient(t, server)
	attachment := testAttachment(t, "notes.txt", "attached notes")
	envelope := &send.Envelope{
		Mode:        send.ModeCompose,
		To:          recipients("to@example.com", "to2@example.com"),
		Cc:          recipients("cc@example.com"),
		Bcc:         recipients("bcc@example.com"),
		Subject:     "Plans",
		Body:        sendTestBody,
		Attachments: []send.Attachment{attachment},
	}
	outbound := finalized(t, envelope, nil)
	ctx := context.Background()
	sent, err := client.Send(ctx, outbound)
	if err != nil || sent.ID != "sent-1" || sent.ThreadID != "thread-1" {
		t.Fatalf("Send = %#v, %v", sent, err)
	}
	saved, err := client.SaveDraft(ctx, outbound)
	if err != nil || saved.ID != "draft-1" || saved.Warning != "" {
		t.Fatalf("SaveDraft = %#v, %v", saved, err)
	}

	want := map[string]any{
		"to":          []any{"to@example.com", "to2@example.com"},
		"cc":          []any{"cc@example.com"},
		"bcc":         []any{"bcc@example.com"},
		"subject":     "Plans",
		"body":        sendTestBody,
		"htmlBody":    renderedHTML(t, sendTestBody),
		"attachments": []any{encodedAttachment("notes.txt", attachment.MIMEType, []byte("attached notes"))},
	}
	calls := server.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want send_message and create_draft", len(calls))
	}
	for index, check := range []struct{ tool, bearer string }{{"send_message", "Bearer send-token"}, {"create_draft", "Bearer write-token"}} {
		call := calls[index]
		if call.Name != check.tool || call.Header.Get("Authorization") != check.bearer {
			t.Fatalf("call %d = %s with %q, want %s with %q", index, call.Name, call.Header.Get("Authorization"), check.tool, check.bearer)
		}
		if !reflect.DeepEqual(call.Arguments, want) {
			t.Fatalf("%s arguments = %#v, want %#v", call.Name, call.Arguments, want)
		}
	}
	if !reflect.DeepEqual(client.usage.adds, []usageAdd{{"work", 1}, {"work", 1}}) {
		t.Fatalf("usage = %#v, want each tool counted at 1", client.usage.adds)
	}
}

func TestSendReplyGoesWithSendMessageInItsThread(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeResult(t, w, call, map[string]any{"id": "reply-1", "threadId": "t1"})
	})
	client := newSendTestClient(t, server)
	envelope := &send.Envelope{
		Mode:            send.ModeReply,
		To:              recipients("alice@example.com"),
		Cc:              recipients("carol@example.com"),
		Bcc:             recipients("audit@example.com"),
		Subject:         "Re: Plans",
		Body:            sendTestBody,
		InReplyTo:       "<orig@example.com>",
		References:      []string{"<orig@example.com>"},
		ThreadID:        "t1",
		TargetMessageID: "m-pinned",
	}
	sent, err := client.Send(context.Background(), finalized(t, envelope, nil))
	if err != nil || sent.ID != "reply-1" || sent.ThreadID != "t1" {
		t.Fatalf("Send = %#v, %v", sent, err)
	}
	calls := server.recorded()
	if len(calls) != 1 || calls[0].Name != "send_message" || calls[0].Header.Get("Authorization") != "Bearer send-token" {
		t.Fatalf("calls = %#v, want one send_message with the send credential", calls)
	}
	// The reply names its thread, not the message it answers: Google refuses
	// replyToMessageId and the reply tool under gmail.send.
	want := map[string]any{
		"replyThreadId": "t1",
		"to":            []any{"alice@example.com"},
		"cc":            []any{"carol@example.com"},
		"bcc":           []any{"audit@example.com"},
		"subject":       "Re: Plans",
		"body":          sendTestBody,
		"htmlBody":      renderedHTML(t, sendTestBody),
	}
	if !reflect.DeepEqual(calls[0].Arguments, want) {
		t.Fatalf("send_message arguments = %#v, want %#v", calls[0].Arguments, want)
	}
}

func TestPrepareOutboundClearsAReplysThreadingHeaders(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		t.Errorf("unexpected %s call", call.Name)
	})
	client := newSendTestClient(t, server)
	reply := &send.Envelope{Mode: send.ModeReply, To: recipients("alice@example.com"), InReplyTo: "<orig@example.com>", References: []string{"<root@example.com>", "<orig@example.com>"}}
	if warning := client.PrepareOutbound(reply); !strings.Contains(warning, "without In-Reply-To or References") || reply.InReplyTo != "" || reply.References != nil {
		t.Fatalf("PrepareOutbound = %q, envelope %#v; want the headers cleared and named", warning, reply)
	}
	for _, mode := range []send.Mode{send.ModeCompose, send.ModeForward} {
		if warning := client.PrepareOutbound(&send.Envelope{Mode: mode}); warning != "" {
			t.Fatalf("PrepareOutbound(%v) = %q, want no warning", mode, warning)
		}
	}
}

func TestCompositeAttachmentsGoAsOctetStream(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeResult(t, w, call, map[string]any{"id": "x1", "threadId": "t-x1"})
	})
	client := newSendTestClient(t, server)
	eml := []byte("Subject: note\r\n\r\nhi")
	compose := func() *send.Envelope {
		return &send.Envelope{
			Mode: send.ModeCompose, To: recipients("to@example.com"), Subject: "Files", Body: "see attached",
			Attachments: []send.Attachment{
				{Filename: "note.eml", MIMEType: "message/rfc822", Content: eml},
				{Filename: "digest", MIMEType: "Multipart/Digest; boundary=b1", Content: []byte("--b1--")},
				{Filename: "notes.txt", MIMEType: "text/plain; charset=utf-8", Content: []byte("notes")},
			},
		}
	}
	prepared := compose()
	if warning := client.PrepareOutbound(prepared); warning != "" {
		t.Fatalf("PrepareOutbound = %q, want no warning for a compose", warning)
	}
	var types []string
	for _, attachment := range prepared.Attachments {
		types = append(types, attachment.Filename+" "+attachment.MIMEType)
	}
	if want := []string{"note.eml application/octet-stream", "digest application/octet-stream", "notes.txt text/plain; charset=utf-8"}; !reflect.DeepEqual(types, want) {
		t.Fatalf("prepared attachments = %q, want %q", types, want)
	}
	ctx := context.Background()
	if _, err := client.Send(ctx, finalized(t, prepared, nil)); err != nil {
		t.Fatal(err)
	}
	// SaveDraft maps an envelope PrepareOutbound did not see alike.
	if _, err := client.SaveDraft(ctx, finalized(t, compose(), nil)); err != nil {
		t.Fatal(err)
	}
	want := []any{
		encodedAttachment("note.eml", "application/octet-stream", eml),
		encodedAttachment("digest", "application/octet-stream", []byte("--b1--")),
		encodedAttachment("notes.txt", "text/plain; charset=utf-8", []byte("notes")),
	}
	calls := server.recorded()
	if len(calls) != 2 || calls[0].Name != "send_message" || calls[1].Name != "create_draft" {
		t.Fatalf("calls = %#v, want send_message then create_draft", calls)
	}
	for _, call := range calls {
		if !reflect.DeepEqual(call.Arguments["attachments"], want) {
			t.Fatalf("%s attachments = %#v, want %#v", call.Name, call.Arguments["attachments"], want)
		}
	}
}

func TestReplyWithoutToIsRefusedBeforeAnyCall(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		t.Errorf("unexpected %s call", call.Name)
	})
	client := newSendTestClient(t, server)
	envelope := &send.Envelope{Mode: send.ModeReply, Cc: recipients("carol@example.com"), Subject: "Re: x", Body: "b", TargetMessageID: "m1"}
	refusal := client.CheckOutbound(envelope)
	if refusal == nil || refusal.Code != "needs_to_recipient" || !strings.Contains(refusal.Message, "--to") {
		t.Fatalf("CheckOutbound = %#v, want the empty To refused", refusal)
	}
	if client.CheckOutbound(&send.Envelope{Mode: send.ModeCompose, Cc: recipients("carol@example.com")}) != nil {
		t.Fatal("CheckOutbound refused a compose without To")
	}
	outbound := finalized(t, envelope, nil)
	if _, err := client.Send(context.Background(), outbound); !errors.As(err, new(*send.Refusal)) {
		t.Fatalf("Send err = %v, want the refusal", err)
	}
	if _, err := client.SaveDraft(context.Background(), outbound); !errors.As(err, new(*send.Refusal)) {
		t.Fatalf("SaveDraft err = %v, want the refusal", err)
	}
}

func TestSaveReplyDraftNamesTheTargetMessage(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeResult(t, w, call, map[string]any{"id": "draft-r", "threadId": "t1"})
	})
	client := newSendTestClient(t, server)
	envelope := &send.Envelope{Mode: send.ModeReply, To: recipients("alice@example.com"), Subject: "Re: Plans", Body: "ok", ThreadID: "t1", TargetMessageID: "m-pinned"}
	saved, err := client.SaveDraft(context.Background(), finalized(t, envelope, nil))
	if err != nil || saved.ID != "draft-r" || !strings.Contains(saved.Warning, "appends the quoted original") {
		t.Fatalf("SaveDraft = %#v, %v; want the draft id and Google's quote named", saved, err)
	}
	args := server.recorded()[0].Arguments
	if args["replyToMessageId"] != "m-pinned" || !reflect.DeepEqual(args["to"], []any{"alice@example.com"}) || args["subject"] != "Re: Plans" {
		t.Fatalf("create_draft arguments = %#v", args)
	}
}

func TestForwardAttachesTheOriginalWithoutAThread(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeResult(t, w, call, map[string]any{"id": "x1", "threadId": "new-thread"})
	})
	client := newSendTestClient(t, server)
	original := []byte("From: a@example.com\r\nSubject: Report\r\n\r\nbody")
	attachment := testAttachment(t, "extra.txt", "extra")
	envelope := &send.Envelope{
		Mode:            send.ModeForward,
		To:              recipients("dest@example.com"),
		Subject:         "Fwd: Report",
		Body:            "see below",
		TargetMessageID: "m-original",
		Attachments:     []send.Attachment{attachment},
	}
	outbound := finalized(t, envelope, original)
	outbound.ThreadID = "t-original" // a REST forward draft's thread; the MCP backend ignores it
	ctx := context.Background()
	if _, err := client.Send(ctx, outbound); err != nil {
		t.Fatal(err)
	}
	if _, err := client.SaveDraft(ctx, outbound); err != nil {
		t.Fatal(err)
	}
	wantAttachments := []any{
		encodedAttachment("original.eml", "application/octet-stream", original),
		encodedAttachment("extra.txt", attachment.MIMEType, []byte("extra")),
	}
	for _, call := range server.recorded() {
		if !reflect.DeepEqual(call.Arguments["attachments"], wantAttachments) {
			t.Fatalf("%s attachments = %#v, want the original then the --attach file", call.Name, call.Arguments["attachments"])
		}
		for _, key := range []string{"replyToMessageId", "replyThreadId", "draftId", "threadId"} {
			if _, ok := call.Arguments[key]; ok {
				t.Fatalf("%s carries %s: %#v; a forward has no thread", call.Name, key, call.Arguments)
			}
		}
		if call.Arguments["subject"] != "Fwd: Report" || call.Arguments["body"] != "see below" {
			t.Fatalf("%s arguments = %#v", call.Name, call.Arguments)
		}
	}
	if names := []string{server.recorded()[0].Name, server.recorded()[1].Name}; !reflect.DeepEqual(names, []string{"send_message", "create_draft"}) {
		t.Fatalf("tools = %v", names)
	}
}

func TestSendsAreNotRetriedAfterServerErrors(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
		writeJSON(t, w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"code": 503, "message": "unavailable"}})
	})
	client := newSendTestClient(t, server)
	ctx := context.Background()
	compose := finalized(t, &send.Envelope{Mode: send.ModeCompose, To: recipients("a@example.com"), Subject: "s", Body: "b"}, nil)
	reply := finalized(t, &send.Envelope{Mode: send.ModeReply, To: recipients("a@example.com"), Subject: "Re: s", Body: "b", TargetMessageID: "m1"}, nil)
	if _, err := client.Send(ctx, compose); err == nil {
		t.Fatal("send_message 503 succeeded")
	}
	if _, err := client.Send(ctx, reply); err == nil {
		t.Fatal("reply 503 succeeded")
	}
	if _, err := client.SaveDraft(ctx, compose); err == nil {
		t.Fatal("create_draft 503 succeeded")
	}
	if calls := len(server.recorded()); calls != 3 {
		t.Fatalf("calls = %d, want each send and create_draft tried once", calls)
	}
}

const rawReply = "From: Alice <alice@example.com>\r\n" +
	"Reply-To: Team <team@example.com>\r\n" +
	"To: me@example.com,\r\n Bob <bob@example.com>\r\n" +
	"Cc: Carol <carol@example.com>\r\n" +
	"Subject: =?UTF-8?Q?Caf=C3=A9?= plans\r\n" +
	"Message-ID: <orig@example.com>\r\n" +
	"References: <root@example.com>\r\n" +
	"Date: Mon, 21 Dec 2026 10:00:00 +0000\r\n" +
	"\r\n" +
	"original body\r\n"

func TestGetMessageReadsHeadersFromTheRawForm(t *testing.T) {
	for name, encode := range map[string]func([]byte) string{
		"base64url": base64.RawURLEncoding.EncodeToString,
		"base64":    base64.StdEncoding.EncodeToString,
		"literal":   func(raw []byte) string { return string(raw) },
	} {
		t.Run(name, func(t *testing.T) {
			server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
				if argString(call, "messageFormat") != "RAW" || argString(call, "messageId") != "m1" {
					t.Errorf("get_message %#v, want m1 RAW", call.Arguments)
				}
				writeResult(t, w, call, map[string]any{"id": "m1", "threadId": "t1", "raw": encode([]byte(rawReply))})
			})
			client := newTestClient(t, server)
			message, err := client.GetMessage(context.Background(), "m1")
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				"From":       "Alice <alice@example.com>",
				"Reply-To":   "Team <team@example.com>",
				"To":         "me@example.com, Bob <bob@example.com>",
				"Cc":         "Carol <carol@example.com>",
				"Subject":    "Café plans",
				"Message-ID": "<orig@example.com>",
				"References": "<root@example.com>",
			}
			for header, value := range want {
				if got := message.Header(header); got != value {
					t.Errorf("%s = %q, want %q", header, got, value)
				}
			}
			raw, err := message.RawBytes()
			if err != nil || !bytes.Equal(raw, []byte(rawReply)) {
				t.Fatalf("RawBytes = %q, %v; want the raw form", raw, err)
			}
			if message.ID != "m1" || message.ThreadID != "t1" || message.InternalDate != mustTime(t, "2026-12-21T10:00:00Z").UnixMilli() {
				t.Fatalf("message = %#v", message)
			}
			if calls := server.recorded(); len(calls) != 1 || calls[0].Header.Get("Authorization") != "Bearer read-token" {
				t.Fatalf("calls = %#v, want one get_message with the read credential", calls)
			}
		})
	}
}

func TestGetMessageReportsRawRefusal(t *testing.T) {
	cases := []struct {
		name        string
		answer      func(w http.ResponseWriter, call toolCall)
		unavailable bool
		// passes is the message of the tool error GetMessageRaw returns
		// unchanged when Google did not refuse the raw form.
		passes string
	}{
		{name: "invalid argument", answer: func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 400, "INVALID_ARGUMENT", "badRequest", "RAW format is not supported for this message.")
		}, unavailable: true},
		{name: "body-only refusal", answer: func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 400, "INVALID_ARGUMENT", "badRequest", "RAW format is only supported for body-only messages.")
		}, unavailable: true},
		{name: "no structured detail", answer: func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 0, "", "", "RAW format is not supported for this message.")
		}, unavailable: true},
		{name: "answer without raw", answer: func(w http.ResponseWriter, call toolCall) {
			writeResult(t, w, call, map[string]any{"id": "m1", "threadId": "t1"})
		}, unavailable: true},
		{name: "not found", answer: func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 404, "NOT_FOUND", "notFound", "Requested entity was not found.")
		}, passes: "Requested entity was not found."},
		{name: "malformed id", answer: func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 400, "INVALID_ARGUMENT", "badRequest", "Invalid id value")
		}, passes: "Invalid id value"},
		{name: "other tool error without structured detail", answer: func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 0, "", "", "Request had insufficient authentication scopes.")
		}, passes: "Request had insufficient authentication scopes."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, newTestServer(t, tc.answer))
			_, err := client.GetMessageRaw(context.Background(), "m1")
			var unavailable *RawUnavailableError
			if errors.As(err, &unavailable) != tc.unavailable {
				t.Fatalf("err = %v, want RawUnavailableError %v", err, tc.unavailable)
			}
			if tc.unavailable {
				if unavailable.MessageID != "m1" || !strings.Contains(err.Error(), "no raw form of message m1") {
					t.Fatalf("err = %v, want the message and cause named", err)
				}
				return
			}
			var failure *ToolError
			if !errors.As(err, &failure) || failure.Tool != "get_message" || failure.Message != tc.passes {
				t.Fatalf("err = %v, want get_message's tool error %q unchanged", err, tc.passes)
			}
		})
	}
}

const rawDraftMIME = "To: Bob <bob@example.com>\r\n" +
	"Cc: carol@example.com\r\n" +
	"Subject: Re: Plans\r\n" +
	"In-Reply-To: <orig@example.com>\r\n" +
	"References: <root@example.com> <orig@example.com>\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/alternative; boundary=\"b1\"\r\n" +
	"\r\n" +
	"--b1\r\n" +
	"Content-Type: text/plain; charset=UTF-8\r\n" +
	"Content-Transfer-Encoding: quoted-printable\r\n" +
	"\r\n" +
	"Caf=C3=A9 draft body\r\n" +
	"--b1\r\n" +
	"Content-Type: text/html; charset=UTF-8\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"PHA+Q2Fmw6kgZHJhZnQgYm9keTwvcD4=\r\n" +
	"--b1--\r\n"

func TestGetDraftFullReadsTheRawFormThenFallsBack(t *testing.T) {
	t.Run("raw form", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
			if argString(call, "messageFormat") != "RAW" {
				t.Errorf("get_draft format = %q, want RAW", argString(call, "messageFormat"))
			}
			writeResult(t, w, call, map[string]any{"id": "d1", "messageId": "m-d1", "threadId": "t1", "raw": base64.URLEncoding.EncodeToString([]byte(rawDraftMIME))})
		})
		client := newTestClient(t, server)
		draft, err := client.GetDraft(context.Background(), "d1", "full")
		if err != nil {
			t.Fatal(err)
		}
		if draft.ID != "d1" || draft.UnreadParts || draft.Message.ID != "m-d1" || draft.Message.ThreadID != "t1" {
			t.Fatalf("draft = %#v", draft)
		}
		for header, value := range map[string]string{"To": "Bob <bob@example.com>", "In-Reply-To": "<orig@example.com>", "References": "<root@example.com> <orig@example.com>"} {
			if got := draft.Message.Header(header); got != value {
				t.Errorf("%s = %q, want %q", header, got, value)
			}
		}
		parts := draft.Message.Payload.Parts
		if len(parts) != 2 || parts[0].MimeType != "text/plain" || parts[1].MimeType != "text/html" {
			t.Fatalf("parts = %#v, want text/plain and text/html", parts)
		}
		for index, want := range []string{"Café draft body", "<p>Café draft body</p>"} {
			data, err := base64.RawURLEncoding.DecodeString(parts[index].Body.Data)
			if err != nil || string(data) != want {
				t.Fatalf("part %d = %q, %v; want %q", index, data, err, want)
			}
		}
		if len(server.recorded()) != 1 {
			t.Fatalf("calls = %d, want the RAW read alone", len(server.recorded()))
		}
	})
	t.Run("raw refused", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
			if argString(call, "messageFormat") == "RAW" {
				writeToolError(t, w, call, 400, "INVALID_ARGUMENT", "badRequest", "RAW format is not supported for this draft.")
				return
			}
			writeResult(t, w, call, map[string]any{"id": "d1", "messageId": "m-d1", "threadId": "t1", "subject": "With attachment", "toRecipients": []string{"bob@example.com"}, "plaintextBody": "body"})
		})
		client := newTestClient(t, server)
		draft, err := client.GetDraft(context.Background(), "d1", "full")
		if err != nil {
			t.Fatal(err)
		}
		if !draft.UnreadParts || draft.Message.ID != "m-d1" || draft.Message.Header("Subject") != "With attachment" {
			t.Fatalf("draft = %#v, want the FULL_CONTENT draft marked as holding unread parts", draft)
		}
		var formats []string
		for _, call := range server.recorded() {
			formats = append(formats, argString(call, "messageFormat"))
		}
		if !reflect.DeepEqual(formats, []string{"RAW", "FULL_CONTENT"}) {
			t.Fatalf("formats = %v", formats)
		}
	})
	t.Run("not found", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
			writeToolError(t, w, call, 404, "NOT_FOUND", "notFound", "Requested entity was not found.")
		})
		client := newTestClient(t, server)
		if _, err := client.GetDraft(context.Background(), "d1", "full"); !gmail.IsNotFound(err) {
			t.Fatalf("err = %v, want not found", err)
		}
		if len(server.recorded()) != 1 {
			t.Fatalf("calls = %d, want no fallback for a missing draft", len(server.recorded()))
		}
	})
	for name, message := range map[string]string{
		"malformed id": "Invalid id value",
		"other tool error without structured detail": "Request had insufficient authentication scopes.",
	} {
		t.Run(name, func(t *testing.T) {
			code := 0
			if name == "malformed id" {
				code = 400
			}
			server := newTestServer(t, func(w http.ResponseWriter, call toolCall) {
				writeToolError(t, w, call, code, "INVALID_ARGUMENT", "badRequest", message)
			})
			client := newTestClient(t, server)
			_, err := client.GetDraft(context.Background(), "d1", "full")
			var failure *ToolError
			if !errors.As(err, &failure) || failure.Tool != "get_draft" || failure.Message != message {
				t.Fatalf("err = %v, want get_draft's tool error %q unchanged", err, message)
			}
			if len(server.recorded()) != 1 {
				t.Fatalf("calls = %d, want no fallback after a failure that is no raw refusal", len(server.recorded()))
			}
		})
	}
}
