package plugin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// transientFaultTable is the shared SPEC #133 fault table. OpenCode and Qwen
// each run this list through the non-stream and stream execution entries.
// The in-stream row exists only on the stream entry.
var transientFaultTable = []transientFault{
	{
		name:     "502 without Retry-After",
		status:   http.StatusBadGateway,
		body:     `{"error":{"message":"bad gateway"}}`,
		wantCode: "upstream_server_failure",
	},
	{
		name:           "503 with Retry-After 2",
		status:         http.StatusServiceUnavailable,
		retryAfter:     "2",
		body:           `{"error":{"message":"unavailable"}}`,
		wantCode:       "upstream_server_failure",
		wantRetryAfter: 2,
	},
	{
		name:         "EOF before first byte",
		transportEOF: true,
		wantCode:     "timeout_or_network_failure",
	},
	{
		name:       "in-stream error after first byte",
		inStream:   true,
		streamOnly: true,
	},
	{
		name:     "one Core call equals one upstream call",
		status:   http.StatusBadGateway,
		body:     `{"error":{"message":"bad gateway"}}`,
		wantCode: "upstream_server_failure",
	},
	{
		name:       "quota 429 metadata unchanged",
		status:     http.StatusTooManyRequests,
		retryAfter: "9",
		quota:      true,
		body:       `{"error":{"code":"insufficient_quota","type":"insufficient_quota","message":"Quota exhausted dummy-selected-key dummy-config-key token-secret cookie-secret","token":"token-secret"},"reset_at":"2030-01-02T03:04:05Z","cookie":"cookie-secret"}`,
		wantCode:   "quota_exhaustion",
	},
}

type transientFault struct {
	name           string
	status         int
	retryAfter     string
	body           string
	transportEOF   bool
	inStream       bool
	streamOnly     bool
	quota          bool
	wantCode       string
	wantRetryAfter int
}

func TestTransientFailureFaultTable(t *testing.T) {
	for _, entry := range []struct {
		name   string
		stream bool
	}{
		{name: "non-stream", stream: false},
		{name: "stream", stream: true},
	} {
		t.Run(entry.name, func(t *testing.T) {
			for _, tc := range transientFaultTable {
				if tc.streamOnly && !entry.stream {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					assertTransientFault(t, entry.stream, tc)
				})
			}
		})
	}
}

func assertTransientFault(t *testing.T, stream bool, tc transientFault) {
	t.Helper()
	headers := http.Header{}
	if tc.retryAfter != "" {
		headers.Set("Retry-After", tc.retryAfter)
	}
	body := []byte(tc.body)
	var reads int
	m, f := newExecutorManager(t, func(method string, _ []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodHostHTTPDo:
			if tc.transportEOF {
				return nil, errors.New(`Post "https://upstream.example/chat/completions": EOF`)
			}
			return hostOK(pluginapi.HTTPResponse{StatusCode: tc.status, Headers: headers, Body: body}), nil
		case pluginabi.MethodHostHTTPDoStream:
			if tc.transportEOF {
				return nil, errors.New(`Post "https://upstream.example/chat/completions": EOF`)
			}
			if tc.inStream {
				return hostOK(hostStreamStartResp{StatusCode: http.StatusOK, StreamID: "upstream"}), nil
			}
			return hostOK(hostStreamStartResp{StatusCode: tc.status, Headers: headers, StreamID: "upstream"}), nil
		case pluginabi.MethodHostHTTPStreamRead:
			if tc.inStream {
				reads++
				if reads == 1 {
					return hostOK(hostStreamReadResp{Payload: []byte("data: {\"id\":\"r\",\"model\":\"qwen3.8-max\",\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")}), nil
				}
				return hostOK(hostStreamReadResp{Payload: []byte("data: {\"error\":{\"message\":\"boom\",\"type\":\"server_error\"}}\n\n"), Done: true}), nil
			}
			return hostOK(hostStreamReadResp{Payload: body, Done: true}), nil
		default:
			return hostOK(map[string]any{}), nil
		}
	})

	format := "openai"
	request := `{"messages":[]}`
	if tc.inStream {
		format = "claude"
		request = `{"max_tokens":16,"messages":[]}`
	}
	method := pluginabi.MethodExecutorExecute
	if stream {
		method = pluginabi.MethodExecutorExecuteStream
	}
	raw, err := m.HandleCall(method, executionBody(format, request, stream))
	if err != nil {
		t.Fatal(err)
	}
	if tc.inStream && !m.bridge.WaitForInFlight(2*time.Second) {
		t.Fatal("stream did not drain")
	}

	doN := len(f.callsOf(pluginabi.MethodHostHTTPDo))
	streamN := len(f.callsOf(pluginabi.MethodHostHTTPDoStream))
	if stream {
		if streamN != 1 || doN != 0 {
			t.Fatalf("upstream calls do=%d do_stream=%d, want one do_stream", doN, streamN)
		}
	} else if doN != 1 || streamN != 0 {
		t.Fatalf("upstream calls do=%d do_stream=%d, want one do", doN, streamN)
	}

	if tc.inStream {
		assertInStreamStaysEmitted(t, f, raw)
		return
	}

	env := decodeEnv(t, raw)
	if env.OK || env.Error == nil {
		t.Fatalf("expected error envelope: %s", raw)
	}
	if env.Error.Code != tc.wantCode || env.Error.HTTPStatus != tc.status || env.Error.RetryAfterSeconds != tc.wantRetryAfter {
		t.Fatalf("envelope code=%s status=%d retry_after=%d, want code=%s status=%d retry_after=%d; raw=%s",
			env.Error.Code, env.Error.HTTPStatus, env.Error.RetryAfterSeconds, tc.wantCode, tc.status, tc.wantRetryAfter, raw)
	}
	assertAbsentWireField(t, raw, "credential_scoped")
	if tc.wantRetryAfter == 0 {
		assertAbsentWireField(t, raw, "retry_after_seconds")
	} else if !strings.Contains(string(raw), `"retry_after_seconds":2`) {
		t.Fatalf("retry_after_seconds not forwarded: %s", raw)
	}
	if tc.transportEOF {
		if strings.Contains(string(raw), `"http_status"`) {
			t.Fatalf("transport failure carried a status: %s", raw)
		}
		if !strings.HasSuffix(strings.ToLower(env.Error.Message), ": eof") {
			t.Fatalf("transport message %q is not the Core EOF suffix", env.Error.Message)
		}
		if !env.Error.Retryable {
			t.Fatalf("pre-first-byte transport failure must stay retryable: %s", raw)
		}
	}
	if tc.quota {
		assertQuotaMetadataUnchanged(t, raw, env.Error.Message)
	}
}

func assertInStreamStaysEmitted(t *testing.T, f *fakeCaller, raw []byte) {
	t.Helper()
	env := decodeEnv(t, raw)
	if !env.OK {
		t.Fatalf("in-stream failure returned a pre-emission error: %s", raw)
	}
	assertAbsentWireField(t, raw, "http_status")
	assertAbsentWireField(t, raw, "retry_after_seconds")
	assertAbsentWireField(t, raw, "credential_scoped")

	var output string
	sawEmit := false
	sawClose := false
	for _, call := range f.recorded() {
		switch call.method {
		case pluginabi.MethodHostStreamEmit:
			sawEmit = true
			var msg struct {
				Payload []byte `json:"payload"`
			}
			if err := json.Unmarshal(call.payload, &msg); err != nil {
				t.Fatal(err)
			}
			output += string(msg.Payload)
		case pluginabi.MethodHostStreamClose:
			if !sawEmit {
				t.Fatal("downstream closed before the first byte")
			}
			var closeReq struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(call.payload, &closeReq); err != nil {
				t.Fatal(err)
			}
			if closeReq.Error != "boom" {
				t.Fatalf("downstream close error = %q, want boom", closeReq.Error)
			}
			sawClose = true
		}
	}
	if !sawEmit || !strings.Contains(output, "Hi") {
		t.Fatalf("first byte was not emitted: %q", output)
	}
	if !sawClose {
		t.Fatal("downstream was not closed after the in-stream error")
	}
}

func assertQuotaMetadataUnchanged(t *testing.T, raw []byte, message string) {
	t.Helper()
	var metadata struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
		ResetAt string `json:"reset_at"`
	}
	if err := json.Unmarshal([]byte(message), &metadata); err != nil || metadata.Error.Code != "insufficient_quota" || metadata.Error.Type != "insufficient_quota" || metadata.ResetAt != "2030-01-02T03:04:05Z" {
		t.Fatalf("quota metadata changed: %s (%v)", message, err)
	}
	for _, secret := range []string{"dummy-selected-key", "dummy-config-key", "token-secret", "cookie-secret"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("quota envelope exposed %q", secret)
		}
	}
	if !decodeEnv(t, raw).Error.Retryable {
		t.Fatalf("quota rejection retryable flag changed: %s", raw)
	}
}

func assertAbsentWireField(t *testing.T, raw []byte, key string) {
	t.Helper()
	if strings.Contains(string(raw), `"`+key+`"`) {
		t.Fatalf("envelope contains %s: %s", key, raw)
	}
}
