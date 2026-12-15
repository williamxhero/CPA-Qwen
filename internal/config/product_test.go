package config

import "testing"

func TestLoadAllowsOmittedAPIKeysForCoreOwnedCredentials(t *testing.T) {
	// Core persists one credential per connection; an installation that owns
	// no plugin-level key must still load.
	c, err := Load([]byte("command: quota-stub\n"))
	if err != nil {
		t.Fatalf("omitted api-keys must load: %v", err)
	}
	if len(c.APIKeys) != 0 || c.BaseURLConfigured {
		t.Fatalf("unexpected core-owned config: %#v", c)
	}
	// An explicitly empty list is still an operator configuration error: it
	// declares key material that does not exist.
	if _, err := Load([]byte("api-keys: []\ncommand: stub\n")); err == nil {
		t.Fatal("explicitly empty api-keys must stay an error")
	}
	c, err = Load([]byte("base-url: https://example.test/v1\ncommand: quota-stub\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.BaseURLConfigured {
		t.Fatal("explicit base-url was not recorded")
	}
}

func TestInferProductOnlyForOfficialEndpoints(t *testing.T) {
	for _, tc := range []struct {
		base string
		want Product
	}{
		{DefaultBaseURL, ProductTokenPlan},
		{"https://token-plan.cn-shanghai.maas.aliyuncs.com/compatible-mode/v1", ProductTokenPlan},
		{"https://token-plan.maas.qianwenaiapi.com/compatible-mode/v1", ProductTokenPlan},
		{"https://token-plan.maas.qwencloudapi.com/compatible-mode/v1", ProductTokenPlan},
		{"https://TOKEN-PLAN.MAAS.QWENCLOUDAPI.COM./compatible-mode/v1", ProductTokenPlan},
		{"https://coding.dashscope.aliyuncs.com/v1", ProductCodingPlan},
		{"https://coding-intl.dashscope.aliyuncs.com/v1", ProductCodingPlan},
		{"https://maas.qianwenaiapi.com/compatible-mode/v1", ProductUnknown},
		{"https://maas.qwencloudapi.com/compatible-mode/v1", ProductUnknown},
		{"https://token-plan.cn-beijing.maas.qianwenaiapi.com/compatible-mode/v1", ProductUnknown},
		{"https://token-plan.maas.qwencloudapi.com.example.test/compatible-mode/v1", ProductUnknown},
		{"https://custom.test/v1", ProductUnknown},
		{"http://127.0.0.1:8080/v1", ProductUnknown},
	} {
		if got := InferProduct(tc.base); got != tc.want {
			t.Fatalf("InferProduct(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
	coding, err := ParseProduct("coding-plan")
	if err != nil || coding != ProductCodingPlan {
		t.Fatalf("ParseProduct(coding-plan) = %q, %v", coding, err)
	}
	token, err := ParseProduct(" Token-Plan ")
	if err != nil || token != ProductTokenPlan {
		t.Fatalf("ParseProduct(Token-Plan) = %q, %v", token, err)
	}
	if _, err := ParseProduct("enterprise"); err == nil {
		t.Fatal("unknown product must be rejected instead of guessed")
	}
	if _, err := ParseProduct(""); err != nil {
		t.Fatalf("empty product means unset, not invalid: %v", err)
	}
}
