package plugin

// Public-ABI tests for the Core-owned selected credential slice: a Qwen
// installation with no configured api-keys must register, per-auth model
// discovery must use the selected record's own credential and endpoint, and
// execution must consult that same selection without a provider-global
// substitution.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"cpa-credential-qwen/internal/config"
)

const authOnlyYAML = "command: quota-stub\n"

// authModelABI mirrors the host payload: the SDK request embedded untagged
// (Go field names on the wire) plus the additive extension fields this
// plugin reads. Refresh is spelled the way a Core SDK field would be.
type authModelABI struct {
	pluginapi.AuthModelRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
	Refresh        bool   `json:"Refresh,omitempty"`
	Ensure         bool   `json:"ensure,omitempty"`
}

type execABI struct {
	pluginapi.ExecutorRequest
	StreamID       string `json:"stream_id,omitempty"`
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// catalogHost is a fake upstream: per-host model lists, per-host failure
// modes, and a per-host authorization header log.
type catalogHost struct {
	models   map[string][]string
	status   map[string]int
	netError map[string]bool
}

func (c *catalogHost) respond(t *testing.T) RawCaller {
	t.Helper()
	return func(method string, payload []byte) ([]byte, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return hostOK(map[string]any{}), nil
		}
		var req hostHTTPReq
		if err := json.Unmarshal(payload, &req); err != nil {
			t.Fatalf("undecodable host http request: %v", err)
		}
		parsed, err := url.Parse(req.URL)
		if err != nil {
			t.Fatalf("bad upstream url: %v", err)
		}
		host := parsed.Hostname()
		if c.netError[host] {
			return nil, errors.New("upstream unreachable")
		}
		if req.Method == http.MethodGet {
			if status := c.status[host]; status != 0 {
				return hostOK(pluginapi.HTTPResponse{StatusCode: status, Body: []byte(`{"error":"denied"}`)}), nil
			}
			entries := make([]map[string]string, 0, len(c.models[host]))
			for _, id := range c.models[host] {
				entries = append(entries, map[string]string{"id": id})
			}
			body, _ := json.Marshal(map[string]any{"data": entries})
			return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: body}), nil
		}
		return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"id":"r","model":"m","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)}), nil
	}
}

// newSelectedManager wires a manager without running registration, so a test
// can drive exactly one ABI call.
func newSelectedManager(t *testing.T, yaml string, host *catalogHost) (*Manager, *fakeCaller) {
	t.Helper()
	cfg, err := config.Load([]byte(yaml))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	f := &fakeCaller{responder: host.respond(t)}
	m := NewManager(NewHostBridge(f.call))
	m.cfg = cfg
	m.mgr = nil
	t.Cleanup(func() { _, _ = m.HandleCall(pluginabi.MethodPluginShutdown, nil) })
	return m, f
}

func storageJSON(t *testing.T, key, base string, product ...string) []byte {
	t.Helper()
	fields := map[string]string{"api_key": key, "base_url": base}
	if len(product) > 0 && strings.TrimSpace(product[0]) != "" {
		fields["product"] = product[0]
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// authModelCall builds the host payload from the persisted record: the plan
// family is declared inside StorageJSON, exactly where Core reads it back.
func authModelCall(t *testing.T, id, key, base string, attributes map[string]string, callback string, refresh bool) []byte {
	t.Helper()
	return mustJSON(authModelABI{
		AuthModelRequest: pluginapi.AuthModelRequest{
			AuthID:       id,
			AuthProvider: ProviderID,
			StorageJSON:  storageJSON(t, key, base, attributes["product"]),
			Attributes:   attributes,
		},
		HostCallbackID: callback,
		Refresh:        refresh,
	})
}

func hostHTTPCalls(t *testing.T, f *fakeCaller) []hostHTTPReq {
	t.Helper()
	calls := f.callsOf(pluginabi.MethodHostHTTPDo)
	out := make([]hostHTTPReq, 0, len(calls))
	for _, call := range calls {
		var req hostHTTPReq
		if err := json.Unmarshal(call.payload, &req); err != nil {
			t.Fatalf("undecodable host http request: %v", err)
		}
		out = append(out, req)
	}
	return out
}

func modelIDs(t *testing.T, raw []byte) []string {
	t.Helper()
	var resp pluginapi.ModelResponse
	decodeResult(t, raw, &resp)
	ids := make([]string, 0, len(resp.Models))
	for _, model := range resp.Models {
		ids = append(ids, model.ID)
	}
	return ids
}

func TestZeroKeyRegistrationSkipsCatalogNetworkAndMaterialization(t *testing.T) {
	f := &fakeCaller{responder: func(string, []byte) ([]byte, error) { return hostOK(map[string]any{}), nil }}
	m := NewManager(NewHostBridge(f.call))
	defer m.HandleCall(pluginabi.MethodPluginShutdown, nil)

	raw, _ := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleBody(authOnlyYAML))
	env := decodeEnv(t, raw)
	if !env.OK {
		t.Fatalf("zero-key registration failed: %s", raw)
	}
	if n := len(f.callsOf(pluginabi.MethodHostHTTPDo)); n != 0 {
		t.Fatalf("zero-key registration issued %d catalog requests", n)
	}
	if n := len(f.callsOf(pluginabi.MethodHostAuthSave)); n != 0 {
		t.Fatalf("zero-key registration wrote %d auth records", n)
	}
	var result struct {
		Capabilities struct {
			SelectedModelRefresh bool `json:"selected_model_refresh"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Capabilities.SelectedModelRefresh {
		t.Fatal("registration did not advertise selected_model_refresh as a Core capability")
	}
}

func TestModelsForAuthUsesSelectedCredentialAndEndpoint(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	attrs := map[string]string{"product": "token-plan"}

	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", attrs, "cb-a", true))
	if ids := modelIDs(t, raw); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("selected catalog models = %v", ids)
	}
	gets := hostHTTPCalls(t, f)
	if len(gets) != 1 {
		t.Fatalf("catalog requests = %d, want 1", len(gets))
	}
	if gets[0].URL != "https://host-a.test/v1/models" || gets[0].Method != http.MethodGet {
		t.Fatalf("catalog url = %s %s", gets[0].Method, gets[0].URL)
	}
	if got := gets[0].Headers.Get("Authorization"); got != "Bearer selected-a-key" {
		t.Fatal("catalog request did not carry the selected credential")
	}
	if gets[0].HostCallbackID != "cb-a" {
		t.Fatalf("catalog request was not auth-bound: callback %q", gets[0].HostCallbackID)
	}

	raw, _ = m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", attrs, "cb-a2", false))
	if ids := modelIDs(t, raw); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("repeat read models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("repeat read of a selected catalog hit the network: %d requests", n)
	}
}

func TestModelsForAuthNeverUsesProviderGlobalCredential(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}, "default.test": {"global-model"}}}
	m, f := newSelectedManager(t, providerYAML, host)

	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", map[string]string{"product": "token-plan"}, "", true))
	if ids := modelIDs(t, raw); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("selected models = %v", ids)
	}
	gets := hostHTTPCalls(t, f)
	if len(gets) != 1 || gets[0].URL != "https://host-a.test/v1/models" {
		t.Fatalf("unexpected catalog traffic: %#v", gets)
	}
	for _, get := range gets {
		if strings.Contains(get.Headers.Get("Authorization"), "dummy-config-key") {
			t.Fatal("catalog refresh used the provider-global configured key")
		}
	}
}

func TestModelsForAuthWithoutResolvableEndpointIsUnavailable(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"custom.test": {"c-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)

	// No base_url and no product: the endpoint is not derivable without
	// guessing, so the plugin must report unavailability instead of sending
	// the credential to an inferred host.
	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-c", "selected-c-key", "", nil, "", false))
	env := decodeEnv(t, raw)
	if env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("expected explicit unavailable, got %s", raw)
	}
	if n := len(hostHTTPCalls(t, f)); n != 0 {
		t.Fatalf("ambiguous selection hit the network: %d", n)
	}

	// A custom host with no product is ambiguous too: never guess a product.
	raw, _ = m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-c", "selected-c-key", "https://custom.test/v1", nil, "", false))
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("expected explicit unavailable for an unknown product, got %s", raw)
	}
	if n := len(hostHTTPCalls(t, f)); n != 0 {
		t.Fatalf("unknown product hit the network: %d", n)
	}
}

func TestModelsForAuthExplicitRefreshRefetches(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	attrs := map[string]string{"product": "token-plan"}

	if ids := modelIDs(t, mustCall(t, m, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", attrs, "", true))); len(ids) != 1 {
		t.Fatalf("first discovery models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("first discovery requests = %d", n)
	}
	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", attrs, "", true))
	if ids := modelIDs(t, raw); len(ids) != 1 {
		t.Fatalf("explicit refresh models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 2 {
		t.Fatalf("explicit refresh did not refetch: %d requests", n)
	}

	// The wire extension is matched case-insensitively so a Core field named
	// Refresh and a lowercase refresh both work.
	lower := map[string]any{
		"AuthID": "auth-a", "AuthProvider": ProviderID,
		"StorageJSON": storageJSON(t, "selected-a-key", "https://host-a.test/v1", "token-plan"),
		"Attributes":  attrs, "refresh": true,
	}
	raw, _ = m.HandleCall(pluginabi.MethodModelForAuth, mustJSON(lower))
	if ids := modelIDs(t, raw); len(ids) != 1 {
		t.Fatalf("lowercase refresh models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 3 {
		t.Fatalf("lowercase refresh did not refetch: %d requests", n)
	}
}

func mustCall(t *testing.T, m *Manager, body []byte) []byte {
	t.Helper()
	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, body)
	return raw
}

func TestModelsForAuthKeepsSeparateSelections(t *testing.T) {
	// Same credential material, different addresses: the address must be part
	// of the snapshot identity, so A can never answer for B.
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}, "host-b.test": {"b-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	attrs := map[string]string{"product": "token-plan"}

	rawA, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "shared-key", "https://host-a.test/v1", attrs, "", true))
	rawB, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-b", "shared-key", "https://host-b.test/v1", attrs, "", true))
	if ids := modelIDs(t, rawA); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("A models = %v", ids)
	}
	if ids := modelIDs(t, rawB); len(ids) != 1 || ids[0] != "b-model" {
		t.Fatalf("B models = %v", ids)
	}
	rawA, _ = m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "shared-key", "https://host-a.test/v1", attrs, "", false))
	if ids := modelIDs(t, rawA); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("A models after B = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 2 {
		t.Fatalf("separate selections refetched: %d requests", n)
	}
}

func TestModelsForAuthFailureIsBoundedAndIsolated(t *testing.T) {
	host := &catalogHost{
		models:   map[string][]string{"host-b.test": {"b-model"}},
		netError: map[string]bool{"host-a.test": true},
	}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	attrs := map[string]string{"product": "token-plan"}

	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "secret-a-key", "https://host-a.test/v1", attrs, "", true))
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("failed discovery reported success: %s", raw)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("failure attempts = %d", n)
	}
	// A passive read is network-free and reports unavailability instead of a
	// successful empty set that Core would publish over the real models.
	raw, _ = m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "secret-a-key", "https://host-a.test/v1", attrs, "", false))
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("passive read after failure published an empty catalog: %s", raw)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("passive read retried: %d attempts", n)
	}
	// Bounded: an execution-time ensure inside the backoff window must not
	// retry either, so a failing credential cannot be hammered by traffic.
	ensureBody := execABI{ExecutorRequest: pluginapi.ExecutorRequest{
		AuthID: "auth-a", AuthProvider: ProviderID, Model: "a-model", SourceFormat: "openai",
		StorageJSON: storageJSON(t, "secret-a-key", "https://host-a.test/v1", "token-plan"), AuthAttributes: attrs,
		OriginalRequest: []byte(`{"messages":[]}`),
	}}
	raw, _ = m.HandleCall(pluginabi.MethodExecutorExecute, mustJSON(ensureBody))
	if env := decodeEnv(t, raw); env.OK {
		t.Fatalf("execution after a failed discovery succeeded: %s", raw)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("execution ensure retried inside the backoff window: %d attempts", n)
	}
	// An explicit refresh is allowed to retry exactly once.
	raw, _ = m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "secret-a-key", "https://host-a.test/v1", attrs, "", true))
	_ = raw
	if n := len(hostHTTPCalls(t, f)); n != 2 {
		t.Fatalf("explicit refresh did not retry the failure: %d attempts", n)
	}
	// Isolation: B is unaffected by A's failure.
	rawB, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-b", "selected-b-key", "https://host-b.test/v1", attrs, "", true))
	if ids := modelIDs(t, rawB); len(ids) != 1 || ids[0] != "b-model" {
		t.Fatalf("B models after A failed = %v", ids)
	}
	// Diagnostics never carry the credential.
	for _, call := range f.callsOf(pluginabi.MethodHostLog) {
		if strings.Contains(string(call.payload), "secret-a-key") {
			t.Fatalf("diagnostic leaked the credential: %s", call.payload)
		}
	}
}

func TestExecutorUsesSelectedCatalogAndEndpoint(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}, "host-b.test": {"b-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	attrs := map[string]string{"product": "token-plan"}

	if ids := modelIDs(t, mustCall(t, m, authModelCall(t, "auth-a", "key-a", "https://host-a.test/v1", attrs, "", true))); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("A models = %v", ids)
	}
	if ids := modelIDs(t, mustCall(t, m, authModelCall(t, "auth-b", "key-b", "https://host-b.test/v1", attrs, "", true))); len(ids) != 1 || ids[0] != "b-model" {
		t.Fatalf("B models = %v", ids)
	}

	execute := func(id, key, base, model string) []byte {
		t.Helper()
		body := execABI{
			ExecutorRequest: pluginapi.ExecutorRequest{
				AuthID: id, AuthProvider: ProviderID, Model: model,
				SourceFormat:    "openai",
				StorageJSON:     storageJSON(t, key, base, "token-plan"),
				AuthAttributes:  attrs,
				OriginalRequest: []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`),
			},
		}
		raw, _ := m.HandleCall(pluginabi.MethodExecutorExecute, mustJSON(body))
		return raw
	}

	raw := execute("auth-b", "key-b", "https://host-b.test/v1", "b-model")
	if env := decodeEnv(t, raw); !env.OK {
		t.Fatalf("selected execution failed: %s", raw)
	}
	posts := 0
	for _, call := range hostHTTPCalls(t, f) {
		if call.Method != http.MethodPost {
			continue
		}
		posts++
		if call.URL != "https://host-b.test/v1/chat/completions" {
			t.Fatalf("execution url = %s", call.URL)
		}
		if got := call.Headers.Get("Authorization"); got != "Bearer key-b" {
			t.Fatalf("execution credential = %q", got)
		}
	}
	if posts != 1 {
		t.Fatalf("execution posts = %d", posts)
	}

	// A model belonging to the other selection must not resolve through it.
	raw = execute("auth-b", "key-b", "https://host-b.test/v1", "a-model")
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.HTTPStatus != http.StatusNotFound {
		t.Fatalf("cross-selection model resolved: %s", raw)
	}
	// A never-published selection rebuilds only its OWN snapshot: the fetch
	// carries key-c to host-c and still cannot borrow A's models.
	raw = execute("auth-c", "key-c", "https://host-c.test/v1", "a-model")
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unpublished selection resolved a model: %s", raw)
	}
	ensureGets := 0
	for _, call := range hostHTTPCalls(t, f) {
		if call.Method != http.MethodGet {
			continue
		}
		if call.URL == "https://host-c.test/v1/models" {
			ensureGets++
			if got := call.Headers.Get("Authorization"); got != "Bearer key-c" {
				t.Fatalf("execution ensure used %q instead of the selected credential", got)
			}
		}
	}
	if ensureGets != 1 {
		t.Fatalf("execution ensure requests = %d, want exactly 1", ensureGets)
	}
	// A repeated execution on the same cold selection reuses the snapshot it
	// just built instead of refetching.
	raw = execute("auth-c", "key-c", "https://host-c.test/v1", "a-model")
	if env := decodeEnv(t, raw); env.OK {
		t.Fatalf("unpublished selection resolved a model: %s", raw)
	}
	if got := len(hostHTTPCalls(t, f)); got != 4 {
		t.Fatalf("repeated execution refetched: %d host calls", got)
	}
}

func TestModelsForAuthPassiveReadIsNetworkFree(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	attrs := map[string]string{"product": "token-plan"}

	// A cold read must not fetch: Core polls reads, and only the explicit
	// refresh flag may cause catalog traffic.
	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", attrs, "", false))
	if ids := modelIDs(t, raw); len(ids) != 0 {
		t.Fatalf("cold passive read served models: %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 0 {
		t.Fatalf("cold passive read fetched: %d requests", n)
	}
}

func TestReconfigureDropsSelectedCatalogsWithoutServingThem(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}}}
	f := &fakeCaller{responder: host.respond(t)}
	m := NewManager(NewHostBridge(f.call))
	defer m.HandleCall(pluginabi.MethodPluginShutdown, nil)

	if raw, _ := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleBody(authOnlyYAML)); !decodeEnv(t, raw).OK {
		t.Fatalf("registration failed: %s", raw)
	}
	if ids := modelIDs(t, mustCall(t, m, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", map[string]string{"product": "token-plan"}, "", true))); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("discovery models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("discovery requests = %d", n)
	}

	if raw, _ := m.HandleCall(pluginabi.MethodPluginReconfigure, lifecycleBody(authOnlyYAML)); !decodeEnv(t, raw).OK {
		t.Fatalf("reconfigure failed: %s", raw)
	}
	// The previous generation's snapshot must not keep serving.
	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", map[string]string{"product": "token-plan"}, "", false))
	if ids := modelIDs(t, raw); len(ids) != 0 {
		t.Fatalf("reconfigure kept serving the old snapshot: %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("reconfigure or the following read fetched: %d requests", n)
	}
	// A fresh explicit refresh rebuilds it.
	if ids := modelIDs(t, mustCall(t, m, authModelCall(t, "auth-a", "selected-a-key", "https://host-a.test/v1", map[string]string{"product": "token-plan"}, "", true))); len(ids) != 1 {
		t.Fatalf("refresh after reconfigure models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 2 {
		t.Fatalf("refresh after reconfigure requests = %d", n)
	}
}

func TestModelsForAuthDiscoversQwenCloudTokenPlanWithoutDeclaredProduct(t *testing.T) {
	for _, hostname := range []string{"token-plan.maas.qianwenaiapi.com", "token-plan.maas.qwencloudapi.com"} {
		t.Run(hostname, func(t *testing.T) {
			base := "https://" + hostname + "/compatible-mode/v1"
			const key = "sk-sp-selected-key"
			host := &catalogHost{models: map[string][]string{hostname: {"token-plan-model"}}}
			m, f := newSelectedManager(t, authOnlyYAML, host)

			raw := mustCall(t, m, mustJSON(authModelABI{
				AuthModelRequest: pluginapi.AuthModelRequest{
					AuthID:       "qwencloud-auth",
					AuthProvider: ProviderID,
					StorageJSON:  storageJSON(t, key, base),
				},
				HostCallbackID: "qwencloud-callback",
				Ensure:         true,
			}))
			if ids := modelIDs(t, raw); len(ids) != 1 || ids[0] != "token-plan-model" {
				t.Fatalf("selected catalog models = %v", ids)
			}
			gets := hostHTTPCalls(t, f)
			if len(gets) != 1 {
				t.Fatalf("catalog requests = %d, want 1", len(gets))
			}
			if gets[0].Method != http.MethodGet || gets[0].URL != base+"/models" {
				t.Fatalf("catalog request = %s %s", gets[0].Method, gets[0].URL)
			}
			if gets[0].Headers.Get("Authorization") != "Bearer "+key || gets[0].HostCallbackID != "qwencloud-callback" {
				t.Fatal("catalog request was not bound to the selected credential")
			}
		})
	}
}

func TestManagerQuotaModeKeepsBailianAndQwenCloudInferenceSeparate(t *testing.T) {
	const oldBase = "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"
	const cloudBase = "https://token-plan.maas.qianwenaiapi.com/compatible-mode/v1"
	host := &catalogHost{models: map[string][]string{
		"token-plan.cn-beijing.maas.aliyuncs.com": {"old-model"},
		"token-plan.maas.qianwenaiapi.com":        {"cloud-model"},
	}}
	yaml := "api-keys: [{value: old-key}]\nbase-url: " + oldBase + "\nquota-source: manager\n"
	m, f := newSelectedManager(t, yaml, host)
	raw, err := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleBody(yaml))
	if err != nil || !decodeEnv(t, raw).OK {
		t.Fatalf("registration without a quota command failed: %s, %v", raw, err)
	}
	execute := func(id, key, base, model string) []byte {
		t.Helper()
		req := execABI{ExecutorRequest: pluginapi.ExecutorRequest{
			AuthID: id, AuthProvider: ProviderID, Model: model, SourceFormat: "openai",
			StorageJSON:     storageJSON(t, key, base),
			OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		}}
		raw, err := m.HandleCall(pluginabi.MethodExecutorExecute, mustJSON(req))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if env := decodeEnv(t, execute("cloud", "cloud-key", cloudBase, "old-model")); env.OK {
		t.Fatal("cloud inference resolved a model from the Bailian plugin-wide catalog")
	}
	if ids := modelIDs(t, mustCall(t, m, authModelCall(t, "cloud", "cloud-key", cloudBase, nil, "cloud-callback", true))); len(ids) != 1 || ids[0] != "cloud-model" {
		t.Fatalf("cloud models after refresh = %v", ids)
	}
	if env := decodeEnv(t, execute("cloud", "cloud-key", cloudBase, "cloud-model")); !env.OK {
		t.Fatalf("cloud inference failed: %+v", env.Error)
	}
	if env := decodeEnv(t, execute("old", "old-key", "", "old-model")); !env.OK {
		t.Fatalf("legacy inference failed: %+v", env.Error)
	}
	calls := hostHTTPCalls(t, f)
	if len(calls) != 5 {
		t.Fatalf("upstream requests = %d, want 5", len(calls))
	}
	for i, want := range []struct{ method, url, key string }{
		{http.MethodGet, oldBase + "/models", "old-key"},
		{http.MethodGet, cloudBase + "/models", "cloud-key"},
		{http.MethodGet, cloudBase + "/models", "cloud-key"},
		{http.MethodPost, cloudBase + "/chat/completions", "cloud-key"},
		{http.MethodPost, oldBase + "/chat/completions", "old-key"},
	} {
		got := calls[i]
		if got.Method != want.method || got.URL != want.url || got.Headers.Get("Authorization") != "Bearer "+want.key {
			t.Fatalf("request %d selected the wrong endpoint or key", i)
		}
	}
}

func TestModelsForAuthNeverRedirectsTokenPlanToCodingPlan(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"token-plan.cn-beijing.maas.aliyuncs.com": {"tp-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)

	// A coding-plan-shaped key prefix on an explicitly selected Token Plan
	// record must not redirect discovery to the Coding Plan catalog.
	raw, _ := m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-a", "sk-sp-looking-key", config.LegacyBailianBaseURL, map[string]string{"product": "token-plan"}, "", true))
	if ids := modelIDs(t, raw); len(ids) != 1 || ids[0] != "tp-model" {
		t.Fatalf("token plan models = %v", ids)
	}
	gets := hostHTTPCalls(t, f)
	if len(gets) != 1 || gets[0].URL != config.LegacyBailianBaseURL+"/models" {
		t.Fatalf("token plan discovery redirected: %#v", gets)
	}
	// A coding plan product on a non-coding host cannot be served without
	// crossing hosts, so it is unavailable rather than redirected.
	raw, _ = m.HandleCall(pluginabi.MethodModelForAuth, authModelCall(t, "auth-b", "sk-sp-looking-key", config.LegacyBailianBaseURL, map[string]string{"product": "coding-plan"}, "", true))
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("coding plan on a token plan host was served: %s", raw)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("coding plan selection crossed hosts: %d requests", n)
	}
}

func TestLegacySelectedTokenHostDoesNotUseGlobalCodingCatalog(t *testing.T) {
	host := &catalogHost{
		models: map[string][]string{"coding.dashscope.aliyuncs.com": {"coding-model"}},
		status: map[string]int{"token-plan.cn-beijing.maas.aliyuncs.com": http.StatusUnauthorized},
	}
	m, f := newSelectedManager(t, "api-keys:\n  - value: sk-sp-configured-key\ncommand: quota-stub\n", host)
	// A legacy record has no explicit product. Even with a stale provider-wide
	// catalog address, its Token Plan endpoint remains authoritative.
	m.cfg.CatalogURL = "https://coding.dashscope.aliyuncs.com/v1/models"

	raw := mustCall(t, m, authModelCall(t, "legacy-auth", "legacy-selected-key", config.LegacyBailianBaseURL, nil, "", true))
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("selected endpoint rejection was not reported: %s", raw)
	}
	gets := hostHTTPCalls(t, f)
	if len(gets) != 1 || gets[0].URL != config.LegacyBailianBaseURL+"/models" {
		t.Fatalf("legacy selected catalog used the wrong endpoint: %d requests", len(gets))
	}
}

// TestModelsForAuthExplicitRefreshFailureReturnsErrorAndKeepsSnapshot pins the
// Core contract: a successful explicit refresh answer is the credential's whole
// model set, so a failed refresh must fail instead of reporting an empty set
// that Core would publish (replacing or unregistering the previous models).
func TestModelsForAuthExplicitRefreshFailureReturnsErrorAndKeepsSnapshot(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	storage := storageJSON(t, "selected-a-key", "https://host-a.test/v1", "token-plan")
	call := func(refresh bool) []byte {
		return mustJSON(authModelABI{
			AuthModelRequest: pluginapi.AuthModelRequest{AuthID: "auth-a", AuthProvider: ProviderID, StorageJSON: storage},
			Refresh:          refresh,
		})
	}

	if ids := modelIDs(t, mustCall(t, m, call(true))); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("first discovery models = %v", ids)
	}
	host.netError = map[string]bool{"host-a.test": true}
	raw := mustCall(t, m, call(true))
	env := decodeEnv(t, raw)
	if env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("failed explicit refresh reported success: %s", raw)
	}
	if env.Error.Message != "selected auth catalog refresh failed" {
		t.Fatalf("refresh failure was not the fixed sanitized text: %q", env.Error.Message)
	}
	if strings.Contains(env.Error.Message, "selected-a-key") || strings.Contains(env.Error.Message, "host-a.test") {
		t.Fatalf("refresh failure leaked credential material: %q", env.Error.Message)
	}
	if n := len(hostHTTPCalls(t, f)); n != 2 {
		t.Fatalf("explicit refresh attempts = %d, want 2", n)
	}
	// The previous snapshot still answers passive reads: a failed refresh must
	// never replace or unregister it.
	if ids := modelIDs(t, mustCall(t, m, call(false))); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("cached passive snapshot after a failed refresh = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 2 {
		t.Fatalf("passive read fetched: %d requests", n)
	}
}

// TestModelsForAuthSuccessfulEmptyUpstreamStaysSuccessful keeps an honest empty
// provider answer separate from a failed discovery: only the latter is an error.
func TestModelsForAuthSuccessfulEmptyUpstreamStaysSuccessful(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	storage := storageJSON(t, "selected-a-key", "https://host-a.test/v1", "token-plan")
	call := func(refresh bool) []byte {
		return mustJSON(authModelABI{
			AuthModelRequest: pluginapi.AuthModelRequest{AuthID: "auth-a", AuthProvider: ProviderID, StorageJSON: storage},
			Refresh:          refresh,
		})
	}
	raw := mustCall(t, m, call(true))
	if env := decodeEnv(t, raw); !env.OK {
		t.Fatalf("an honest empty upstream was reported as a failure: %s", raw)
	}
	if ids := modelIDs(t, raw); len(ids) != 0 {
		t.Fatalf("empty upstream invented models: %v", ids)
	}
	if ids := modelIDs(t, mustCall(t, m, call(false))); len(ids) != 0 {
		t.Fatalf("passive read of an empty snapshot = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("empty discovery requests = %d", n)
	}
}

// TestModelsForAuthReadsProductFromStorageJSON proves the persisted record is
// the authority: host attributes alone can neither document a custom host nor
// keep a record on a plan family the record itself does not declare.
func TestModelsForAuthReadsProductFromStorageJSON(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"custom.test": {"custom-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	call := func(storage []byte, attributes map[string]string) []byte {
		return mustJSON(authModelABI{
			AuthModelRequest: pluginapi.AuthModelRequest{AuthID: "auth-a", AuthProvider: ProviderID, StorageJSON: storage, Attributes: attributes},
			Refresh:          true,
		})
	}

	if ids := modelIDs(t, mustCall(t, m, call(storageJSON(t, "selected-a-key", "https://custom.test/v1", "token-plan"), nil))); len(ids) != 1 || ids[0] != "custom-model" {
		t.Fatalf("stored product models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("stored product requests = %d", n)
	}

	raw := mustCall(t, m, call(storageJSON(t, "selected-b-key", "https://custom.test/v1"), map[string]string{"product": "token-plan"}))
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("attributes alone declared a product: %s", raw)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("attribute-only product reached the network: %d requests", n)
	}
}

// TestModelsForAuthRejectsContradictoryProductAndHost covers both mismatch
// directions plus malformed declarations; nothing reaches the network.
func TestModelsForAuthRejectsContradictoryProductAndHost(t *testing.T) {
	host := &catalogHost{models: map[string][]string{
		"coding.dashscope.aliyuncs.com":           {"coding-model"},
		"token-plan.cn-beijing.maas.aliyuncs.com": {"token-model"},
		"custom.test": {"custom-model"},
	}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	for name, storage := range map[string][]byte{
		"token plan on the coding host": storageJSON(t, "selected-a-key", "https://coding.dashscope.aliyuncs.com/v1", "token-plan"),
		"coding plan on the token host": storageJSON(t, "selected-a-key", config.DefaultBaseURL, "coding-plan"),
		"unknown product":               storageJSON(t, "selected-a-key", "https://custom.test/v1", "enterprise"),
		"non-string product":            []byte(`{"api_key":"selected-a-key","base_url":"https://custom.test/v1","product":42}`),
	} {
		raw := mustJSON(authModelABI{
			AuthModelRequest: pluginapi.AuthModelRequest{AuthID: "auth-a", AuthProvider: ProviderID, StorageJSON: storage},
			Refresh:          true,
		})
		raw = mustCall(t, m, raw)
		if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
			t.Fatalf("%s was served: %s", name, raw)
		}
	}
	if n := len(hostHTTPCalls(t, f)); n != 0 {
		t.Fatalf("contradictory products reached the network: %d requests", n)
	}
}

// TestModelsForAuthEnsureHintFetchesColdAndNeverPublishesUnavailable pins the
// cold-start contract: an ensure request must fetch a complete catalog, and a
// failed ensure must be an error, never a successful empty answer that Core
// would publish in place of the credential's models.
func TestModelsForAuthEnsureHintFetchesColdAndNeverPublishesUnavailable(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	storage := storageJSON(t, "selected-a-key", "https://host-a.test/v1", "token-plan")
	call := func(refresh, ensure bool) []byte {
		return mustJSON(authModelABI{
			AuthModelRequest: pluginapi.AuthModelRequest{AuthID: "auth-a", AuthProvider: ProviderID, StorageJSON: storage},
			Refresh:          refresh,
			Ensure:           ensure,
		})
	}

	// A cold ensure fetches instead of answering an empty set.
	if ids := modelIDs(t, mustCall(t, m, call(false, true))); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("cold ensure models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("cold ensure requests = %d", n)
	}
	// A warm ensure serves memory without another fetch.
	if ids := modelIDs(t, mustCall(t, m, call(false, true))); len(ids) != 1 {
		t.Fatalf("warm ensure models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("warm ensure refetched: %d requests", n)
	}
	// An explicit refresh still wins over ensure.
	host.models["host-a.test"] = []string{"a-model", "a-model-2"}
	if ids := modelIDs(t, mustCall(t, m, call(true, true))); len(ids) != 2 {
		t.Fatalf("refresh with ensure models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 2 {
		t.Fatalf("refresh with ensure requests = %d", n)
	}
}

// TestModelsForAuthFailedEnsureIsUnavailable keeps a failed cold ensure from
// publishing an empty catalog while leaving a previously published snapshot
// answering passive reads.
func TestModelsForAuthFailedEnsureIsUnavailable(t *testing.T) {
	host := &catalogHost{models: map[string][]string{"host-a.test": {"a-model"}}, netError: map[string]bool{"host-a.test": true}}
	m, f := newSelectedManager(t, authOnlyYAML, host)
	storage := storageJSON(t, "selected-a-key", "https://host-a.test/v1", "token-plan")
	call := func(refresh, ensure bool) []byte {
		return mustJSON(authModelABI{
			AuthModelRequest: pluginapi.AuthModelRequest{AuthID: "auth-a", AuthProvider: ProviderID, StorageJSON: storage},
			Refresh:          refresh,
			Ensure:           ensure,
		})
	}

	raw := mustCall(t, m, call(false, true))
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("failed ensure published a catalog: %s", raw)
	}

	// A later passive read still reports unavailable rather than publishing an
	// empty catalog in place of the last good snapshot.
	raw = mustCall(t, m, call(false, false))
	if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unavailable" {
		t.Fatalf("passive read after a failed ensure published a catalog: %s", raw)
	}
	if n := len(hostHTTPCalls(t, f)); n != 1 {
		t.Fatalf("passive read retried inside the backoff: %d requests", n)
	}

	// Recovery publishes only after a real fetch (an explicit refresh is
	// allowed past the failure backoff).
	host.netError = nil
	if ids := modelIDs(t, mustCall(t, m, call(true, false))); len(ids) != 1 || ids[0] != "a-model" {
		t.Fatalf("recovered refresh models = %v", ids)
	}
	if n := len(hostHTTPCalls(t, f)); n != 2 {
		t.Fatalf("recovery requests = %d", n)
	}
}
