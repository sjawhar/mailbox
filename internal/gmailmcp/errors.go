package gmailmcp

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/sjawhar/mailbox/internal/gmail"
)

// RefusalError reports a Gmail operation mailbox does not perform on the MCP
// backend, or a tool call Google paused for a person's approval. mailbox never
// answers an approval prompt, so in both cases nothing ran.
type RefusalError struct {
	// Operation is the mailbox operation the backend cannot serve, such as
	// "attachment" or "trash". It is empty when Google asked for approval.
	Operation string
	// Tool is the Google MCP tool paused for approval. It is empty when
	// Operation is set.
	Tool string
	// Reason names the missing tool or the approval Google asked for.
	Reason string
}

func (e *RefusalError) Error() string {
	if e.Operation != "" {
		return fmt.Sprintf("%s is not available on backend \"mcp\": %s", e.Operation, e.Reason)
	}
	return fmt.Sprintf("gmail mcp: %s: %s", e.Tool, e.Reason)
}

var (
	// ErrAttachmentUnavailable refuses attachment downloads: Google's Gmail
	// MCP server has no tool that returns attachment bytes.
	ErrAttachmentUnavailable = &RefusalError{
		Operation: "attachment",
		Reason:    "Google's Gmail MCP server has no attachment download tool",
	}
	// ErrTrashUnavailable refuses trash: Google's trash_thread tool asks a
	// person to approve every call, and mailbox never answers that prompt.
	ErrTrashUnavailable = &RefusalError{
		Operation: "trash",
		Reason:    "Google's trash_thread tool asks a person to approve every call",
	}
	// ErrDraftDeleteUnavailable refuses draft deletes: no Gmail MCP tool
	// deletes a draft.
	ErrDraftDeleteUnavailable = &RefusalError{
		Operation: "draft delete",
		Reason:    "Google's Gmail MCP server has no draft delete tool",
	}
	// ErrDraftSendUnavailable refuses sending a resumed draft: Google's
	// send_message sends a draft by its draftId only under the gmail.compose
	// or gmail.modify scope, which the send credential does not hold.
	ErrDraftSendUnavailable = &RefusalError{
		Operation: "send --draft --send",
		Reason: "Google sends a draft by its id only with the gmail.compose or gmail.modify scope, and the send credential holds gmail.send; " +
			"send the message with a fresh 'mailbox send' instead",
	}
)

// RawUnavailableError reports a message whose raw form Google refuses:
// get_message gives RAW only for a body-only message, not for one with
// attachments, inline images, calendar invites or other non-body parts.
// Without the raw form mailbox has neither the message's complete headers
// (Reply-To, Message-ID, References) nor its bytes to forward.
type RawUnavailableError struct {
	MessageID string
	Err       error
}

func (e *RawUnavailableError) Error() string {
	return fmt.Sprintf("Google's get_message gives no raw form of message %s (it has attachments, inline images or other non-body parts): %v", e.MessageID, e.Err)
}

func (e *RawUnavailableError) Unwrap() error {
	return e.Err
}

// approvalRefusal reports an input_required answer: Google paused tool for a
// person's approval before running it.
func approvalRefusal(tool string) *RefusalError {
	return &RefusalError{
		Tool:   tool,
		Reason: "Google asked for a person's approval of this call; mailbox never answers approval prompts, so the call did not run",
	}
}

// ToolError is a tool call Google ran and reported as failed (result.isError).
type ToolError struct {
	Tool string
	// Code, Status, and Reason come from result._meta["google.com/error"],
	// which Google includes only for some services; Code is 0 without it.
	Code    int
	Status  string
	Reason  string
	Message string
}

func (e *ToolError) Error() string {
	detail := e.Reason
	if detail == "" {
		detail = e.Status
	}
	if detail != "" {
		return fmt.Sprintf("gmail mcp: %s failed (%s): %s", e.Tool, detail, e.Message)
	}
	return fmt.Sprintf("gmail mcp: %s failed: %s", e.Tool, e.Message)
}

// Unwrap exposes Google's error code as a *gmail.APIError, so gmail.IsNotFound
// and gmail.IsInsufficientScope classify tool errors as they classify REST
// errors.
func (e *ToolError) Unwrap() error {
	if e.Code == 0 {
		return nil
	}
	return &gmail.APIError{Status: e.Code, Reason: e.Reason, Message: e.Message}
}

// RPCError is a top-level JSON-RPC error, such as -32021
// (MissingRequiredClientCapability).
type RPCError struct {
	Tool    string
	Code    int
	Message string
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("gmail mcp: %s: JSON-RPC error %d: %s", e.Tool, e.Code, e.Message)
}

// writeFailuresError reports the threads a multi-thread write could not change.
type writeFailuresError struct {
	failures []gmail.WriteFailure
}

func (e *writeFailuresError) Error() string {
	details := make([]string, len(e.failures))
	for index, failure := range e.failures {
		switch {
		case failure.Reason != "":
			details[index] = fmt.Sprintf("%s (%d %s)", failure.ID, failure.Status, failure.Reason)
		default:
			details[index] = fmt.Sprintf("%s (%d)", failure.ID, failure.Status)
		}
	}
	return fmt.Sprintf("gmail mcp: write failed for thread(s) %s", strings.Join(details, ", "))
}

func (e *writeFailuresError) Unwrap() []error {
	errs := make([]error, len(e.failures))
	for index, failure := range e.failures {
		errs[index] = failure.Err
	}
	return errs
}

const maxErrorMessageBytes = 512

// summarize bounds network-supplied error text: a 403 from an MCP service the
// project has not enabled carries the whole tools/list schema dump.
func summarize(message string) string {
	message = strings.TrimSpace(message)
	if len(message) <= maxErrorMessageBytes {
		return message
	}
	cut := maxErrorMessageBytes
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + "…"
}
