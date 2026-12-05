package plugin

// fork-requirement: QWEN-14

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestAuthProviderParseAndRefresh(t *testing.T) {
	secret := "sk-auth-secret-1"
	p := authProvider{}
	rawBytes := []byte(`{"type":"qwen","id":"stable","label":"Primary","api_key":"` + secret + `"}`)
	parsed, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{
		Provider: ProviderID, FileName: "key.json",
		RawJSON: rawBytes,
	})
	if err != nil || !parsed.Handled || parsed.Auth.ID != "stable" || parsed.Auth.Label != "Primary" || parsed.Auth.Attributes["api_key"] != secret || string(parsed.Auth.StorageJSON) != string(rawBytes) {
		t.Fatalf("parsed auth = %#v, err=%v", parsed, err)
	}
	if _, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{RawJSON: []byte(`{"type":"other","api_key":"x1"}`)}); err != nil {
		t.Fatalf("unrelated auth error = %v", err)
	}
	invalid, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{Provider: ProviderID, RawJSON: []byte(`{"type":"qwen"}`)})
	if err == nil || invalid.Handled || strings.Contains(err.Error(), secret) {
		t.Fatalf("invalid auth = %#v, err=%v", invalid, err)
	}
	refreshed, err := p.RefreshAuth(context.Background(), pluginapi.AuthRefreshRequest{AuthID: "stable", AuthProvider: ProviderID, Attributes: parsed.Auth.Attributes})
	if err != nil || refreshed.Auth.Attributes["api_key"] != secret {
		t.Fatalf("refresh = %#v, err=%v", refreshed, err)
	}
}

func TestAuthProviderAliasesAndFilenameFallback(t *testing.T) {
	p := authProvider{}
	parsed, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{
		FileName: "custom-file.json",
		RawJSON:  []byte(`{"provider":"qwen","api_key":"sk-alias-key"}`),
	})
	if err != nil || !parsed.Handled || parsed.Auth.ID != "custom-file.json" || parsed.Auth.Attributes["api_key"] != "sk-alias-key" {
		t.Fatalf("alias parse = %#v, err=%v", parsed, err)
	}

	unhandled, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{
		FileName: "other.json",
		RawJSON:  []byte(`{"provider":"other-provider","api_key":"sk-other-key"}`),
	})
	if err != nil || unhandled.Handled {
		t.Fatalf("unhandled parse = %#v, err=%v", unhandled, err)
	}
}

// TestAuthParseValidatesPersistedProduct makes enrollment use the same product
// resolver as discovery: a malformed or endpoint-contradictory declaration
// never reaches Core as a persisted credential.
func TestAuthParseValidatesPersistedProduct(t *testing.T) {
	p := authProvider{}
	for name, raw := range map[string]string{
		"token plan on the coding host": `{"type":"qwen","api_key":"sk-enroll-secret","base_url":"https://coding.dashscope.aliyuncs.com/v1","product":"token-plan"}`,
		"coding plan on the token host": `{"type":"qwen","api_key":"sk-enroll-secret","base_url":"https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1","product":"coding-plan"}`,
		"unknown product":               `{"type":"qwen","api_key":"sk-enroll-secret","base_url":"https://custom.test/v1","product":"enterprise"}`,
		"non-string product":            `{"type":"qwen","api_key":"sk-enroll-secret","base_url":"https://custom.test/v1","product":42}`,
	} {
		parsed, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{Provider: ProviderID, RawJSON: []byte(raw)})
		if err == nil || parsed.Handled {
			t.Fatalf("%s enrolled: %#v, err=%v", name, parsed, err)
		}
		if err.Error() != "qwen auth record declares an unsupported product" || strings.Contains(err.Error(), "sk-enroll-secret") {
			t.Fatalf("%s enrollment error = %q", name, err.Error())
		}
	}

	valid := []byte(`{"type":"qwen","api_key":"sk-enroll-secret","base_url":"https://coding.dashscope.aliyuncs.com/v1","product":"coding-plan"}`)
	parsed, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{Provider: ProviderID, RawJSON: valid})
	if err != nil || !parsed.Handled || string(parsed.Auth.StorageJSON) != string(valid) {
		t.Fatalf("consistent product rejected: %#v, err=%v", parsed, err)
	}
}

func TestAuthProviderMalformedRecognizedInput(t *testing.T) {
	p := authProvider{}
	parsed, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{
		Provider: ProviderID,
		RawJSON:  []byte(`{"type":"qwen","api_key":"sk-malformed-secret-1"`),
	})
	if err == nil || parsed.Handled || strings.Contains(err.Error(), "sk-malformed-secret-1") {
		t.Fatalf("malformed recognized auth = %#v, err=%v", parsed, err)
	}
	if err.Error() != "qwen auth record has invalid JSON" {
		t.Fatalf("malformed recognized auth error = %v", err)
	}

	unrelated, err := p.ParseAuth(context.Background(), pluginapi.AuthParseRequest{
		RawJSON: []byte(`{"type":"qwen","api_key":"sk-malformed-secret-2"`),
	})
	if err != nil || unrelated.Handled {
		t.Fatalf("malformed unrelated auth = %#v, err=%v", unrelated, err)
	}
}

func TestAuthDispatchMethods(t *testing.T) {
	m := NewManager(nil)
	var got pluginapi.AuthParseResponse
	raw, err := m.HandleCall(pluginabi.MethodAuthIdentifier, nil)
	if err != nil || !bytesContain(raw, []byte(ProviderID)) {
		t.Fatalf("identifier = %s, err=%v", raw, err)
	}
	raw, err = m.HandleCall(pluginabi.MethodAuthParse, mustJSON(pluginapi.AuthParseRequest{Provider: ProviderID, RawJSON: []byte(`{"type":"qwen","api_key":"sk-dispatch-1"}`)}))
	if err != nil {
		t.Fatal(err)
	}
	decodeResult(t, raw, &got)
	if !got.Handled || got.Auth.Attributes["api_key"] != "sk-dispatch-1" {
		t.Fatalf("parse dispatch = %#v", got)
	}
	for _, method := range []string{pluginabi.MethodAuthLoginPoll} {
		raw, _ = m.HandleCall(method, []byte(`{}`))
		if env := decodeEnv(t, raw); env.OK || env.Error == nil || env.Error.Code != "unsupported" {
			t.Fatalf("%s = %#v", method, env.Error)
		}
	}
	raw, err = m.HandleCall(pluginabi.MethodAuthRefresh, mustJSON(struct{ pluginapi.AuthRefreshRequest }{pluginapi.AuthRefreshRequest{AuthID: "id", AuthProvider: ProviderID, Attributes: map[string]string{"api_key": "sk-refresh-1"}}}))
	if err != nil {
		t.Fatal(err)
	}
	var refreshed pluginapi.AuthRefreshResponse
	decodeResult(t, raw, &refreshed)
	if refreshed.Auth.ID != "id" || refreshed.Auth.Attributes["api_key"] != "sk-refresh-1" {
		t.Fatalf("refresh dispatch = %#v", refreshed)
	}
}

func TestAuthParseCredentialLabels(t *testing.T) {
	for _, tc := range []struct {
		name, alias, label, want string
	}{
		{"configured alias beats stored label", "Work", "Previous label", "Work"},
		{"missing label", "", "", "dumm...-key"},
		{"old placeholder", "", "Qwen 3", "dumm...-key"},
		{"user-chosen label", "", "My subscription", "My subscription"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil)
			m.cfg = providerConfig(t)
			m.cfg.APIKeys[0].Name = tc.alias
			raw, err := m.HandleCall(pluginabi.MethodAuthParse, mustJSON(pluginapi.AuthParseRequest{
				Provider: "qwen",
				RawJSON:  mustJSON(map[string]string{"type": "qwen", "api_key": "dummy-config-key", "label": tc.label}),
			}))
			if err != nil {
				t.Fatal(err)
			}
			var parsed pluginapi.AuthParseResponse
			decodeResult(t, raw, &parsed)
			if !parsed.Handled || parsed.Auth.Label != tc.want {
				t.Fatalf("parsed label = %q (handled=%v), want %q", parsed.Auth.Label, parsed.Handled, tc.want)
			}
		})
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
func bytesContain(haystack, needle []byte) bool {
	return strings.Contains(string(haystack), string(needle))
}
