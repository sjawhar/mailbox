package e2e

import (
	"encoding/json"
	"strings"
	"testing"
)

// These rows send a reply, a forward, a forward draft, a compose, a reply
// draft, and the draft-send refusal against a fake that refuses what Google's
// Gmail MCP server refuses (enforceGoogleSendRules): each command must still
// succeed with mailbox's own credential classes, as it must on Google's
// server, except the draft send, which no send-class call can make and which
// mailbox refuses itself.

func TestMCPReplySendsUnderGoogleScopeRules(t *testing.T) {
	rig := newMCPRig(t)
	rig.mcp.enforceGoogleSendRules()
	sent := rig.runJSON(t, 0, "send", "--reply", "t1", "--message", "m-t1", "--body", "Thanks", "--send", "--json")
	if sent["sent"] == nil {
		t.Fatalf("reply = %#v, want it sent", sent)
	}
}

func TestMCPForwardSendsUnderGoogleAttachmentRules(t *testing.T) {
	rig := newMCPRig(t)
	rig.mcp.enforceGoogleSendRules()
	sent := rig.runJSON(t, 0, "send", "--forward", "t1", "--message", "m-t1", "--to", "dest@example.com", "--body", "FYI", "--send", "--json")
	if sent["sent"] == nil {
		t.Fatalf("forward = %#v, want it sent", sent)
	}
}

func TestMCPForwardDraftSavesUnderGoogleAttachmentRules(t *testing.T) {
	rig := newMCPRig(t)
	rig.mcp.enforceGoogleSendRules()
	saved := rig.runJSON(t, 0, "send", "--forward", "t1", "--message", "m-t1", "--to", "dest@example.com", "--body", "FYI", "--save-draft", "--json")
	if saved["draft_id"] == nil {
		t.Fatalf("forward draft = %#v, want it saved", saved)
	}
}

// Google sends a draft by its draftId only under gmail.compose or
// gmail.modify, and the send class holds gmail.send, so mailbox refuses the
// draft send itself, naming those scopes, before any draft change or send.
func TestMCPDraftSendUnderGoogleScopeRules(t *testing.T) {
	rig := newMCPRig(t)
	rig.mcp.enforceGoogleSendRules()
	code, stdout, stderr := rig.run(t, "send", "--draft", "d1", "--subject", "New subject", "--send", "--message", "m-d1", "--json")
	var refusal struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if code == 0 || json.Unmarshal([]byte(stdout), &refusal) != nil {
		t.Fatalf("draft send = %d, stdout %q, stderr %q; want a refusal", code, stdout, stderr)
	}
	for _, scope := range []string{"gmail.compose", "gmail.modify", "gmail.send"} {
		if !strings.Contains(refusal.Error.Message, scope) {
			t.Fatalf("draft send refusal %q does not name %s", refusal.Error.Message, scope)
		}
	}
	if len(rig.mcp.toolCalls("update_draft")) != 0 || len(rig.mcp.toolCalls("send_message")) != 0 {
		t.Fatalf("calls = %v, want no update_draft and no send_message", rig.mcp.toolNames())
	}
}

// The calls Google took live under the same rules: a compose send under the
// send class, and a reply draft under the write class.
func TestMCPComposeAndReplyDraftUnderGoogleRules(t *testing.T) {
	rig := newMCPRig(t)
	rig.mcp.enforceGoogleSendRules()
	if sent := rig.runJSON(t, 0, "send", "--to", "dest@example.com", "--subject", "Hi", "--body", "x", "--send", "--json"); sent["sent"] == nil {
		t.Fatalf("compose = %#v, want it sent", sent)
	}
	if saved := rig.runJSON(t, 0, "send", "--reply", "t1", "--message", "m-t1", "--body", "Draft", "--save-draft", "--json"); saved["draft_id"] == nil {
		t.Fatalf("reply draft = %#v, want it saved", saved)
	}
}
