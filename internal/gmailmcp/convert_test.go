package gmailmcp

import (
	"encoding/json"
	"reflect"
	"runtime/debug"
	"testing"

	"github.com/sjawhar/mailbox/internal/render"
)

func TestToMessageSynthesizesRESTPayload(t *testing.T) {
	var message mcpMessage
	if err := json.Unmarshal([]byte(`{
		"id": "m1",
		"snippet": "Hello",
		"subject": "Quarterly report",
		"sender": "alice@example.com",
		"toRecipients": ["me@example.com", "bob@example.com"],
		"ccRecipients": ["zoe@example.com"],
		"date": "2025-12-20T10:00:00Z",
		"internalDate": "1766224800123",
		"plaintextBody": "Plain body",
		"htmlBody": "<p>HTML body</p>",
		"attachments": [{"id": "att-1", "mimeType": "application/pdf", "filename": "report.pdf", "partId": "2"}],
		"attachmentIds": ["att-1", "att-2"],
		"labelIds": ["INBOX", "UNREAD"],
		"sizeEstimate": 2048,
		"addressDisplayNames": [
			{"emailAddress": "alice@example.com", "displayName": "Alice Smith"},
			{"emailAddress": "bob@example.com", "displayName": "Smith, Bob"},
			{"emailAddress": "zoe@example.com", "displayName": "Zoë"}
		]
	}`), &message); err != nil {
		t.Fatal(err)
	}
	converted := toMessage(message, "t1")

	if converted.ID != "m1" || converted.ThreadID != "t1" || converted.Snippet != "Hello" || converted.SizeEstimate != 2048 {
		t.Fatalf("message = %#v", converted)
	}
	if converted.InternalDate != 1766224800123 || !reflect.DeepEqual(converted.LabelIDs, []string{"INBOX", "UNREAD"}) {
		t.Fatalf("internal date = %d, labels = %v", converted.InternalDate, converted.LabelIDs)
	}
	for name, want := range map[string]string{
		"From":    "Alice Smith <alice@example.com>",
		"To":      `me@example.com, "Smith, Bob" <bob@example.com>`,
		"Cc":      "Zoë <zoe@example.com>",
		"Subject": "Quarterly report",
		"Date":    "Sat, 20 Dec 2025 10:00:00 +0000",
	} {
		if got := converted.Header(name); got != want {
			t.Errorf("Header(%s) = %q, want %q", name, got, want)
		}
	}

	content, err := render.ExtractContent(converted)
	if err != nil {
		t.Fatal(err)
	}
	if content.Text != "Plain body" || content.HTML != "<p>HTML body</p>" {
		t.Fatalf("content text = %q, html = %q", content.Text, content.HTML)
	}
	want := []render.Attachment{
		{Filename: "report.pdf", MimeType: "application/pdf", MessageID: "m1", AttachmentID: "att-1"},
		{MimeType: "application/octet-stream", MessageID: "m1", AttachmentID: "att-2"},
	}
	if !reflect.DeepEqual(content.Attachments, want) {
		t.Fatalf("attachments = %#v, want %#v", content.Attachments, want)
	}
}

func TestToMessageDatesFallBackToRFC3339(t *testing.T) {
	converted := toMessage(mcpMessage{ID: "m1", ThreadID: "t-own", Date: "2026-12-20T10:00:00Z"}, "t-fallback")
	if converted.InternalDate != mustTime(t, "2026-12-20T10:00:00Z").UnixMilli() || converted.Header("Date") != "Sun, 20 Dec 2026 10:00:00 +0000" {
		t.Fatalf("internal date = %d, Date = %q", converted.InternalDate, converted.Header("Date"))
	}
	if converted.ThreadID != "t-own" {
		t.Fatalf("thread id = %q, want the message's own", converted.ThreadID)
	}
	if undated := toMessage(mcpMessage{ID: "m2"}, "t1"); undated.InternalDate != 0 || undated.Header("Date") != "" || undated.Payload == nil {
		t.Fatalf("undated message = %#v", undated)
	}
}

func TestFlexIntAcceptsNumbersAndStrings(t *testing.T) {
	var value struct {
		A flexInt `json:"a"`
		B flexInt `json:"b"`
		C flexInt `json:"c"`
	}
	if err := json.Unmarshal([]byte(`{"a": 12, "b": "34", "c": null}`), &value); err != nil {
		t.Fatal(err)
	}
	if value.A != 12 || value.B != 34 || value.C != 0 {
		t.Fatalf("value = %#v", value)
	}
}

func TestBuildVersion(t *testing.T) {
	cases := []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"release ldflags", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}, Settings: []debug.BuildSetting{{Key: "-ldflags", Value: "-X main.version=0.7.1"}}}, "0.7.1"},
		{"go install", &debug.BuildInfo{Main: debug.Module{Version: "v0.7.0"}}, "0.7.0"},
		{"local build", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, "dev"},
	}
	for _, tc := range cases {
		if got := buildVersion(tc.info, true); got != tc.want {
			t.Errorf("%s: buildVersion = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := buildVersion(nil, false); got != "dev" {
		t.Errorf("buildVersion without build info = %q, want dev", got)
	}
}
