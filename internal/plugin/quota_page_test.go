package plugin

import (
	"context"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// fork-requirement: QWEN-15

func TestManagementQuotaPageRendersOffline(t *testing.T) {
	resp, err := NewManager(nil).HandleManagement(context.Background(), pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/cpa-credential-qwen/quota",
	})
	if err != nil || resp.StatusCode != http.StatusOK || resp.Headers.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("quota resource: HTTP %d, headers %v, error %v", resp.StatusCode, resp.Headers, err)
	}
	// Execute the served HTML, not a duplicated renderer. Node is required for
	// this offline contract test; a missing executable is not a passing skip.
	cmd := exec.CommandContext(t.Context(), "node", "testdata/quota-page.cjs")
	cmd.Stdin = strings.NewReader(string(resp.Body))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("offline quota page: %v\n%s", err, out)
	}
}
