package send

// NewTargetHeaders returns the target's decoded, unfolded header values.
func NewTargetHeaders(message interface{ Header(string) string }) *TargetHeaders {
	return &TargetHeaders{
		From:       message.Header("From"),
		ReplyTo:    message.Header("Reply-To"),
		To:         message.Header("To"),
		Cc:         message.Header("Cc"),
		Subject:    message.Header("Subject"),
		MessageID:  message.Header("Message-ID"),
		References: message.Header("References"),
	}
}

// OriginalFilename names the part a forward attaches its complete original
// as. OriginalMIMEType is that part's type in the MIME message the REST
// backend sends; the Gmail MCP backend attaches the same bytes under another
// type, since Google's tools refuse message/rfc822.
const (
	OriginalFilename = "original.eml"
	OriginalMIMEType = "message/rfc822"
)

// Outbound is a resolved message ready for a backend. The REST backend sends
// MIME, the exact message the size cap measured; the Gmail MCP backend sends
// the envelope's fields, HTML, and the attached parts as tool arguments.
type Outbound struct {
	Envelope *Envelope
	// MIME is the RFC 5322 message FinalizeOutbound builds and measures.
	MIME []byte
	// HTML is Envelope.Body rendered as MIME's text/html alternative.
	HTML string
	// Original is a forward's complete original message.
	Original []byte
	// ThreadID is the Gmail thread the REST backend files the message or
	// draft in.
	ThreadID string
}

// FinalizeOutbound builds the outbound MIME message for a backend, checks its
// exact size, and keeps the rendered HTML and the forward original with it.
// ThreadID starts as the envelope's.
func FinalizeOutbound(envelope *Envelope, original []byte) (*Outbound, *Refusal, error) {
	message, html, err := buildMIME(envelope, original, "")
	if err != nil {
		return nil, nil, err
	}
	if refusal := OutboundSizeRefusal(message, envelope.Attachments); refusal != nil {
		return nil, refusal, nil
	}
	return &Outbound{Envelope: envelope, MIME: message, HTML: html, Original: original, ThreadID: envelope.ThreadID}, nil, nil
}

// SavedDraft is the draft a backend stored for an Outbound.
type SavedDraft struct {
	ID string
	// Warning tells the person how the stored draft differs from the preview.
	Warning string
}
