package gmailmcp

import (
	"errors"
	"fmt"

	"github.com/sjawhar/mailbox/internal/gmail"
)

// credClass names the credential slot a tool is allowed to use.
type credClass uint8

const (
	classRead credClass = iota
	classWrite
	classSend
)

// Gmail MCP tool names mailbox calls.
const (
	toolSearchThreads = "search_threads"
	toolGetThread     = "get_thread"
	toolGetMessage    = "get_message"
	toolListLabels    = "list_labels"
	toolLabelThread   = "label_thread"
	toolUnlabelThread = "unlabel_thread"
	toolListDrafts    = "list_drafts"
	toolGetDraft      = "get_draft"
	toolCreateDraft   = "create_draft"
	toolSendMessage   = "send_message"
)

type toolSpec struct {
	class credClass
	scope string // Gmail scope named in insufficient-scope errors
	// cost is the tool's daily request cost counted in the usage file.
	cost int
	// idempotent tools are retried after an HTTP 5xx answer; a rate-limited
	// (429) call is retried either way because Google did not run it.
	idempotent bool
}

// tools is the ONE allowlist of Gmail MCP tools mailbox may call. It owns
// each tool's credential class and request cost, so a method cannot pair a
// tool with another class. trash_thread is deliberately absent: it asks a
// person to approve every call. forward is absent too: it needs gmail.modify,
// which the send class does not hold. reply is absent as well: it needs a
// read scope the send class does not hold, so a reply goes with send_message.
// Neither send_message nor create_draft is retried after an HTTP 5xx answer:
// Google may have sent the message or stored the draft.
var tools = map[string]toolSpec{
	toolSearchThreads: {classRead, "gmail.readonly", 10, true},
	toolGetThread:     {classRead, "gmail.readonly", 1, true},
	toolGetMessage:    {classRead, "gmail.readonly", 1, true},
	toolListLabels:    {classRead, "gmail.readonly", 1, true},
	toolListDrafts:    {classRead, "gmail.readonly", 10, true},
	toolGetDraft:      {classRead, "gmail.readonly", 1, true},
	toolLabelThread:   {classWrite, "gmail.modify", 1, true},
	toolUnlabelThread: {classWrite, "gmail.modify", 1, true},
	toolCreateDraft:   {classWrite, "gmail.modify", 1, false},
	toolSendMessage:   {classSend, "gmail.send", 1, false},
}

func (c *Client) credentials(class credClass) (gmail.Credentials, error) {
	switch class {
	case classRead:
		return c.read, nil
	case classWrite:
		if c.write == nil {
			return nil, errors.New("gmail mcp: client has no write credentials")
		}
		return c.write, nil
	case classSend:
		if c.send == nil {
			return nil, errors.New("gmail mcp: client has no send credentials")
		}
		return c.send, nil
	}
	return nil, fmt.Errorf("gmail mcp: unknown credential class %d", class)
}
