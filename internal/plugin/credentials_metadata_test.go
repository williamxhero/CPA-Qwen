package plugin

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// fork-requirement: QWEN-10
// fork-requirement: QWEN-17

func TestRegistrationUsesCanonicalRepositoryAndPreservesRuntimeID(t *testing.T) {
	m, _ := credentialHost(t)
	defer m.HandleCall(pluginabi.MethodPluginShutdown, nil)
	raw, err := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleBody(providerYAML))
	if err != nil {
		t.Fatal(err)
	}
	var registration registrationResult
	decodeResult(t, raw, &registration)
	if registration.Metadata.GitHubRepository != "https://github.com/williamxhero/CPA-Qwen" {
		t.Fatalf("stale repository metadata: %s", registration.Metadata.GitHubRepository)
	}
	if registration.Metadata.Logo != "/v0/resource/plugins/cpa-credential-qwen/logo.svg" {
		t.Fatal("runtime plugin ID changed")
	}
	raw, _ = m.HandleCall(pluginabi.MethodAuthLoginStart, []byte(`{}`))
	if !decodeEnv(t, raw).OK || !strings.Contains(string(raw), "/v0/management/plugins/cpa-credential-qwen/credentials") {
		t.Fatal("runtime credential route changed")
	}
}

func TestRegistrationKeepsQuotaGenerationHostOwned(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Exercise real registration and quota wire behavior for each configuration.
	// Only the helper executable is synthetic; the host's enrollment policy is
	// deliberately not modeled here.
	const allFields = "resource-id: test-resource, identity-version: 1, credential-version: 2, config-version: 3, membership-version: 4"
	for _, tc := range []struct{ name, enrollment string }{
		{"complete", "quota-resource-bindings: [{" + allFields + "}]"},
		{"id-only", "quota-resource-bindings: [{resource-id: test-resource}]"},
		{"legacy-ids", "quota-resource-ids: [test-resource]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := credentialHost(t)
			t.Cleanup(func() { _, _ = m.HandleCall(pluginabi.MethodPluginShutdown, nil) })
			config := fmt.Sprintf(`api-keys: [{value: dummy-config-key}]
command: %q
command-args: ['-test.run=^TestQuotaCommandHelper$', '--', '--quota-stub', 'coding', '--source=coding-plan', '--protocol=qwen-coding-plan-v1', '--bl-path=synthetic', '--cache-file=synthetic']
%s
`, exe, tc.enrollment)
			raw, err := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleBody(config))
			if err != nil {
				t.Fatal(err)
			}
			var result registrationResult
			decodeResult(t, raw, &result)
			advertised := 0
			for _, field := range result.Metadata.ConfigFields {
				switch field.Name {
				case "quota-resource-ids":
					t.Error("registration advertises the retired ID-only input")
				case "quota-resource-bindings":
					advertised++
					if field.Type != "array" || field.Default != nil {
						t.Errorf("expected an explicit array with no automatic enrollment: %#v", field)
					}
					for _, name := range []string{"resource-id", "identity-version", "credential-version", "config-version", "membership-version"} {
						if !strings.Contains(field.Description, name) {
							t.Errorf("registration omits required generation field %q", name)
						}
					}
				}
			}
			if advertised != 1 {
				t.Errorf("expected one resource generation config field, got %d", advertised)
			}
			assertNativeCLIQuotaCandidate(t, m)
			resp, cards := managementUsage(t, m, `{}`)
			if resp.StatusCode != 200 || len(cards) != 1 {
				t.Fatalf("expected a legacy credential card: HTTP %d %s", resp.StatusCode, resp.Body)
			}
			assertLegacyQuotaCardUnbound(t, cards[0])
		})
	}
}
