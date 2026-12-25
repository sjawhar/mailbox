package gmailmcp

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/sjawhar/mailbox/internal/gmail"
	"github.com/sjawhar/mailbox/internal/send"
)

// attachmentArg is one attachment of send_message and create_draft: its
// content in base64.
type attachmentArg struct {
	Filename string `json:"filename"`
	MimeType string `json:"mimeType"`
	Content  string `json:"content"`
}

// octetStream is the type send_message and create_draft get for a part of a
// composite type. Google's tools refuse message/* and multipart/* parts
// ("composite MIME type 'message/rfc822' is not supported") and take the same
// bytes as application/octet-stream, so the recipient gets a file, not an
// embedded message: a forward's original.eml, and any attached file of a
// composite type, keeping its filename.
const octetStream = "application/octet-stream"

// sentMIMEType returns the type an attachment of mimeType goes to Google as:
// octetStream for a composite type, else mimeType unchanged.
func sentMIMEType(mimeType string) string {
	mediaType, _, _ := strings.Cut(mimeType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if strings.HasPrefix(mediaType, "message/") || strings.HasPrefix(mediaType, "multipart/") {
		return octetStream
	}
	return mimeType
}

// messageArgs are the recipients and content send_message and create_draft
// share. Recipients are plain addresses, as the tools require; body is the
// Markdown as written and htmlBody its rendering, the same text/plain and
// text/html pair the REST message holds.
type messageArgs struct {
	To          []string        `json:"to,omitempty"`
	Cc          []string        `json:"cc,omitempty"`
	Bcc         []string        `json:"bcc,omitempty"`
	Subject     string          `json:"subject,omitempty"`
	Body        string          `json:"body,omitempty"`
	HTMLBody    string          `json:"htmlBody,omitempty"`
	Attachments []attachmentArg `json:"attachments,omitempty"`
}

type sendMessageArgs struct {
	messageArgs
	ReplyThreadID string `json:"replyThreadId,omitempty"`
}

type createDraftArgs struct {
	messageArgs
	ReplyToMessageID string `json:"replyToMessageId,omitempty"`
}

type sentMessage struct {
	ID       string `json:"id"`
	ThreadID string `json:"threadId"`
}

// replyDraftWarning is how Google's reply draft differs from the preview.
const replyDraftWarning = "Google appends the quoted original to this reply draft's body"

// replyHeadersWarning is how a reply Send sends or SaveDraft stores differs
// from a REST reply.
const replyHeadersWarning = "Google's MCP server sends this reply without In-Reply-To or References; " +
	"it threads in your Gmail, but a recipient whose mail app threads by headers sees a new conversation"

// PrepareOutbound fits a resolved envelope to the message Send sends or
// SaveDraft stores. Each attachment gets the type sentMIMEType gives it, so
// the preview shows the type Google receives. Neither send_message nor
// create_draft sets In-Reply-To or References, so a reply's are cleared and
// the returned warning says so.
func (c *Client) PrepareOutbound(envelope *send.Envelope) string {
	for index := range envelope.Attachments {
		attachment := &envelope.Attachments[index]
		attachment.MIMEType = sentMIMEType(attachment.MIMEType)
	}
	if envelope.Mode != send.ModeReply {
		return ""
	}
	envelope.InReplyTo, envelope.References = "", nil
	return replyHeadersWarning
}

func newMessageArgs(message *send.Outbound) messageArgs {
	envelope := message.Envelope
	return messageArgs{
		To:          addresses(envelope.To),
		Cc:          addresses(envelope.Cc),
		Bcc:         addresses(envelope.Bcc),
		Subject:     envelope.Subject,
		Body:        envelope.Body,
		HTMLBody:    message.HTML,
		Attachments: attachmentArgs(message),
	}
}

func addresses(recipients []send.Recipient) []string {
	if len(recipients) == 0 {
		return nil
	}
	values := make([]string, len(recipients))
	for index, recipient := range recipients {
		values[index] = recipient.Address
	}
	return values
}

// attachmentArgs returns every part message attaches, in the order of the
// REST MIME message: a forward's original first, as original.eml of type
// octetStream, then the envelope's attachments, each of the type
// sentMIMEType gives it.
func attachmentArgs(message *send.Outbound) []attachmentArg {
	attachments := message.Envelope.Attachments
	if message.Original == nil && len(attachments) == 0 {
		return nil
	}
	args := make([]attachmentArg, 0, len(attachments)+1)
	if message.Original != nil {
		args = append(args, newAttachmentArg(send.OriginalFilename, octetStream, message.Original))
	}
	for _, attachment := range attachments {
		args = append(args, newAttachmentArg(attachment.Filename, sentMIMEType(attachment.MIMEType), attachment.Content))
	}
	return args
}

func newAttachmentArg(filename, mimeType string, content []byte) attachmentArg {
	return attachmentArg{Filename: filename, MimeType: mimeType, Content: base64.StdEncoding.EncodeToString(content)}
}

// CheckOutbound refuses a reply whose resolved To is empty: Google's
// create_draft fills an empty To of a reply draft itself, so the draft would
// not go where the preview shows. A sent reply is refused alike, so the dry
// run refuses what both would.
func (c *Client) CheckOutbound(envelope *send.Envelope) *send.Refusal {
	if envelope.Mode != send.ModeReply || len(envelope.To) > 0 {
		return nil
	}
	return &send.Refusal{
		Code:    "needs_to_recipient",
		Message: `the reply resolves no To recipient, and on backend "mcp" Google fills an empty To of a reply draft itself; name one with --to`,
	}
}

// Send sends message with send_message under the send credential, with
// exactly the resolved recipients and subject. A reply names its thread as
// replyThreadId: Google files it in that thread of the sender's mailbox, but
// send_message sets no In-Reply-To or References. Google's reply tool is not
// used: it needs a read scope the send credential does not hold. A compose or
// forward has no thread; a forward attaches its original as original.eml of
// type octetStream.
func (c *Client) Send(ctx context.Context, message *send.Outbound) (*gmail.SentMessage, error) {
	args := sendMessageArgs{messageArgs: newMessageArgs(message)}
	if message.Envelope.Mode == send.ModeReply {
		if refusal := c.CheckOutbound(message.Envelope); refusal != nil {
			return nil, refusal
		}
		args.ReplyThreadID = message.Envelope.ThreadID
	}
	var sent sentMessage
	if err := c.call(ctx, toolSendMessage, args, &sent); err != nil {
		return nil, err
	}
	return &gmail.SentMessage{ID: sent.ID, ThreadID: sent.ThreadID}, nil
}

// SaveDraft stores message as a new draft with create_draft under the write
// credential. A reply draft names the pinned message as replyToMessageId;
// Google appends the quoted original to its body but sets no In-Reply-To or
// References. A forward draft attaches the original as original.eml of type
// octetStream and has no thread.
func (c *Client) SaveDraft(ctx context.Context, message *send.Outbound) (*send.SavedDraft, error) {
	args := createDraftArgs{messageArgs: newMessageArgs(message)}
	saved := &send.SavedDraft{}
	if message.Envelope.Mode == send.ModeReply {
		if refusal := c.CheckOutbound(message.Envelope); refusal != nil {
			return nil, refusal
		}
		args.ReplyToMessageID = message.Envelope.TargetMessageID
		saved.Warning = replyDraftWarning
	}
	var draft mcpDraft
	if err := c.call(ctx, toolCreateDraft, args, &draft); err != nil {
		return nil, err
	}
	if draft.ID == "" {
		return nil, errors.New("gmail mcp: create_draft answer has no draft id")
	}
	saved.ID = draft.ID
	return saved, nil
}
