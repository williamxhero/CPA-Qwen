package plugin

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// fork-requirement: QWEN-17

func TestVersionFilesAgree(t *testing.T) {
	body, err := os.ReadFile("../../VERSION")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(body))
	if !regexp.MustCompile(`\A(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\z`).MatchString(want) {
		t.Fatalf("VERSION = %q, want standalone major.minor.patch", want)
	}
	if generatedVersion != want {
		t.Fatalf("compiled version = %q, VERSION = %q; run the hub ops/update-versions.ps1", generatedVersion, want)
	}
	m := NewManager(nil)
	t.Cleanup(func() { _, _ = m.HandleCall(pluginabi.MethodPluginShutdown, nil) })
	raw, err := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleBody(providerYAML))
	if err != nil {
		t.Fatal(err)
	}
	var result registrationResult
	decodeResult(t, raw, &result)
	if result.Metadata.Version != want {
		t.Fatalf("registration version = %q, VERSION = %q", result.Metadata.Version, want)
	}
}
