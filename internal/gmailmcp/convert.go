package gmailmcp

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sjawhar/mailbox/internal/gmail"
)

// flexInt decodes an integer Google sends either as a JSON number or, for
// int64 fields, as a JSON string.
type flexInt int64

func (value *flexInt) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	if text == "" || text == "null" {
		*value = 0
		return nil
	}
	parsed, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fmt.Errorf("decode integer %s: %w", data, err)
	}
	*value = flexInt(parsed)
	return nil
}

type mcpMessage struct {
	ID                  string               `json:"id"`
	ThreadID            string               `json:"threadId"`
	Snippet             string               `json:"snippet"`
	Subject             string               `json:"subject"`
	Sender              string               `json:"sender"`
	ToRecipients        []string             `json:"toRecipients"`
	CcRecipients        []string             `json:"ccRecipients"`
	BccRecipients       []string             `json:"bccRecipients"`
	Date                string               `json:"date"`
	InternalDate        flexInt              `json:"internalDate"`
	PlaintextBody       string               `json:"plaintextBody"`
	HTMLBody            string               `json:"htmlBody"`
	Attachments         []mcpAttachment      `json:"attachments"`
	AttachmentIDs       []string             `json:"attachmentIds"`
	LabelIDs            []string             `json:"labelIds"`
	SizeEstimate        flexInt              `json:"sizeEstimate"`
	AddressDisplayNames []addressDisplayName `json:"addressDisplayNames"`
	Raw                 string               `json:"raw"`
}

type mcpAttachment struct {
	ID       string `json:"id"`
	MimeType string `json:"mimeType"`
	Filename string `json:"filename"`
	PartID   string `json:"partId"`
}

type addressDisplayName struct {
	EmailAddress string `json:"emailAddress"`
	DisplayName  string `json:"displayName"`
}

type mcpThread struct {
	ID       string       `json:"id"`
	Messages []mcpMessage `json:"messages"`
}

type mcpDraft struct {
	ID            string   `json:"id"`
	MessageID     string   `json:"messageId"`
	ThreadID      string   `json:"threadId"`
	Subject       string   `json:"subject"`
	Sender        string   `json:"sender"`
	ToRecipients  []string `json:"toRecipients"`
	CcRecipients  []string `json:"ccRecipients"`
	BccRecipients []string `json:"bccRecipients"`
	Date          string   `json:"date"`
	PlaintextBody string   `json:"plaintextBody"`
	HTMLBody      string   `json:"htmlBody"`
	Snippet       string   `json:"snippet"`
	LabelIDs      []string `json:"labelIds"`
	Raw           string   `json:"raw"`
}

type mcpLabel struct {
	LabelID   string `json:"labelId"`
	Name      string `json:"name"`
	LabelType string `json:"labelType"`
}

func toThread(thread mcpThread, fallbackID string) *gmail.Thread {
	converted := &gmail.Thread{ID: thread.ID, Messages: make([]*gmail.Message, 0, len(thread.Messages))}
	if converted.ID == "" {
		converted.ID = fallbackID
	}
	for _, message := range thread.Messages {
		converted.Messages = append(converted.Messages, toMessage(message, converted.ID))
	}
	if newest := gmail.LatestMessage(converted); newest != nil {
		converted.Snippet = newest.Snippet
	}
	return converted
}

func toDraft(draft mcpDraft, fallbackID string) *gmail.Draft {
	id := draft.ID
	if id == "" {
		id = fallbackID
	}
	return &gmail.Draft{ID: id, Message: toMessage(mcpMessage{
		ID:            draft.MessageID,
		ThreadID:      draft.ThreadID,
		Snippet:       draft.Snippet,
		Subject:       draft.Subject,
		Sender:        draft.Sender,
		ToRecipients:  draft.ToRecipients,
		CcRecipients:  draft.CcRecipients,
		BccRecipients: draft.BccRecipients,
		Date:          draft.Date,
		PlaintextBody: draft.PlaintextBody,
		HTMLBody:      draft.HTMLBody,
		LabelIDs:      draft.LabelIDs,
	}, draft.ThreadID)}
}

func toLabel(label mcpLabel) gmail.Label {
	return gmail.Label{ID: label.LabelID, Name: label.Name, Type: strings.ToLower(label.LabelType)}
}

// toMessage synthesizes the Gmail REST message shape the CLI renders: RFC 5322
// From, To, Cc, Bcc, Subject, and Date headers; text/plain and text/html body
// parts; and one part per attachment carrying its attachment ID.
func toMessage(message mcpMessage, threadID string) *gmail.Message {
	converted := &gmail.Message{
		ID:           message.ID,
		ThreadID:     message.ThreadID,
		LabelIDs:     message.LabelIDs,
		Snippet:      message.Snippet,
		SizeEstimate: int64(message.SizeEstimate),
	}
	if converted.ThreadID == "" {
		converted.ThreadID = threadID
	}
	sent, hasDate := messageTime(message.InternalDate, message.Date)
	if hasDate {
		converted.InternalDate = sent.UnixMilli()
	}

	names := make(map[string]string, len(message.AddressDisplayNames))
	for _, entry := range message.AddressDisplayNames {
		if entry.DisplayName != "" {
			names[strings.ToLower(entry.EmailAddress)] = entry.DisplayName
		}
	}
	var headers []gmail.Header
	addHeader := func(name, value string) {
		if value != "" {
			headers = append(headers, gmail.Header{Name: name, Value: value})
		}
	}
	addHeader("From", formatAddresses([]string{message.Sender}, names))
	addHeader("To", formatAddresses(message.ToRecipients, names))
	addHeader("Cc", formatAddresses(message.CcRecipients, names))
	addHeader("Bcc", formatAddresses(message.BccRecipients, names))
	addHeader("Subject", message.Subject)
	if hasDate {
		addHeader("Date", sent.Format(time.RFC1123Z))
	}

	converted.Payload = &gmail.MessagePart{
		MimeType: "multipart/mixed",
		Headers:  headers,
		Body:     &gmail.PartBody{},
		Parts:    bodyParts(message),
	}
	return converted
}

func bodyParts(message mcpMessage) []*gmail.MessagePart {
	var parts []*gmail.MessagePart
	addText := func(mimeType, body string) {
		if body == "" {
			return
		}
		parts = append(parts, &gmail.MessagePart{
			PartID:   strconv.Itoa(len(parts)),
			MimeType: mimeType,
			Headers:  []gmail.Header{{Name: "Content-Type", Value: mimeType + "; charset=UTF-8"}},
			Body:     &gmail.PartBody{Size: int64(len(body)), Data: base64.RawURLEncoding.EncodeToString([]byte(body))},
		})
	}
	addText("text/plain", message.PlaintextBody)
	addText("text/html", message.HTMLBody)

	listed := make(map[string]bool, len(message.Attachments))
	addAttachment := func(attachment mcpAttachment) {
		partID := attachment.PartID
		if partID == "" {
			partID = strconv.Itoa(len(parts))
		}
		parts = append(parts, &gmail.MessagePart{
			PartID:   partID,
			MimeType: attachment.MimeType,
			Filename: attachment.Filename,
			Body:     &gmail.PartBody{AttachmentID: attachment.ID},
		})
	}
	for _, attachment := range message.Attachments {
		if attachment.ID == "" {
			continue
		}
		listed[attachment.ID] = true
		addAttachment(attachment)
	}
	for _, id := range message.AttachmentIDs {
		if id != "" && !listed[id] {
			listed[id] = true
			addAttachment(mcpAttachment{ID: id, MimeType: "application/octet-stream"})
		}
	}
	return parts
}

// messageTime prefers internalDate (epoch milliseconds), which Gmail sorts
// by, and falls back to the RFC 3339 date.
func messageTime(internalDate flexInt, date string) (time.Time, bool) {
	if internalDate > 0 {
		return time.UnixMilli(int64(internalDate)).UTC(), true
	}
	if parsed, err := time.Parse(time.RFC3339, date); err == nil {
		return parsed.UTC(), true
	}
	return time.Time{}, false
}

// formatAddresses renders addresses as an RFC 5322 address list, adding each
// display name Google reported.
func formatAddresses(addresses []string, names map[string]string) string {
	formatted := make([]string, 0, len(addresses))
	for _, address := range addresses {
		address = strings.TrimSpace(address)
		if address == "" {
			continue
		}
		formatted = append(formatted, formatAddress(address, names[strings.ToLower(address)]))
	}
	return strings.Join(formatted, ", ")
}

func formatAddress(address, name string) string {
	if name == "" {
		return address
	}
	if isPhrase(name) {
		return name + " <" + address + ">"
	}
	return (&mail.Address{Name: name, Address: address}).String()
}

// isPhrase reports whether name is printable ASCII atext and spaces, which an
// RFC 5322 display name may carry without quoting.
func isPhrase(name string) bool {
	if strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == ' ':
		case strings.ContainsRune("!#$%&'*+-/=?^_`{|}~", r):
		default:
			return false
		}
	}
	return true
}

// errNoRawForm marks a RAW answer that carried no raw form.
var errNoRawForm = errors.New("the answer carried no raw form")

// decodeRaw returns a raw form's bytes and its base64url text, which
// gmail.Message.RawBytes reads. Google's schema types raw as a plain string,
// so base64url, base64, and the literal message are all accepted: a literal
// message is never valid base64, since its header lines hold ':' and spaces.
func decodeRaw(value string) ([]byte, string, error) {
	if value == "" {
		return nil, "", errNoRawForm
	}
	if raw, err := (&gmail.Message{Raw: value}).RawBytes(); err == nil {
		return raw, value, nil
	}
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(value); err != nil {
			raw = []byte(value)
		}
	}
	return raw, base64.RawURLEncoding.EncodeToString(raw), nil
}

// rawMessage converts a RAW get_message answer to the REST shape: Raw in
// base64url, and the raw form's headers as the payload headers that
// recipient resolution reads.
func rawMessage(message mcpMessage) (*gmail.Message, error) {
	raw, encoded, err := decodeRaw(message.Raw)
	if err != nil {
		return nil, err
	}
	parsed, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("gmail mcp: parse the raw form of message %s: %w", message.ID, err)
	}
	header := textproto.MIMEHeader(parsed.Header)
	return &gmail.Message{
		ID:           message.ID,
		ThreadID:     message.ThreadID,
		LabelIDs:     message.LabelIDs,
		Snippet:      message.Snippet,
		InternalDate: rawTime(message.InternalDate, message.Date, parsed.Header),
		SizeEstimate: int64(message.SizeEstimate),
		Payload:      &gmail.MessagePart{MimeType: rawMediaType(header), Headers: rawHeaders(header), Body: &gmail.PartBody{}},
		Raw:          encoded,
	}, nil
}

// rawDraft converts a RAW get_draft answer to the REST shape: its message
// carries the raw form's headers and body parts, which draft resume reads.
func rawDraft(draft mcpDraft, fallbackID string) (*gmail.Draft, error) {
	id := draft.ID
	if id == "" {
		id = fallbackID
	}
	raw, encoded, err := decodeRaw(draft.Raw)
	if err != nil {
		return nil, err
	}
	parsed, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("gmail mcp: parse the raw form of draft %s: %w", id, err)
	}
	payload, err := rawPart(textproto.MIMEHeader(parsed.Header), parsed.Body, "")
	if err != nil {
		return nil, fmt.Errorf("gmail mcp: parse the raw form of draft %s: %w", id, err)
	}
	return &gmail.Draft{ID: id, Message: &gmail.Message{
		ID:           draft.MessageID,
		ThreadID:     draft.ThreadID,
		LabelIDs:     draft.LabelIDs,
		Snippet:      draft.Snippet,
		InternalDate: rawTime(0, draft.Date, parsed.Header),
		Payload:      payload,
		Raw:          encoded,
	}}, nil
}

// rawPart parses one part of a body-only raw form into the REST payload
// shape: a multipart's children in order, or a leaf's decoded bytes.
func rawPart(header textproto.MIMEHeader, body io.Reader, partID string) (*gmail.MessagePart, error) {
	part := &gmail.MessagePart{PartID: partID, MimeType: rawMediaType(header), Headers: rawHeaders(header), Body: &gmail.PartBody{}}
	if strings.HasPrefix(part.MimeType, "multipart/") {
		_, params, _ := mime.ParseMediaType(header.Get("Content-Type"))
		reader := multipart.NewReader(body, params["boundary"])
		for index := 0; ; index++ {
			child, err := reader.NextRawPart()
			if errors.Is(err, io.EOF) {
				return part, nil
			}
			if err != nil {
				return nil, fmt.Errorf("read MIME part: %w", err)
			}
			childID := strconv.Itoa(index)
			if partID != "" {
				childID = partID + "." + childID
			}
			converted, err := rawPart(child.Header, child, childID)
			if err != nil {
				return nil, err
			}
			part.Parts = append(part.Parts, converted)
		}
	}
	switch strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding"))) {
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, fmt.Errorf("decode MIME part: %w", err)
	}
	if _, params, err := mime.ParseMediaType(header.Get("Content-Disposition")); err == nil {
		part.Filename = params["filename"]
	}
	part.Body = &gmail.PartBody{Size: int64(len(data)), Data: base64.RawURLEncoding.EncodeToString(data)}
	return part, nil
}

// rawMediaType returns a part's media type, text/plain when it has none
// (RFC 2045 §5.2).
func rawMediaType(header textproto.MIMEHeader) string {
	mediaType, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil {
		return "text/plain"
	}
	return mediaType
}

// rawHeaders lists header's fields sorted by name, each name's values in
// their order in the raw form.
func rawHeaders(header textproto.MIMEHeader) []gmail.Header {
	names := make([]string, 0, len(header))
	count := 0
	for name, values := range header {
		names = append(names, name)
		count += len(values)
	}
	slices.Sort(names)
	headers := make([]gmail.Header, 0, count)
	for _, name := range names {
		for _, value := range header[name] {
			headers = append(headers, gmail.Header{Name: name, Value: value})
		}
	}
	return headers
}

// rawTime returns a raw form's time in epoch milliseconds: Google's
// internalDate or date when the answer has one, else the Date header.
func rawTime(internalDate flexInt, date string, header mail.Header) int64 {
	if sent, ok := messageTime(internalDate, date); ok {
		return sent.UnixMilli()
	}
	if sent, err := header.Date(); err == nil {
		return sent.UnixMilli()
	}
	return 0
}
