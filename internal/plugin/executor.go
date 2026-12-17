// Non-stream and stream execution paths (FR-005/FR-006/FR-007, arch §4/§5
// steps 5-8): resolve the public model ID against the catalog snapshot,
// translate the inbound payload to the record's upstream protocol, call
// upstream through the host HTTP callbacks, and translate back to the
// client protocol. Request authentication is selected by CPA.

package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/chatstream"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"cpa-credential-qwen/internal/adapter/chatcompletions"
	"cpa-credential-qwen/internal/adapter/shared"
	"cpa-credential-qwen/internal/catalog"
	"cpa-credential-qwen/internal/config"
	"cpa-credential-qwen/internal/errclass"
)

// executorRequest mirrors rpcExecutorRequest: the SDK embeds
// pluginapi.ExecutorRequest untagged, so its fields marshal under Go field
// names ("Model", "SourceFormat", "OriginalRequest", "Stream"). StreamID is
// the DOWNSTREAM host-allocated id for executor.execute_stream emissions;
// ids returned by DoStream are UPSTREAM and never interchangeable (§4).
type executorRequest struct {
	pluginapi.ExecutorRequest
	InternalStreaming bool   `json:"internal_streaming,omitempty"`
	StreamID          string `json:"stream_id,omitempty"`
	HostCallbackID    string `json:"host_callback_id,omitempty"`
}

// resolvedExecution carries everything both execution paths need after
// model/key resolution succeeded.
type resolvedExecution struct {
	cfg   config.Config
	rec   catalog.ModelRecord
	key   string
	tools shared.ResponseTools
}

// resolveExecution resolves the requested model against the snapshot and
// extracts the key selected by CPA. A non-nil second return is a ready-made
// failure envelope.
func (m *Manager) resolveExecution(req executorRequest) (*resolvedExecution, []byte) {
	m.mu.RLock()
	cfg, mgr := m.cfg, m.mgr
	m.mu.RUnlock()
	req.SourceFormat = normalizeSourceFormat(req.SourceFormat)
	if (req.SourceFormat == "openai" && !cfg.Protocols.ChatCompletions) || (req.SourceFormat == "claude" && !cfg.Protocols.Messages) {
		return nil, classEnvelope(&errclass.Error{Class: errclass.ClassUnsupported, Message: "client protocol disabled by config"})
	}
	if req.SourceFormat != "openai" && req.SourceFormat != "claude" {
		return nil, classEnvelope(&errclass.Error{Class: errclass.ClassUnsupported, Message: "unsupported client format"})
	}
	if req.AuthProvider != ProviderID {
		return nil, classEnvelope(&errclass.Error{Class: errclass.ClassAuth, Message: "selected auth provider is not qwen"})
	}
	sel, err := resolveSelection(req.AuthID, req.AuthAttributes, req.AuthMetadata, req.StorageJSON, cfg)
	if err != nil {
		return nil, classEnvelope(&errclass.Error{Class: errclass.ClassAuth, Message: err.Error()})
	}
	// Resolve the catalog address BEFORE replacing the base URL, so the
	// operator-configured endpoint only ever applies to its own record.
	endpoint, endpointErr := catalogEndpoint(sel, cfg)
	var rec catalog.ModelRecord
	var found bool
	if endpointErr == nil && req.Model != "" {
		if selected := m.peekSelectedCatalog(sel, endpoint); selected != nil {
			rec, found = selected.Lookup(req.Model)
		}
	}
	// Keep the provider snapshot fallback for legacy installs. Qwen Cloud
	// connections require their own endpoint's catalog when the URLs differ.
	legacyCatalogMatches := sel.BaseURL == cfg.BaseURL ||
		!config.IsQwenCloudTokenPlanHost(sel.BaseURL) && !config.IsQwenCloudTokenPlanHost(cfg.BaseURL)
	if !found && providerGlobalsAllowed(cfg) && legacyCatalogMatches && mgr != nil && req.Model != "" {
		rec, found = mgr.Lookup(req.Model)
	}
	// Eviction must not make a still-registered selection unroutable: rebuild
	// that selection's own snapshot (bounded, same credential, same endpoint).
	if !found && endpointErr == nil && req.Model != "" {
		selected, _ := m.selectedCatalog(context.Background(), sel, endpoint, req.HostCallbackID, selectedCatalogEnsure, cfg)
		if selected != nil {
			rec, found = selected.Lookup(req.Model)
		}
	}
	if !found {
		return nil, classEnvelope(&errclass.Error{
			Class:      errclass.ClassInvalidModel,
			Message:    "model not in the selected credential's catalog",
			StatusCode: http.StatusNotFound,
		})
	}
	cfg.BaseURL = sel.BaseURL
	return &resolvedExecution{cfg: cfg, rec: rec, key: sel.Key, tools: *shared.NewResponseTools()}, nil
}

// An attempt deadline does not imply that the caller has stopped waiting.
// The stream-start context is no longer authoritative after headers arrive.
func inferenceFailure(ctx context.Context, err error) *errclass.Error {
	failure := errclass.FromNetwork(err)
	switch {
	case errors.Is(err, chatstream.ErrIdle), errors.Is(err, context.DeadlineExceeded),
		ctx.Err() == context.DeadlineExceeded && !errors.Is(err, chatstream.ErrWire) && !errors.Is(err, io.ErrUnexpectedEOF):
		failure.StatusCode = http.StatusGatewayTimeout
		failure.Message = "inference attempt exceeded request-timeout"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, chatstream.ErrWire):
		failure.StatusCode = http.StatusBadGateway
	}
	return failure
}

// handleExecute implements executor.execute (non-stream). Stream-flagged
// requests are routed to the stream path instead of rejected.
func (m *Manager) handleExecute(request []byte) ([]byte, error) {
	var req executorRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return ErrEnvelope("invalid_request", "malformed executor request body"), nil
	}
	debugTrace("executor invoked model_present=%t source_format_present=%t stream=%t original_body_%s payload_%s", req.Model != "", req.SourceFormat != "", req.Stream, debugBodyMeta(req.OriginalRequest), debugBodyMeta(req.Payload))
	req.SourceFormat = normalizeSourceFormat(req.SourceFormat)
	if req.Stream {
		return m.executeStream(req)
	}
	res, failEnv := m.resolveExecution(req)
	if res == nil {
		return failEnv, nil
	}
	upstreamBody, eErr := buildUpstreamRequest(res.rec.Protocol, res.rec.UpstreamID, req.SourceFormat, req.OriginalRequest, res.rec.Thinking, &res.tools)
	if eErr != nil {
		return executionErrorEnvelope(eErr, res), nil
	}

	url := catalog.JoinUpstreamURL(res.cfg.BaseURL, res.rec.EndpointPath)
	debugTrace("executor resolved route_present=%t url_present=%t key_count=%d", res.rec.Protocol != "", url != "", len(res.cfg.APIKeys))
	debugTrace("executor sending non-stream url_present=%t body_len=%d", url != "", len(upstreamBody))
	protocol := chatstream.Chat
	plan := chatstream.PluginRoute{
		HostCallbackID: req.HostCallbackID, Negotiated: req.InternalStreaming,
		Endpoint: url, Model: res.rec.UpstreamID, Source: req.SourceFormat, Protocol: protocol,
		Original: req.OriginalRequest, Body: upstreamBody, Legacy: res.cfg.AggregateChatModels, Idle: res.cfg.RequestTimeout,
	}.Resolve(m.bridge.callWithTimeout)
	ctx, cancel := plan.Context(context.WithValue(context.Background(), inferenceCallbackContextKey{}, req.HostCallbackID))
	defer cancel()
	resp, err := chatstream.Execute(ctx, m.bridge, pluginapi.HTTPRequest{
		Method:  http.MethodPost,
		URL:     url,
		Headers: upstreamAuthHeaders(res.key),
		Body:    plan.Body,
	}, plan.Aggregate, protocol, plan.Idle, res.cfg.MaxResponseBytes)
	if chatstream.LocalFailure(err) {
		return classEnvelope(errclass.Translation(err.Error())), nil
	}
	if err != nil {
		debugTrace("executor non-stream network_error_present=%t", err != nil)
		return executionErrorEnvelope(inferenceFailure(ctx, err), res), nil
	}
	debugTrace("executor received non-stream status=%d body_len=%d", resp.StatusCode, len(resp.Body))
	if resp.StatusCode >= 400 {
		return executionErrorEnvelope(withTransientRetryAfter(shared.UpstreamStatusError(resp.StatusCode, resp.Body), resp.Headers), res), nil
	}
	// Parse/envelope guard only; true OOM prevention belongs to the host transport's byte cap.
	if int64(len(resp.Body)) > res.cfg.MaxResponseBytes {
		return classEnvelope(errclass.Translation("response exceeds max-response-bytes")), nil
	}
	converted, eErr := convertNonStream(res.rec.Protocol, req.SourceFormat, resp.StatusCode, resp.Body, &res.tools)
	if eErr != nil {
		return executionErrorEnvelope(eErr, res), nil
	}
	return okEnvelope(pluginapi.ExecutorResponse{Payload: converted, Headers: resp.Headers}), nil
}

func buildUpstreamRequest(route catalog.Route, upstreamModel, sourceFormat string, sourceBody []byte, ts *pluginapi.ThinkingSupport, tools ...*shared.ResponseTools) ([]byte, *errclass.Error) {
	if route != catalog.RouteChatCompletions {
		return nil, errclass.Translation("unsupported upstream route")
	}
	return chatcompletions.BuildRequest(upstreamModel, sourceFormat, sourceBody, ts, tools...)
}

func upstreamAuthHeaders(key string) http.Header {
	h := chatcompletions.AuthHeaders(key)
	h.Set("Content-Type", "application/json")
	return h
}

// CPA v8 uses short names; canonical public names are accepted at the boundary.
func normalizeSourceFormat(format string) string {
	switch format {
	case "openai.chat_completions":
		return "openai"
	case "anthropic.messages":
		return "claude"
	}
	return format
}

// convertNonStream routes one upstream response to its adapter's uniform
// translator: every adapter owns status classification (>=400 → §7
// classified errors), native passthrough, and cross-format conversion for
// all client formats.
func convertNonStream(route catalog.Route, sourceFormat string, status int, body []byte, tools ...*shared.ResponseTools) ([]byte, *errclass.Error) {
	switch route {
	case catalog.RouteChatCompletions:
		return chatcompletions.ConvertNonStreamResponse(sourceFormat, status, body, tools...)
	}
	return nil, errclass.Translation("unsupported route")
}

// classEnvelope renders a classified failure as the wire error envelope.
// ToEnvelopeError redacts and propagates Retryable, HTTPStatus, and a
// positive transient Retry-After.
func classEnvelope(e *errclass.Error) []byte {
	wire := errclass.ToEnvelopeError(e)
	out, _ := json.Marshal(pluginabi.Envelope{OK: false, Error: &wire})
	return out
}

// streamConverter is the common shape of the three adapters' stream
// converters: feed one upstream SSE chunk, get translated client events.
type streamConverter interface {
	Feed(chunk []byte) (events [][]byte, done bool, eErr *errclass.Error)
}

func newStreamConverter(route catalog.Route, sourceFormat string, tools ...*shared.ResponseTools) streamConverter {
	return chatcompletions.NewStreamConverter(sourceFormat, tools...)
}

// handleExecuteStream implements executor.execute_stream (FR-006, §7).
// It decodes once and delegates to executeStream so a stream-flagged
// request arriving via executor.execute is never parsed twice.
func (m *Manager) handleExecuteStream(request []byte) ([]byte, error) {
	var req executorRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return ErrEnvelope("invalid_request", "malformed executor request body"), nil
	}
	debugTrace("executor stream invoked model_present=%t source_format_present=%t stream=%t original_body_%s payload_%s", req.Model != "", req.SourceFormat != "", req.Stream, debugBodyMeta(req.OriginalRequest), debugBodyMeta(req.Payload))
	return m.executeStream(req)
}

// executeStream runs the already-decoded stream execution: pre-first-byte errors
// (invalid request, unroutable model, upstream HTTP >=400) return immediately as
// error envelopes so CPA can failover pre-emission.
// On success (upstream HTTP 200 OK), the reading and emitting pump loop runs in
// a background goroutine and executeStream returns okEnvelope immediately so the
// host can start draining chunks to the downstream client without buffer deadlocks.
func (m *Manager) executeStream(req executorRequest) ([]byte, error) {
	req.SourceFormat = normalizeSourceFormat(req.SourceFormat)
	if req.StreamID == "" {
		return ErrEnvelope("invalid_request", "downstream stream id is required"), nil
	}
	res, failEnv := m.resolveExecution(req)
	if res == nil {
		return failEnv, nil
	}
	upstreamBody, eErr := buildUpstreamRequest(res.rec.Protocol, res.rec.UpstreamID, req.SourceFormat, req.OriginalRequest, res.rec.Thinking, &res.tools)
	if eErr != nil {
		return executionErrorEnvelope(eErr, res), nil
	}

	// The executor RPC is authoritative even if OriginalRequest omitted stream.
	var streamBody map[string]json.RawMessage
	if json.Unmarshal(upstreamBody, &streamBody) != nil || streamBody == nil {
		return classEnvelope(errclass.Translation("invalid translated stream request")), nil
	}
	streamBody["stream"] = json.RawMessage("true")
	upstreamBody, _ = json.Marshal(streamBody)

	url := catalog.JoinUpstreamURL(res.cfg.BaseURL, res.rec.EndpointPath)
	debugTrace("executor sending stream url_present=%t body_len=%d", url != "", len(upstreamBody))
	plan := chatstream.PluginRoute{
		HostCallbackID: req.HostCallbackID, Negotiated: req.InternalStreaming, Native: true,
		Endpoint: url, Model: res.rec.UpstreamID, Source: req.SourceFormat, Protocol: chatstream.Chat,
		Original: req.OriginalRequest, Body: upstreamBody, Legacy: res.cfg.AggregateChatModels, Idle: res.cfg.RequestTimeout,
	}.Resolve(m.bridge.callWithTimeout)
	ctx, cancel := plan.Context(context.WithValue(context.Background(), inferenceCallbackContextKey{}, req.HostCallbackID))
	defer cancel()
	started := time.Now()
	st, headers, id, err := m.bridge.DoStream(ctx, pluginapi.HTTPRequest{
		Method:  http.MethodPost,
		URL:     url,
		Headers: upstreamAuthHeaders(res.key),
		Body:    upstreamBody,
	})
	debugTrace("executor stream DoStream status=%d upstream_id_present=%t error_present=%t", st, id != "", err != nil)
	if err != nil {
		return executionErrorEnvelope(inferenceFailure(ctx, err), res), nil
	}
	if st >= 400 {
		var body []byte
		if id != "" {
			watchdog := time.AfterFunc(plan.Idle, func() {
				_ = m.bridge.StreamClose(id)
			})
			body, _, _, _ = m.bridge.StreamRead(id)
			watchdog.Stop()
			_ = m.bridge.StreamClose(id)
		}
		return executionErrorEnvelope(withTransientRetryAfter(shared.UpstreamStatusError(st, body), headers), res), nil
	}

	if st < 200 || st >= 300 || id == "" {
		if id != "" {
			_ = m.bridge.StreamClose(id)
		}
		return classEnvelope(errclass.Translation("invalid upstream stream response")), nil
	}

	downID := req.StreamID
	if m.bridge != nil {
		m.bridge.inFlight.Add(1)
	}
	go func() {
		if m.bridge != nil {
			defer m.bridge.inFlight.Done()
		}
		m.pumpStream(downID, id, res, req.SourceFormat, started, plan.Idle)
	}()
	return okEnvelope(struct{}{}), nil
}

func (m *Manager) pumpStream(downID, upstreamID string, res *resolvedExecution, sourceFormat string, started time.Time, idle time.Duration) {
	var upOnce, downOnce sync.Once
	closeUpstream := func() { upOnce.Do(func() { _ = m.bridge.StreamClose(upstreamID) }) }
	closeStreams := func(msg string) {
		closeUpstream()
		downOnce.Do(func() { _ = m.bridge.StreamCloseDownstream(downID, msg) })
	}
	defer closeStreams("")
	watchdog := chatstream.NewGuard(started, idle, closeUpstream)
	defer watchdog.Stop()
	var decoder chatstream.Decoder

	conv := newStreamConverter(res.rec.Protocol, sourceFormat, &res.tools)
	var (
		total          int64
		upstreamClosed bool
		convDone       bool
	)
	for {
		payload, readErrMsg, closed, err := m.bridge.StreamRead(upstreamID)
		debugTrace("executor stream read chunk_len=%d closed=%t reported_error_present=%t transport_error_present=%t", len(payload), closed, readErrMsg != "", err != nil)
		upstreamClosed = closed
		if watchdog.Expired() {
			closeStreams(errclass.Redact("stream exceeded request-timeout"))
			return
		}
		if err != nil {
			closeStreams(redactSecrets(err.Error(), res.cfg, res.key))
			return
		}
		if readErrMsg != "" {
			closeStreams(redactSecrets(readErrMsg, res.cfg, res.key))
			return
		}
		total += int64(len(payload))
		if total > res.cfg.MaxResponseBytes {
			closeStreams(errclass.Redact("stream exceeded max-response-bytes"))
			return
		}
		decoder.Observe(payload, closed, chatstream.Chat, watchdog)
		events, done, convErr := conv.Feed(payload)
		if convErr != nil {
			closeStreams(redactSecrets(convErr.Message, res.cfg, res.key))
			return
		}
		if emitErr := m.emitAll(downID, events); emitErr != nil {
			closeStreams(redactSecrets(emitErr.Error(), res.cfg, res.key))
			return
		}
		convDone = done
		if convDone || upstreamClosed {
			break
		}
	}
	debugTrace("executor stream loop end convDone=%t upstreamClosed=%t", convDone, upstreamClosed)
	if !convDone && upstreamClosed {
		if flusher, ok := conv.(interface{ Flush() [][]byte }); ok {
			flushed := flusher.Flush()
			if emitErr := m.emitAll(downID, flushed); emitErr != nil {
				closeStreams(redactSecrets(emitErr.Error(), res.cfg, res.key))
				return
			}
		}
	}
}

// transientHTTPStatus is the Core provider-transient set: 408, 500, 502,
// 503, 504, and 520-526. 429 is never in this set.
func transientHTTPStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout,
		520, 521, 522, 523, 524, 525, 526:
		return true
	default:
		return false
	}
}

// maxRetryAfterSeconds is the shared cap for a forwarded Retry-After.
// Values above it clamp here instead of being discarded.
const maxRetryAfterSeconds = 1<<31 - 1

// positiveRetryAfterSeconds reads Retry-After with Header.Get only.
// net/http canonicalizes the name, so a non-canonical map key is not a hint.
func positiveRetryAfterSeconds(headers http.Header) int {
	return retryAfterSeconds(headers.Get("Retry-After"), time.Now())
}

// retryAfterSeconds parses one Retry-After value at now.
// A positive integer is that many seconds. An HTTP-date in the future is the
// remaining whole seconds, rounded up. Zero, negative, past, and invalid
// values are discarded. Anything above maxRetryAfterSeconds clamps to it.
func retryAfterSeconds(raw string, now time.Time) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err == nil {
		return clampRetryAfterSeconds(seconds)
	}
	if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(raw, "-") {
		return maxRetryAfterSeconds
	}
	when, err := http.ParseTime(raw)
	if err != nil || !when.After(now) {
		return 0
	}
	limit := now.Add(time.Duration(maxRetryAfterSeconds) * time.Second)
	if !when.Before(limit) {
		return maxRetryAfterSeconds
	}
	remaining := when.Sub(now)
	whole := int((remaining + time.Second - 1) / time.Second)
	return clampRetryAfterSeconds(int64(whole))
}

func clampRetryAfterSeconds(seconds int64) int {
	if seconds <= 0 {
		return 0
	}
	if seconds > maxRetryAfterSeconds {
		return maxRetryAfterSeconds
	}
	return int(seconds)
}

// withTransientRetryAfter attaches a positive Retry-After to a transient
// HTTP failure. Other statuses, including quota 429, are left unchanged.
func withTransientRetryAfter(e *errclass.Error, headers http.Header) *errclass.Error {
	if e == nil || !transientHTTPStatus(e.StatusCode) {
		return e
	}
	if seconds := positiveRetryAfterSeconds(headers); seconds > 0 {
		e.RetryAfterSeconds = seconds
	}
	return e
}

// emitAll feeds converted events downstream in order. StreamEmit is
// deadline-bounded (emitTimeout), so a host that stops draining the
// downstream stream surfaces here as an error; the pump loop treats that
// as a post-first-byte stream-fatal failure and runs fail(), whose
// Once-closer releases both streams.
func (m *Manager) emitAll(downStreamID string, events [][]byte) error {
	for _, evt := range events {
		if err := m.bridge.StreamEmit(downStreamID, evt); err != nil {
			return err
		}
	}
	return nil
}
