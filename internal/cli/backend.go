package cli

import (
	"context"

	"github.com/sjawhar/mailbox/internal/auth"
	"github.com/sjawhar/mailbox/internal/gmail"
	"github.com/sjawhar/mailbox/internal/gmailmcp"
	"github.com/sjawhar/mailbox/internal/send"
)

// gmailClient holds the Gmail calls the one-shot commands make. The REST
// client (restClient) and the Gmail MCP client (*gmailmcp.Client) both
// implement it, so rendering, filters, refs, send resolution, and output stay
// one code path.
type gmailClient interface {
	ListThreads(ctx context.Context, opts gmail.ListOptions) (*gmail.ThreadList, error)
	GetThreadsMetadata(ctx context.Context, ids []string) ([]*gmail.Thread, error)
	GetThread(ctx context.Context, id, format string) (*gmail.Thread, error)
	// GetMessage returns a message with the headers a reply or forward
	// resolves from. The MCP backend reads them from the raw form and
	// returns *gmailmcp.RawUnavailableError when Google gives none.
	GetMessage(ctx context.Context, id string) (*gmail.Message, error)
	GetMessageFull(ctx context.Context, id string) (*gmail.Message, error)
	GetMessageRaw(ctx context.Context, id string) (*gmail.Message, error)
	ResolveThreadID(ctx context.Context, id string) (string, error)
	ListLabels(ctx context.Context) ([]gmail.Label, error)
	ModifyThreads(ctx context.Context, ids, addLabelIDs, removeLabelIDs []string) error
	ModifyThreadsReceipts(ctx context.Context, ids, addLabelIDs, removeLabelIDs []string) (gmail.WriteReceipts, error)
	TrashThreads(ctx context.Context, ids []string) error
	TrashThreadsReceipts(ctx context.Context, ids []string) (gmail.WriteReceipts, error)
	GetAttachment(ctx context.Context, messageID, attachmentID string) ([]byte, error)
	SelfAddresses(ctx context.Context) ([]string, error)
	// CheckOutbound refuses a resolved envelope the backend cannot send as
	// the preview shows it, before any preview or send.
	CheckOutbound(envelope *send.Envelope) *send.Refusal
	// PrepareOutbound fits a resolved envelope, attachments included, to the
	// message Send sends or SaveDraft stores, before its preview, and returns
	// how that message differs from the REST one, or "".
	PrepareOutbound(envelope *send.Envelope) string
	// Send sends a finalized message under the send credential.
	Send(ctx context.Context, message *send.Outbound) (*gmail.SentMessage, error)
	ListDrafts(ctx context.Context, max int64) ([]*gmail.Draft, error)
	GetDraft(ctx context.Context, id, format string) (*gmail.Draft, error)
	GetDraftsMetadata(ctx context.Context, ids []string) ([]*gmail.Draft, error)
	// SaveDraft stores a finalized message as a new draft under the write
	// credential.
	SaveDraft(ctx context.Context, message *send.Outbound) (*send.SavedDraft, error)
	DeleteDraft(ctx context.Context, id string) error
}

var (
	_ gmailClient = restClient{}
	_ gmailClient = (*gmailmcp.Client)(nil)
)

// restClient adapts the REST client to gmailClient: it sends and stores the
// exact MIME message the size cap measured.
type restClient struct{ *gmail.Client }

func (c restClient) Send(ctx context.Context, message *send.Outbound) (*gmail.SentMessage, error) {
	return c.SendMessage(ctx, message.MIME, message.ThreadID)
}

func (c restClient) SaveDraft(ctx context.Context, message *send.Outbound) (*send.SavedDraft, error) {
	draft, err := c.CreateDraft(ctx, message.MIME, message.ThreadID)
	if err != nil {
		return nil, err
	}
	return &send.SavedDraft{ID: draft.ID}, nil
}

// CheckOutbound accepts every envelope: the REST backend sends the message
// the preview shows.
func (restClient) CheckOutbound(*send.Envelope) *send.Refusal {
	return nil
}

// PrepareOutbound leaves every envelope as resolved: the REST backend sends
// and stores its MIME message, headers included.
func (restClient) PrepareOutbound(*send.Envelope) string {
	return ""
}

// newGmailClient builds the client for acct's configured backend from the
// credential classes in config.
func newGmailClient(acct *auth.AccountConfig, config gmail.ClientConfig) gmailClient {
	if acct.Backend == auth.BackendMCP {
		return gmailmcp.NewClient(gmailmcp.ClientConfig{
			ClientConfig: config,
			Addresses:    acct.Addresses,
			Usage:        &gmailmcp.Usage{},
		})
	}
	return restClient{gmail.NewClient(config)}
}

// refuseOnMCP ends a command or mode the MCP backend cannot serve, before any
// credential is acquired or request sent, with error code errorCode and
// refusal's message. It reports refused=true with the exit code when the
// command must stop, including when the account does not resolve.
func (cc *cmdCtx) refuseOnMCP(errorCode string, refusal *gmailmcp.RefusalError) (code int, refused bool) {
	acct, code := cc.resolveAccount()
	if code != 0 {
		return code, true
	}
	if acct.Backend != auth.BackendMCP {
		return 0, false
	}
	return cc.commandError(acct.Name, nil, auth.ClassRead, errorCode, refusal.Error()), true
}
