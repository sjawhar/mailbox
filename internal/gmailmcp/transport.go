package gmailmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sjawhar/mailbox/internal/gmail"
)

const (
	protocolVersion  = "2026-07-28"
	maxResponseBytes = 64 << 20
	maxErrorBytes    = 64 << 10
)

type rpcRequest struct {
	JSONRPC string     `json:"jsonrpc"`
	ID      int64      `json:"id"`
	Method  string     `json:"method"`
	Params  callParams `json:"params"`
}

type callParams struct {
	Name      string      `json:"name"`
	Arguments any         `json:"arguments"`
	Meta      requestMeta `json:"_meta"`
}

// requestMeta is sent on every call: the transport is stateless, so nothing
// declared on an earlier request is retained.
type requestMeta struct {
	ProtocolVersion    string             `json:"io.modelcontextprotocol/protocolVersion"`
	ClientInfo         clientInfo         `json:"io.modelcontextprotocol/clientInfo"`
	ClientCapabilities clientCapabilities `json:"io.modelcontextprotocol/clientCapabilities"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// clientCapabilities declares form elicitation so Google answers a call that
// needs approval with input_required rather than a -32021 error. mailbox then
// refuses the call; it never answers the prompt.
type clientCapabilities struct {
	Elicitation struct {
		Form struct{} `json:"form"`
	} `json:"elicitation"`
}

type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result *toolResult     `json:"result"`
	Error  *rpcErrorBody   `json:"error"`
}

type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolResult struct {
	ResultType        string          `json:"resultType"`
	IsError           bool            `json:"isError"`
	Content           []contentBlock  `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	Meta              struct {
		GoogleError *googleError `json:"google.com/error"`
	} `json:"_meta"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type googleError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
	Errors  []struct {
		Reason string `json:"reason"`
	} `json:"errors"`
	Details []struct {
		Reason string `json:"reason"`
	} `json:"details"`
}

func (e *googleError) reason() string {
	for _, detail := range e.Details {
		if detail.Reason != "" {
			return detail.Reason
		}
	}
	for _, item := range e.Errors {
		if item.Reason != "" {
			return item.Reason
		}
	}
	return ""
}

// call resolves tool through the allowlist and makes the tool call, decoding
// the tool's output object into out (when out is non-nil).
func (c *Client) call(ctx context.Context, tool string, args, out any) error {
	spec, ok := tools[tool]
	if !ok {
		return fmt.Errorf("gmail mcp: tool %q is not allowlisted", tool)
	}
	creds, err := c.credentials(spec.class)
	if err != nil {
		return err
	}
	err = c.do(ctx, creds, tool, spec, args, out)
	if err != nil && gmail.IsInsufficientScope(err) {
		return &gmail.ErrInsufficientScope{Account: c.account, Scope: spec.scope, Err: err}
	}
	return err
}

// do sends one POST per attempt. Each attempt adds the tool's cost to the
// usage file before it is sent, so a failed or timed-out call still counts.
func (c *Client) do(ctx context.Context, creds gmail.Credentials, tool string, spec toolSpec, args, out any) error {
	if args == nil {
		args = struct{}{}
	}
	unauthorizedRetries := 0
	retries := 0
	for {
		token, err := creds.AccessToken(ctx)
		if err != nil {
			return err
		}
		id := c.nextID.Add(1)
		req, err := c.newRequest(ctx, token, id, tool, args)
		if err != nil {
			return err
		}
		if err := c.usage.Add(c.account, spec.cost, c.now()); err != nil {
			return fmt.Errorf("gmail mcp: record request usage: %w", err)
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			drainAndClose(resp)
			if unauthorizedRetries == 0 {
				unauthorizedRetries++
				if err := creds.Invalidate(ctx); err != nil {
					return err
				}
				continue
			}
			return gmail.ErrStillUnauthorized
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			httpErr := decodeHTTPError(resp)
			wait := gmail.RetryAfterDuration(resp.Header.Get("Retry-After"))
			drainAndClose(resp)
			if !retryable(httpErr, spec) || retries == gmail.MaxRateLimitRetries {
				return httpErr
			}
			if err := c.waitForRetry(ctx, retries, wait); err != nil {
				return err
			}
			retries++
			continue
		}
		payload, err := readResponse(resp, id)
		drainAndClose(resp)
		if err != nil {
			return fmt.Errorf("gmail mcp: %s: %w", tool, err)
		}
		return decodeResult(tool, payload, out)
	}
}

func (c *Client) newRequest(ctx context.Context, token string, id int64, tool string, args any) (*http.Request, error) {
	body, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  "tools/call",
		Params: callParams{
			Name:      tool,
			Arguments: args,
			Meta: requestMeta{
				ProtocolVersion: protocolVersion,
				ClientInfo:      clientInfo{Name: "mailbox", Version: clientVersion()},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("gmail mcp: encode %s request: %w", tool, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("gmail mcp: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", protocolVersion)
	// Google's MCP servers refuse a call without these headers: HTTP 400,
	// JSON-RPC error -32020 ("Header missing" or "Header mismatch").
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", tool)
	return req, nil
}

func drainAndClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBytes))
	_ = resp.Body.Close()
}

// readResponse returns the JSON-RPC response answering id, from a JSON body
// or from the event of a text/event-stream body that responseEvent selects.
func readResponse(resp *http.Response, id int64) (*rpcResponse, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxResponseBytes)
	}
	if isEventStream(resp.Header.Get("Content-Type")) {
		event, ok := responseEvent(body, id)
		if !ok {
			return nil, errors.New("event stream ended without a JSON-RPC response to the request")
		}
		body = event
	}
	var payload rpcResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode JSON-RPC response: %w", err)
	}
	return &payload, nil
}

// responseEvent returns the data of the first server-sent event in body that
// is a JSON-RPC response to request id. It skips every other event: one with
// empty data, such as the priming event a server may send first; data that is
// not a JSON object; a notification or server request, which carries no
// result or error; and a response that names no id or another id.
func responseEvent(body []byte, id int64) ([]byte, bool) {
	for _, data := range eventData(body) {
		var message struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal([]byte(data), &message) != nil || (isNull(message.Result) && isNull(message.Error)) || !answers(message.ID, id) {
			continue
		}
		return []byte(data), true
	}
	return nil, false
}

// isNull reports an absent or null JSON member.
func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

func isEventStream(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.EqualFold(mediaType, "text/event-stream")
}

// eventData returns each server-sent event's data, joining an event's data
// lines with newlines.
func eventData(body []byte) []string {
	var events []string
	var data []string
	flush := func() {
		if len(data) > 0 {
			events = append(events, strings.Join(data, "\n"))
			data = data[:0]
		}
	}
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			flush()
			continue
		}
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	flush()
	return events
}

// answers reports whether a response id names request id.
func answers(raw json.RawMessage, id int64) bool {
	return strings.Trim(strings.TrimSpace(string(raw)), `"`) == strconv.FormatInt(id, 10)
}

func decodeResult(tool string, payload *rpcResponse, out any) error {
	if payload.Error != nil {
		return &RPCError{Tool: tool, Code: payload.Error.Code, Message: summarize(payload.Error.Message)}
	}
	result := payload.Result
	if result == nil {
		return fmt.Errorf("gmail mcp: %s: response has neither result nor error", tool)
	}
	switch result.ResultType {
	case "", "complete":
	case "input_required":
		return approvalRefusal(tool)
	default:
		return fmt.Errorf("gmail mcp: %s: unsupported resultType %q", tool, result.ResultType)
	}
	if result.IsError {
		return toolError(tool, result)
	}
	if out == nil {
		return nil
	}
	data := []byte(result.StructuredContent)
	if len(data) == 0 || string(data) == "null" {
		data = []byte(firstText(result.Content))
		if len(bytes.TrimSpace(data)) == 0 {
			data = []byte("{}")
		}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("gmail mcp: %s: decode tool output: %w", tool, err)
	}
	return nil
}

func toolError(tool string, result *toolResult) *ToolError {
	failure := &ToolError{Tool: tool, Message: summarize(allText(result.Content))}
	if google := result.Meta.GoogleError; google != nil {
		failure.Code = google.Code
		failure.Status = google.Status
		failure.Reason = google.reason()
		if failure.Message == "" {
			failure.Message = summarize(google.Message)
		}
	}
	if failure.Message == "" {
		failure.Message = "no error message"
	}
	return failure
}

func firstText(content []contentBlock) string {
	for _, block := range content {
		if block.Type == "" || block.Type == "text" {
			return block.Text
		}
	}
	return ""
}

func allText(content []contentBlock) string {
	texts := make([]string, 0, len(content))
	for _, block := range content {
		if (block.Type == "" || block.Type == "text") && strings.TrimSpace(block.Text) != "" {
			texts = append(texts, strings.TrimSpace(block.Text))
		}
	}
	return strings.Join(texts, " ")
}

// httpErrorBody covers the bodies Google sends with a non-2xx status: a
// Google API error object, a JSON-RPC error (with the jsonrpc member), or a
// JSON-RPC tool result.
type httpErrorBody struct {
	JSONRPC string       `json:"jsonrpc"`
	Error   *googleError `json:"error"`
	Result  *toolResult  `json:"result"`
}

// decodeHTTPError maps a non-2xx answer to *gmail.APIError, so the CLI's
// insufficient-scope and not-found checks apply to both backends. An
// event-stream answer is read from the event errorEvent selects.
func decodeHTTPError(resp *http.Response) error {
	apiErr := &gmail.APIError{Status: resp.StatusCode}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	var decoded httpErrorBody
	var ok bool
	if isEventStream(resp.Header.Get("Content-Type")) {
		decoded, ok = errorEvent(raw)
	} else {
		ok = json.Unmarshal(raw, &decoded) == nil
	}
	if ok {
		switch {
		case decoded.Error != nil:
			apiErr.Message = decoded.Error.Message
			if decoded.JSONRPC != "" {
				// A JSON-RPC error code, such as -32020 for a missing
				// Mcp-Method header, is no HTTP status: keep it in the message.
				apiErr.Message = fmt.Sprintf("JSON-RPC error %d: %s", decoded.Error.Code, decoded.Error.Message)
			}
			apiErr.Reason = decoded.Error.reason()
			if apiErr.Reason == "" && resp.StatusCode == http.StatusForbidden {
				apiErr.Reason = decoded.Error.Status
			}
		case decoded.Result != nil:
			apiErr.Message = allText(decoded.Result.Content)
			if google := decoded.Result.Meta.GoogleError; google != nil {
				apiErr.Reason = google.reason()
				if apiErr.Message == "" {
					apiErr.Message = google.Message
				}
			}
		}
	} else if text := strings.TrimSpace(string(raw)); text != "" {
		apiErr.Message = text
	}
	apiErr.Message = summarize(apiErr.Message)
	if apiErr.Message == "" {
		apiErr.Message = http.StatusText(resp.StatusCode)
	}
	return apiErr
}

// errorEvent decodes the first server-sent event in body that carries an
// error or a result. It needs no id: the HTTP status ties the body to the
// request, and Google's error object and its bare tool result name none. It
// skips an event with empty data, such as a priming event; data that does not
// decode as an error body; and a notification, which carries neither.
func errorEvent(body []byte) (httpErrorBody, bool) {
	for _, data := range eventData(body) {
		var decoded httpErrorBody
		if json.Unmarshal([]byte(data), &decoded) == nil && (decoded.Error != nil || decoded.Result != nil) {
			return decoded, true
		}
	}
	return httpErrorBody{}, false
}

func retryable(err error, spec toolSpec) bool {
	if gmail.IsRateLimitError(err) {
		return true
	}
	var apiErr *gmail.APIError
	return spec.idempotent && errors.As(err, &apiErr) && apiErr.Status >= http.StatusInternalServerError
}

func (c *Client) waitForRetry(ctx context.Context, retry int, retryAfter time.Duration) error {
	return c.sleep(ctx, gmail.RateLimitDelay(retry, retryAfter, c.jitter))
}
