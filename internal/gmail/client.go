package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultBaseURL = "https://gmail.googleapis.com"

var ErrStillUnauthorized = errors.New("gmail: still unauthorized after re-minting credentials (check 'mailbox status')")

// Credentials supplies and invalidates Gmail access tokens.
type Credentials interface {
	AccessToken(ctx context.Context) (string, error)
	Invalidate(ctx context.Context) error
}

// ClientConfig supplies credentials for a Gmail client. Read and Account are
// required. Write and Send are optional credential classes.
type ClientConfig struct {
	Read    Credentials
	Write   Credentials
	Send    Credentials
	Account string
}

// Client calls the Gmail REST API.
type Client struct {
	read    Credentials
	write   Credentials
	send    Credentials
	account string
	BaseURL string
	HTTP    *http.Client

	sleep  func(context.Context, time.Duration) error
	jitter func(time.Duration) time.Duration
}

// NewClient constructs a Gmail client.
func NewClient(config ClientConfig) *Client {
	if config.Read == nil {
		panic("gmail: client requires read credentials")
	}
	if config.Account == "" {
		panic("gmail: client requires an account")
	}
	baseURL := defaultBaseURL
	if override := os.Getenv("MAILBOX_GMAIL_BASE_URL"); override != "" {
		baseURL = override
	}
	return &Client{
		read:    config.Read,
		write:   config.Write,
		send:    config.Send,
		account: config.Account,
		BaseURL: baseURL,
		HTTP:    &http.Client{Timeout: 30 * time.Second},
		sleep:   SleepWithContext,
		jitter:  RateLimitJitter,
	}
}

// ListOptions controls a single Gmail threads.list page.
type ListOptions struct {
	Query      string
	LabelIDs   []string
	MaxResults int64
	PageToken  string
}

// WriteFailure is one terminal per-thread write outcome.
type WriteFailure struct {
	ID     string
	Status int
	Reason string
	Err    error
}

// WriteReceipts records confirmed outcomes for a thread write.
type WriteReceipts struct {
	Succeeded []string
	Failed    []WriteFailure
}

// ListThreads returns one page of threads matching opts.
func (c *Client) ListThreads(ctx context.Context, opts ListOptions) (*ThreadList, error) {
	query := url.Values{}
	if opts.MaxResults != 0 {
		query.Set("maxResults", strconv.FormatInt(opts.MaxResults, 10))
	}
	if opts.Query != "" {
		query.Set("q", opts.Query)
	}
	for _, labelID := range opts.LabelIDs {
		query.Add("labelIds", labelID)
	}
	if opts.PageToken != "" {
		query.Set("pageToken", opts.PageToken)
	}

	var threads ThreadList
	if err := c.call(ctx, opThreadsList, nil, query, nil, &threads); err != nil {
		return nil, err
	}
	return &threads, nil
}

// GetThread returns a Gmail thread in format.
func (c *Client) GetThread(ctx context.Context, id, format string) (*Thread, error) {
	var thread Thread
	query := url.Values{"format": {format}}
	if err := c.call(ctx, opThreadsGet, []string{id}, query, nil, &thread); err != nil {
		return nil, err
	}
	return &thread, nil
}

// GetMessage fetches a Gmail message with all metadata headers.
func (c *Client) GetMessage(ctx context.Context, id string) (*Message, error) {
	var message Message
	if err := c.call(ctx, opMessagesGet, []string{id}, url.Values{"format": {"metadata"}}, nil, &message); err != nil {
		return nil, err
	}
	return &message, nil
}

// GetMessageFull fetches a Gmail message with its complete payload part tree.
func (c *Client) GetMessageFull(ctx context.Context, id string) (*Message, error) {
	var message Message
	if err := c.call(ctx, opMessagesGetFull, []string{id}, url.Values{"format": {"full"}}, nil, &message); err != nil {
		return nil, err
	}
	return &message, nil
}

// GetMessageRaw fetches a Gmail message with its complete raw content.
func (c *Client) GetMessageRaw(ctx context.Context, id string) (*Message, error) {
	var message Message
	if err := c.call(ctx, opMessagesGet, []string{id}, url.Values{"format": {"raw"}}, nil, &message); err != nil {
		return nil, err
	}
	return &message, nil
}

// GetThreadsMetadata fetches metadata for ids in Gmail batch requests.
func (c *Client) GetThreadsMetadata(ctx context.Context, ids []string) ([]*Thread, error) {
	return batchFetch[Thread](
		ctx,
		c,
		opThreadsGet,
		ids,
		url.Values{
			"format":          {"metadata"},
			"metadataHeaders": {"From", "To", "Cc", "Subject", "Date", "List-ID"},
		},
		"gmail: decode batch thread metadata",
	)
}

// ModifyThreads adds and removes labels from ids.
func (c *Client) ModifyThreads(ctx context.Context, ids, addLabelIDs, removeLabelIDs []string) error {
	body := modifyThreadRequest{
		AddLabelIDs:    nonNilStrings(addLabelIDs),
		RemoveLabelIDs: nonNilStrings(removeLabelIDs),
	}
	result := c.writeThreads(ctx, opThreadsModify, ids, body)
	if result.single {
		return result.err
	}
	return c.batchScopeMapped(opThreadsModify, receiptsError(result.receipts, result.err))
}

// TrashThreads moves ids to Gmail trash.
func (c *Client) TrashThreads(ctx context.Context, ids []string) error {
	result := c.writeThreads(ctx, opThreadsTrash, ids, nil)
	if result.single {
		return result.err
	}
	return c.batchScopeMapped(opThreadsTrash, receiptsError(result.receipts, result.err))
}

// ModifyThreadsReceipts adds and removes labels and returns per-thread outcomes.
func (c *Client) ModifyThreadsReceipts(ctx context.Context, ids, addLabelIDs, removeLabelIDs []string) (WriteReceipts, error) {
	body := modifyThreadRequest{
		AddLabelIDs:    nonNilStrings(addLabelIDs),
		RemoveLabelIDs: nonNilStrings(removeLabelIDs),
	}
	result := c.writeThreads(ctx, opThreadsModify, ids, body)
	if result.single {
		return c.singleWriteReceipt(result.singleID, result.err)
	}
	return result.receipts, result.err
}

// TrashThreadsReceipts moves ids to Gmail trash and returns per-thread outcomes.
func (c *Client) TrashThreadsReceipts(ctx context.Context, ids []string) (WriteReceipts, error) {
	result := c.writeThreads(ctx, opThreadsTrash, ids, nil)
	if result.single {
		return c.singleWriteReceipt(result.singleID, result.err)
	}
	return result.receipts, result.err
}

// SendMessage sends a base64url-encoded MIME message using the send credentials.
func (c *Client) SendMessage(ctx context.Context, raw []byte, threadID string) (*SentMessage, error) {
	if c.send == nil {
		return nil, errors.New("gmail: client has no send credentials")
	}
	var sent SentMessage
	body := sendMessageRequest{
		Raw:      base64.RawURLEncoding.EncodeToString(raw),
		ThreadID: threadID,
	}
	if err := c.call(ctx, opMessagesSend, nil, nil, body, &sent); err != nil {
		return nil, err
	}
	return &sent, nil
}

// ListLabels returns all labels for the current user.
func (c *Client) ListLabels(ctx context.Context) ([]Label, error) {
	var response struct {
		Labels []Label `json:"labels"`
	}
	if err := c.call(ctx, opLabelsList, nil, nil, nil, &response); err != nil {
		return nil, err
	}
	return response.Labels, nil
}

// GetAttachment returns decoded Gmail attachment bytes.
func (c *Client) GetAttachment(ctx context.Context, messageID, attachmentID string) ([]byte, error) {
	var response struct {
		Data string `json:"data"`
	}
	if err := c.call(ctx, opAttachmentsGet, []string{messageID, attachmentID}, nil, nil, &response); err != nil {
		return nil, err
	}

	data, err := base64.RawURLEncoding.DecodeString(response.Data)
	if err == nil {
		return data, nil
	}
	data, paddedErr := base64.URLEncoding.DecodeString(response.Data)
	if paddedErr != nil {
		return nil, fmt.Errorf("gmail: decode attachment data: %w", paddedErr)
	}
	return data, nil
}

// GetProfile returns the current Gmail profile.
func (c *Client) GetProfile(ctx context.Context) (*Profile, error) {
	var profile Profile
	if err := c.call(ctx, opProfileGet, nil, nil, nil, &profile); err != nil {
		return nil, err
	}
	return &profile, nil
}

// SelfAddresses returns the addresses a message from this account comes
// from: the profile address and the default send-as address, which is what
// Gmail sends from when no From header is set and need not be the profile
// address. Other send-as addresses (often shared or group addresses) are not
// included, so reply-all still addresses them.
func (c *Client) SelfAddresses(ctx context.Context) ([]string, error) {
	profile, err := c.GetProfile(ctx)
	if err != nil {
		return nil, err
	}
	if profile.EmailAddress == "" {
		return nil, fmt.Errorf("gmail profile has no email address")
	}
	var response struct {
		SendAs []struct {
			SendAsEmail string `json:"sendAsEmail"`
			IsDefault   bool   `json:"isDefault"`
		} `json:"sendAs"`
	}
	if err := c.call(ctx, opSendAsList, nil, nil, nil, &response); err != nil {
		return nil, err
	}
	addresses := []string{profile.EmailAddress}
	for _, alias := range response.SendAs {
		if alias.IsDefault && alias.SendAsEmail != "" && !strings.EqualFold(alias.SendAsEmail, profile.EmailAddress) {
			addresses = append(addresses, alias.SendAsEmail)
		}
	}
	return addresses, nil
}

// ResolveThreadID returns id when it names a thread, or its parent thread when it names a message.
func (c *Client) ResolveThreadID(ctx context.Context, id string) (string, error) {
	if _, err := c.GetThread(ctx, id, "minimal"); err == nil {
		return id, nil
	} else if !IsNotFound(err) {
		return "", err
	}

	var message struct {
		ThreadID string `json:"threadId"`
	}
	if err := c.call(ctx, opMessagesGet, []string{id}, url.Values{"format": {"minimal"}}, nil, &message); err != nil {
		if IsNotFound(err) {
			return "", fmt.Errorf("no thread or message with id '%s' in account", id)
		}
		return "", err
	}
	if message.ThreadID == "" {
		return "", fmt.Errorf("gmail: message '%s' response omitted threadId", id)
	}
	return message.ThreadID, nil
}

type modifyThreadRequest struct {
	AddLabelIDs    []string `json:"addLabelIds"`
	RemoveLabelIDs []string `json:"removeLabelIds"`
}
type sendMessageRequest struct {
	Raw      string `json:"raw"`
	ThreadID string `json:"threadId,omitempty"`
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// scopeMapped makes the required Gmail scope available to every surface.
func (c *Client) scopeMapped(err error, scope string) error {
	if err == nil || !IsInsufficientScope(err) {
		return err
	}
	return &ErrInsufficientScope{Account: c.account, Scope: scope, Err: err}
}

// UniqueIDs returns ids without repeats, in first-seen order.
func UniqueIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique
}

type threadWriteResult struct {
	receipts WriteReceipts
	err      error
	singleID string
	single   bool
}

func (c *Client) writeThreads(ctx context.Context, op operation, ids []string, body any) threadWriteResult {
	if len(ids) == 0 {
		return threadWriteResult{}
	}
	ids = UniqueIDs(ids)
	if len(ids) == 1 {
		return threadWriteResult{
			err:      c.call(ctx, op, []string{ids[0]}, nil, body, nil),
			singleID: ids[0],
			single:   true,
		}
	}
	receipts, err := c.batchThreadReceipts(ctx, op, ids, body)
	return threadWriteResult{receipts: receipts, err: err}
}

func (c *Client) batchThreadReceipts(ctx context.Context, op operation, ids []string, body any) (WriteReceipts, error) {
	var receipts WriteReceipts
	for start := 0; start < len(ids); start += maxBatchParts {
		end := min(start+maxBatchParts, len(ids))
		items := make([]batchItem, 0, end-start)
		for _, id := range ids[start:end] {
			items = append(items, batchItem{
				id:     id,
				method: routes[op].method,
				path:   routePath(op, []string{id}),
				body:   body,
			})
		}
		results, failures, err := c.doBatch(ctx, op, items)
		failedIDs := make(map[string]struct{}, len(failures))
		for _, failure := range failures {
			failedIDs[failure.id] = struct{}{}
			receipts.Failed = append(receipts.Failed, writeFailure(failure))
		}
		if err != nil {
			for index, id := range ids[start:end] {
				if _, failed := failedIDs[id]; failed {
					continue
				}
				if index < len(results) && results[index].body != nil {
					receipts.Succeeded = append(receipts.Succeeded, id)
				}
			}
			return receipts, err
		}
		for _, id := range ids[start:end] {
			if _, failed := failedIDs[id]; !failed {
				receipts.Succeeded = append(receipts.Succeeded, id)
			}
		}
	}
	return receipts, nil
}

func writeFailure(failure batchFailure) WriteFailure {
	reason := ""
	var apiErr *APIError
	if errors.As(failure.err, &apiErr) {
		reason = apiErr.Reason
	}
	return WriteFailure{ID: failure.id, Status: failure.status, Reason: reason, Err: failure.err}
}

func (c *Client) singleWriteReceipt(id string, err error) (WriteReceipts, error) {
	if err == nil {
		return WriteReceipts{Succeeded: []string{id}}, nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return WriteReceipts{
			Failed: []WriteFailure{{
				ID:     id,
				Status: apiErr.Status,
				Reason: apiErr.Reason,
				Err:    err,
			}},
		}, nil
	}
	return WriteReceipts{}, err
}

func receiptsError(receipts WriteReceipts, err error) error {
	if err != nil {
		return err
	}
	if len(receipts.Failed) == 0 {
		return nil
	}
	failures := make([]batchFailure, len(receipts.Failed))
	for index, failure := range receipts.Failed {
		failures[index] = batchFailure{id: failure.ID, status: failure.Status, err: failure.Err}
	}
	return newBatchFailure(failures)
}

func (c *Client) do(ctx context.Context, creds Credentials, method, path string, query url.Values, body, out any) error {
	unauthorizedRetries := 0
	rateLimitRetries := 0
	for {
		token, err := creds.AccessToken(ctx)
		if err != nil {
			return err
		}
		req, err := c.newRequest(ctx, method, path, query, body)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			if unauthorizedRetries == 0 {
				unauthorizedRetries++
				if err := creds.Invalidate(ctx); err != nil {
					return err
				}
				continue
			}
			return stillUnauthorizedError()
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			err := decodeAPIError(resp)
			resp.Body.Close()
			if !IsRateLimitError(err) || rateLimitRetries == MaxRateLimitRetries {
				return err
			}
			if err := c.waitForRateLimit(ctx, rateLimitRetries, retryAfter(err)); err != nil {
				return err
			}
			rateLimitRetries++
			continue
		}
		if out == nil {
			resp.Body.Close()
			return nil
		}
		err = json.NewDecoder(resp.Body).Decode(out)
		resp.Body.Close()
		return err
	}
}

// IsStillUnauthorized reports an HTTP 401 outcome that Gmail proved did not
// accept the request.
func IsStillUnauthorized(err error) bool {
	return errors.Is(err, ErrStillUnauthorized)
}

func stillUnauthorizedError() error {
	return ErrStillUnauthorized
}

const (
	// MaxRateLimitRetries is how many times a rate-limited call is retried.
	MaxRateLimitRetries     = 3
	rateLimitRetryBaseDelay = 250 * time.Millisecond
	rateLimitRetryMaxDelay  = rateLimitRetryBaseDelay << (MaxRateLimitRetries - 1)
)

func (c *Client) waitForRateLimit(ctx context.Context, retry int, retryAfter time.Duration) error {
	jitter := c.jitter
	if jitter == nil {
		jitter = RateLimitJitter
	}
	sleep := c.sleep
	if sleep == nil {
		sleep = SleepWithContext
	}
	return sleep(ctx, RateLimitDelay(retry, retryAfter, jitter))
}

// RateLimitDelay returns the wait before rate-limit retry number retry
// (counting from 0): the exponential backoff delay plus jitter(delay), or
// retryAfter when the server asked for longer.
func RateLimitDelay(retry int, retryAfter time.Duration, jitter func(time.Duration) time.Duration) time.Duration {
	delay := rateLimitRetryBaseDelay << retry
	if retryAfter > delay {
		return retryAfter
	}
	return delay + jitter(delay)
}

func retryAfter(err error) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.retryAfter
	}
	return 0
}

// RateLimitJitter returns a random duration in [0, delay).
func RateLimitJitter(delay time.Duration) time.Duration {
	return time.Duration(rand.Int64N(int64(delay)))
}

// SleepWithContext waits for delay, or returns ctx's error if ctx ends first.
func SleepWithContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) endpoint(path string, query url.Values) (string, error) {
	base, err := url.Parse(c.BaseURL)
	if err != nil {
		return "", fmt.Errorf("gmail: parse base URL: %w", err)
	}
	base.Path = strings.TrimRight(base.Path, "/") + path
	base.RawQuery = query.Encode()
	return base.String(), nil
}

func (c *Client) newRequest(ctx context.Context, method, path string, query url.Values, body any) (*http.Request, error) {
	endpoint, err := c.endpoint(path, query)
	if err != nil {
		return nil, err
	}

	var requestBody *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		requestBody = bytes.NewReader(encoded)
	} else {
		requestBody = bytes.NewReader(nil)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, requestBody)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}
