package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"net/http"
	"testing"
	"time"
)

func TestAggregateChatRequest(t *testing.T) {
	m, f := newExecutorManager(t, func(method string, payload []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodHostHTTPDoStream:
			return hostOK(hostStreamStartResp{StatusCode: 200, StreamID: "up"}), nil
		case pluginabi.MethodHostHTTPStreamRead:
			return hostOK(hostStreamReadResp{Payload: []byte("data: " + `{"id":"r1","model":"qwen3.8-max","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"), Done: true}), nil
		}
		return hostOK(map[string]any{}), nil
	})
	model := "qwen3.8-max"
	effort := ""
	m.mu.Lock()
	m.cfg.AggregateChatModels = []string{model}
	m.mu.Unlock()
	body := `{"messages":[{"role":"user","content":"hi"}],"max_tokens":1536`
	if effort != "" {
		body += `,"reasoning_effort":"` + effort + `"`
	}
	body += "}"
	raw, err := m.HandleCall(pluginabi.MethodExecutorExecute, executionBody("openai", body, false))
	if err != nil {
		t.Fatal(err)
	}
	var out pluginapi.ExecutorResponse
	decodeResult(t, raw, &out)
	calls := f.callsOf(pluginabi.MethodHostHTTPDoStream)
	if len(calls) != 1 || len(f.callsOf(pluginabi.MethodHostHTTPStreamClose)) != 1 || !bytes.Contains(out.Payload, []byte("hello")) {
		t.Fatal("expected one streaming send, one close and a single JSON response")
	}
	var req hostHTTPReq
	if json.Unmarshal(calls[0].payload, &req) != nil || !bytes.Contains(req.Body, []byte(`"stream":true`)) || !bytes.Contains(req.Body, []byte(`"max_tokens":1536`)) {
		t.Fatalf("wrong upstream mapping %s", req.Body)
	}

}
func TestCancelBeforeResponseHeaders(t *testing.T) {
	started, closed := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), inferenceCallbackContextKey{}, "test"))
	defer cancel()
	b := NewHostBridge(func(method string, _ []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return hostOK(map[string]string{"operation_id": "op"}), nil
		case pluginabi.MethodHostHTTPDo:
			close(started)
			<-closed
			return nil, context.Canceled
		case pluginabi.MethodHostHTTPCancel:
			close(closed)
		}
		return hostOK(map[string]any{}), nil
	})
	done := make(chan error, 1)
	go func() { _, err := b.Do(ctx, pluginapi.HTTPRequest{Method: http.MethodPost}); done <- err }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("send blocked")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled operation succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("operation not released")
	}
}
