// Package gmailmcp calls Google's Gmail MCP server and returns the internal
// gmail package's types, so the CLI renders both backends through one path.
package gmailmcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/mailbox/internal/gmail"
)

const (
	defaultEndpoint = "https://gmailmcp.googleapis.com/mcp/v1"
	// maxPageSize is the largest pageSize search_threads and list_drafts accept.
	maxPageSize = 50
)

// ClientConfig supplies a Gmail MCP client: the REST client's credential
// classes and account, plus the account's own addresses (the server has no
// profile or send-as tool) and the request-cost recorder.
type ClientConfig struct {
	gmail.ClientConfig
	Addresses []string
	Usage     UsageRecorder
}

// Client calls Google's Gmail MCP server.
type Client struct {
	read       gmail.Credentials
	write      gmail.Credentials
	send       gmail.Credentials
	account    string
	addresses  []string
	usage      UsageRecorder
	endpoint   string
	httpClient *http.Client

	now    func() time.Time
	sleep  func(context.Context, time.Duration) error
	jitter func(time.Duration) time.Duration
	nextID atomic.Int64

	mu sync.Mutex
	// listed and listedDrafts keep what a listing returned, and minimal what
	// get_thread MINIMAL returned, so the metadata lookups that follow cost no
	// further requests.
	listed       map[string]*gmail.Thread
	minimal      map[string]*gmail.Thread
	listedDrafts map[string]*gmail.Draft
}

// NewClient constructs a Gmail MCP client. Read, Account, Addresses, and
// Usage are required. MAILBOX_GMAIL_MCP_URL overrides the endpoint.
func NewClient(config ClientConfig) *Client {
	if config.Read == nil {
		panic("gmailmcp: client requires read credentials")
	}
	if config.Account == "" {
		panic("gmailmcp: client requires an account")
	}
	if len(config.Addresses) == 0 {
		panic("gmailmcp: client requires the account's addresses")
	}
	if config.Usage == nil {
		panic("gmailmcp: client requires a usage recorder")
	}
	endpoint := defaultEndpoint
	if override := os.Getenv("MAILBOX_GMAIL_MCP_URL"); override != "" {
		endpoint = override
	}
	return &Client{
		read:         config.Read,
		write:        config.Write,
		send:         config.Send,
		account:      config.Account,
		addresses:    slices.Clone(config.Addresses),
		usage:        config.Usage,
		endpoint:     endpoint,
		httpClient:   &http.Client{Timeout: 60 * time.Second},
		now:          time.Now,
		sleep:        gmail.SleepWithContext,
		jitter:       gmail.RateLimitJitter,
		listed:       make(map[string]*gmail.Thread),
		minimal:      make(map[string]*gmail.Thread),
		listedDrafts: make(map[string]*gmail.Draft),
	}
}

type searchThreadsArgs struct {
	Query     string `json:"query,omitempty"`
	PageSize  int64  `json:"pageSize"`
	PageToken string `json:"pageToken,omitempty"`
	View      string `json:"view"`
}

type searchThreadsOutput struct {
	Threads       []mcpThread `json:"threads"`
	NextPageToken string      `json:"nextPageToken"`
}

// ListThreads lists threads with search_threads, paging pageSize ≤ 50 until
// opts.MaxResults threads arrive or the results end. NextPageToken is set
// when more results remain.
func (c *Client) ListThreads(ctx context.Context, opts gmail.ListOptions) (*gmail.ThreadList, error) {
	query, err := listQuery(opts)
	if err != nil {
		return nil, err
	}
	want := opts.MaxResults
	if want <= 0 {
		want = maxPageSize
	}
	list := &gmail.ThreadList{Threads: []*gmail.Thread{}}
	token := opts.PageToken
	for int64(len(list.Threads)) < want {
		var page searchThreadsOutput
		args := searchThreadsArgs{
			Query:     query,
			PageSize:  min(maxPageSize, want-int64(len(list.Threads))),
			PageToken: token,
			View:      "THREAD_VIEW_MINIMAL",
		}
		if err := c.call(ctx, toolSearchThreads, args, &page); err != nil {
			return nil, err
		}
		c.mu.Lock()
		for _, listed := range page.Threads {
			thread := toThread(listed, "")
			c.listed[thread.ID] = thread
			list.Threads = append(list.Threads, thread)
		}
		c.mu.Unlock()
		token = page.NextPageToken
		if token == "" {
			break
		}
	}
	list.NextPageToken = token
	return list, nil
}

// labelSearchTerms maps the system label IDs a listing may require to the
// Gmail search operators search_threads understands.
var labelSearchTerms = map[string]string{
	"INBOX":     "in:inbox",
	"UNREAD":    "is:unread",
	"STARRED":   "is:starred",
	"IMPORTANT": "is:important",
	"SENT":      "in:sent",
	"DRAFT":     "in:draft",
	"TRASH":     "in:trash",
	"SPAM":      "in:spam",
}

// listQuery builds the search_threads query for a REST-shaped listing: each
// required label becomes its search operator, followed by the query.
func listQuery(opts gmail.ListOptions) (string, error) {
	terms := make([]string, 0, len(opts.LabelIDs)+1)
	for _, labelID := range opts.LabelIDs {
		term, ok := labelSearchTerms[labelID]
		if !ok {
			return "", fmt.Errorf("gmail mcp: listing by label %q is not supported on backend \"mcp\"", labelID)
		}
		terms = append(terms, term)
	}
	if opts.Query != "" {
		if len(terms) == 0 {
			return opts.Query, nil
		}
		terms = append(terms, "("+opts.Query+")")
	}
	return strings.Join(terms, " "), nil
}

// GetThreadsMetadata returns ids' threads in order. Threads the latest
// listing returned cost no request; any other thread is fetched with
// get_thread MINIMAL.
func (c *Client) GetThreadsMetadata(ctx context.Context, ids []string) ([]*gmail.Thread, error) {
	threads := make([]*gmail.Thread, 0, len(ids))
	for _, id := range ids {
		c.mu.Lock()
		thread := c.listed[id]
		c.mu.Unlock()
		if thread == nil {
			var err error
			if thread, err = c.GetThread(ctx, id, "minimal"); err != nil {
				return nil, err
			}
		}
		threads = append(threads, thread)
	}
	return threads, nil
}

type getThreadArgs struct {
	ThreadID      string `json:"threadId"`
	MessageFormat string `json:"messageFormat"`
}

// GetThread fetches a thread with get_thread: format "full" maps to
// FULL_CONTENT, and every other format to MINIMAL. A MINIMAL result is kept
// for the client's life, so fetching it again costs no request.
func (c *Client) GetThread(ctx context.Context, id, format string) (*gmail.Thread, error) {
	if format == "full" {
		return c.getThread(ctx, id, "FULL_CONTENT")
	}
	c.mu.Lock()
	cached := c.minimal[id]
	c.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	thread, err := c.getThread(ctx, id, "MINIMAL")
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.minimal[id] = thread
	c.mu.Unlock()
	return thread, nil
}

func (c *Client) getThread(ctx context.Context, id, messageFormat string) (*gmail.Thread, error) {
	var thread mcpThread
	if err := c.call(ctx, toolGetThread, getThreadArgs{ThreadID: id, MessageFormat: messageFormat}, &thread); err != nil {
		return nil, err
	}
	return toThread(thread, id), nil
}

type getMessageArgs struct {
	MessageID     string `json:"messageId"`
	MessageFormat string `json:"messageFormat"`
}

func (c *Client) getMessage(ctx context.Context, id, format string) (*gmail.Message, error) {
	var message mcpMessage
	if err := c.call(ctx, toolGetMessage, getMessageArgs{MessageID: id, MessageFormat: format}, &message); err != nil {
		return nil, err
	}
	if message.ID == "" {
		message.ID = id
	}
	return toMessage(message, ""), nil
}

// GetMessage fetches a message's raw form with get_message RAW and returns it
// with every header of that form, so a reply resolves its recipients and rule
// R6 as on REST. Google gives the raw form only of a body-only message; for
// any other GetMessage returns a *RawUnavailableError.
func (c *Client) GetMessage(ctx context.Context, id string) (*gmail.Message, error) {
	return c.getRawMessage(ctx, id)
}

// GetMessageFull fetches a message with get_message FULL_CONTENT.
func (c *Client) GetMessageFull(ctx context.Context, id string) (*gmail.Message, error) {
	return c.getMessage(ctx, id, "FULL_CONTENT")
}

// GetMessageRaw fetches a message's raw form, as GetMessage does.
func (c *Client) GetMessageRaw(ctx context.Context, id string) (*gmail.Message, error) {
	return c.getRawMessage(ctx, id)
}

func (c *Client) getRawMessage(ctx context.Context, id string) (*gmail.Message, error) {
	var message mcpMessage
	if err := c.call(ctx, toolGetMessage, getMessageArgs{MessageID: id, MessageFormat: "RAW"}, &message); err != nil {
		if rawRefused(err) {
			return nil, &RawUnavailableError{MessageID: id, Err: err}
		}
		return nil, err
	}
	if message.ID == "" {
		message.ID = id
	}
	converted, err := rawMessage(message)
	if errors.Is(err, errNoRawForm) {
		return nil, &RawUnavailableError{MessageID: id, Err: err}
	}
	return converted, err
}

// rawRefused reports Google's refusal of a RAW read of a message or draft
// with attachments or other non-body parts: an invalid-argument tool error,
// or one without Google's structured detail, whose message names the RAW
// format. Any other failure, such as a malformed id or a missing scope, is no
// such refusal.
func rawRefused(err error) bool {
	var failure *ToolError
	return errors.As(err, &failure) &&
		(failure.Code == 0 || failure.Code == http.StatusBadRequest) &&
		strings.Contains(failure.Message, "RAW")
}

// ResolveThreadID returns id when it names a thread, or its parent thread
// when it names a message (get_thread, then get_message METADATA_ONLY).
func (c *Client) ResolveThreadID(ctx context.Context, id string) (string, error) {
	_, err := c.GetThread(ctx, id, "minimal")
	if err == nil {
		return id, nil
	}
	if !mayNameMessage(err) {
		return "", err
	}
	message, err := c.getMessage(ctx, id, "METADATA_ONLY")
	if notFound(err) {
		return "", fmt.Errorf("no thread or message with id '%s' in account", id)
	}
	if err != nil {
		return "", fmt.Errorf("resolve id '%s' to a thread: %w", id, err)
	}
	if message.ThreadID == "" {
		return "", fmt.Errorf("gmail mcp: message '%s' response omitted threadId", id)
	}
	return message.ThreadID, nil
}

// mayNameMessage reports a get_thread failure after which the id may still
// name a message: Google's not-found or invalid-argument code, or a tool
// error without structured detail.
func mayNameMessage(err error) bool {
	var failure *ToolError
	if !errors.As(err, &failure) {
		return gmail.IsNotFound(err)
	}
	switch failure.Code {
	case 0, http.StatusBadRequest, http.StatusNotFound:
		return true
	}
	return false
}

// notFound reports Google's answer that a lookup names no such resource: code
// 404, or a tool error without Google's structured detail whose message says
// so, as "Requested entity was not found." does.
func notFound(err error) bool {
	if gmail.IsNotFound(err) {
		return true
	}
	var failure *ToolError
	return errors.As(err, &failure) && failure.Code == 0 && strings.Contains(strings.ToLower(failure.Message), "not found")
}

// ListLabels returns every label from list_labels.
func (c *Client) ListLabels(ctx context.Context) ([]gmail.Label, error) {
	var output struct {
		Labels []mcpLabel `json:"labels"`
	}
	if err := c.call(ctx, toolListLabels, nil, &output); err != nil {
		return nil, err
	}
	labels := make([]gmail.Label, len(output.Labels))
	for index, label := range output.Labels {
		labels[index] = toLabel(label)
	}
	return labels, nil
}

type labelThreadArgs struct {
	ThreadID string   `json:"threadId"`
	LabelIDs []string `json:"labelIds"`
}

// ModifyThreads adds and removes label IDs on ids.
func (c *Client) ModifyThreads(ctx context.Context, ids, addLabelIDs, removeLabelIDs []string) error {
	receipts, err := c.ModifyThreadsReceipts(ctx, ids, addLabelIDs, removeLabelIDs)
	if err != nil {
		return err
	}
	if len(receipts.Failed) == 0 {
		return nil
	}
	if len(receipts.Failed) == 1 && len(receipts.Succeeded) == 0 {
		return receipts.Failed[0].Err
	}
	return &writeFailuresError{failures: receipts.Failed}
}

// labelChange is one label_thread or unlabel_thread call a thread write makes.
type labelChange struct {
	tool   string
	labels []string
}

// ModifyThreadsReceipts adds labels with one label_thread call and removes
// labels with one unlabel_thread call per thread, and returns per-thread
// outcomes. A failure Google reports for one thread is that thread's
// receipt; a failure that would repeat for every thread (credentials,
// scope, approval, transport) stops the write and is returned.
func (c *Client) ModifyThreadsReceipts(ctx context.Context, ids, addLabelIDs, removeLabelIDs []string) (gmail.WriteReceipts, error) {
	changes := make([]labelChange, 0, 2)
	if len(addLabelIDs) > 0 {
		changes = append(changes, labelChange{toolLabelThread, addLabelIDs})
	}
	if len(removeLabelIDs) > 0 {
		changes = append(changes, labelChange{toolUnlabelThread, removeLabelIDs})
	}
	var receipts gmail.WriteReceipts
	for _, id := range gmail.UniqueIDs(ids) {
		err := c.modifyThread(ctx, id, changes)
		if err == nil {
			receipts.Succeeded = append(receipts.Succeeded, id)
			continue
		}
		failure, ok := threadFailure(id, err)
		if !ok {
			return receipts, err
		}
		receipts.Failed = append(receipts.Failed, failure)
	}
	return receipts, nil
}

func (c *Client) modifyThread(ctx context.Context, id string, changes []labelChange) error {
	for _, change := range changes {
		if err := c.call(ctx, change.tool, labelThreadArgs{ThreadID: id, LabelIDs: change.labels}, nil); err != nil {
			return err
		}
	}
	return nil
}

// threadFailure classifies err as one thread's write failure when Google
// answered for that thread alone: a tool error, or an HTTP 4xx other than
// missing scope or rate limiting. Anything else would repeat for every thread.
func threadFailure(id string, err error) (gmail.WriteFailure, bool) {
	if gmail.IsInsufficientScope(err) {
		return gmail.WriteFailure{}, false
	}
	var failure *ToolError
	if errors.As(err, &failure) {
		if failure.Reason == "AdminPolicyBlock" {
			return gmail.WriteFailure{}, false
		}
		reason := failure.Reason
		if reason == "" {
			reason = failure.Status
		}
		return gmail.WriteFailure{ID: id, Status: failure.Code, Reason: reason, Err: err}, true
	}
	var apiErr *gmail.APIError
	if errors.As(err, &apiErr) && apiErr.Status >= http.StatusBadRequest && apiErr.Status < http.StatusInternalServerError && apiErr.Status != http.StatusTooManyRequests {
		return gmail.WriteFailure{ID: id, Status: apiErr.Status, Reason: apiErr.Reason, Err: err}, true
	}
	return gmail.WriteFailure{}, false
}

// TrashThreads refuses without a request: trash_thread asks a person to
// approve every call.
func (c *Client) TrashThreads(context.Context, []string) error {
	return ErrTrashUnavailable
}

// TrashThreadsReceipts refuses without a request: trash_thread asks a person
// to approve every call.
func (c *Client) TrashThreadsReceipts(context.Context, []string) (gmail.WriteReceipts, error) {
	return gmail.WriteReceipts{}, ErrTrashUnavailable
}

// GetAttachment refuses without a request: the server has no attachment
// download tool.
func (c *Client) GetAttachment(context.Context, string, string) ([]byte, error) {
	return nil, ErrAttachmentUnavailable
}

// SelfAddresses returns the account's configured addresses; the server has
// no profile or send-as tool.
func (c *Client) SelfAddresses(context.Context) ([]string, error) {
	return slices.Clone(c.addresses), nil
}

// DeleteDraft refuses without a request: no Gmail MCP tool deletes a draft.
func (c *Client) DeleteDraft(context.Context, string) error {
	return ErrDraftDeleteUnavailable
}

type listDraftsArgs struct {
	PageSize  int64  `json:"pageSize"`
	PageToken string `json:"pageToken,omitempty"`
	View      string `json:"view"`
}

// ListDrafts lists up to max drafts with list_drafts DRAFT_VIEW_FULL, paging
// pageSize ≤ 50.
func (c *Client) ListDrafts(ctx context.Context, max int64) ([]*gmail.Draft, error) {
	if max <= 0 {
		max = maxPageSize
	}
	drafts := make([]*gmail.Draft, 0, min(max, maxPageSize))
	token := ""
	for int64(len(drafts)) < max {
		var page struct {
			Drafts        []mcpDraft `json:"drafts"`
			NextPageToken string     `json:"nextPageToken"`
		}
		args := listDraftsArgs{
			PageSize:  min(maxPageSize, max-int64(len(drafts))),
			PageToken: token,
			View:      "DRAFT_VIEW_FULL",
		}
		if err := c.call(ctx, toolListDrafts, args, &page); err != nil {
			return nil, err
		}
		c.mu.Lock()
		for _, listed := range page.Drafts {
			draft := toDraft(listed, "")
			c.listedDrafts[draft.ID] = draft
			drafts = append(drafts, draft)
		}
		c.mu.Unlock()
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	return drafts, nil
}

type getDraftArgs struct {
	DraftID       string `json:"draftId"`
	MessageFormat string `json:"messageFormat"`
}

// GetDraft fetches a draft with get_draft. Format "metadata" or "minimal"
// maps to MINIMAL. Format "full" reads the draft's raw form, whose headers
// include In-Reply-To and References; Google gives it only for a body-only
// draft, so for any other draft GetDraft reads FULL_CONTENT and sets
// UnreadParts, since the draft may hold attachments no tool returns. Any other
// format maps to FULL_CONTENT.
func (c *Client) GetDraft(ctx context.Context, id, format string) (*gmail.Draft, error) {
	switch format {
	case "metadata", "minimal":
		return c.getDraft(ctx, id, "MINIMAL")
	case "full":
		var raw mcpDraft
		err := c.call(ctx, toolGetDraft, getDraftArgs{DraftID: id, MessageFormat: "RAW"}, &raw)
		if err == nil {
			draft, convertErr := rawDraft(raw, id)
			if !errors.Is(convertErr, errNoRawForm) {
				return draft, convertErr
			}
		} else if !rawRefused(err) {
			return nil, err
		}
		draft, err := c.getDraft(ctx, id, "FULL_CONTENT")
		if err != nil {
			return nil, err
		}
		draft.UnreadParts = true
		return draft, nil
	}
	return c.getDraft(ctx, id, "FULL_CONTENT")
}

func (c *Client) getDraft(ctx context.Context, id, format string) (*gmail.Draft, error) {
	var draft mcpDraft
	if err := c.call(ctx, toolGetDraft, getDraftArgs{DraftID: id, MessageFormat: format}, &draft); err != nil {
		return nil, err
	}
	return toDraft(draft, id), nil
}

// GetDraftsMetadata returns ids' drafts in order. Drafts the latest listing
// returned cost no request; any other draft is fetched with get_draft.
func (c *Client) GetDraftsMetadata(ctx context.Context, ids []string) ([]*gmail.Draft, error) {
	drafts := make([]*gmail.Draft, 0, len(ids))
	for _, id := range ids {
		c.mu.Lock()
		draft := c.listedDrafts[id]
		c.mu.Unlock()
		if draft == nil {
			var err error
			if draft, err = c.getDraft(ctx, id, "FULL_CONTENT"); err != nil {
				return nil, err
			}
		}
		drafts = append(drafts, draft)
	}
	return drafts, nil
}
