package plugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cpa-credential-qwen/internal/config"
)

// fork-requirement: QWEN-06
// fork-requirement: QWEN-08

func TestTokenPlanCacheIdentity(t *testing.T) {
	m := commandManager(t, "coding")
	cache := filepath.Join(t.TempDir(), "quota.json")
	m.cfg.CommandArgs = []string{"--source", "token-plan", "--protocol", "qwen-token-plan-v1", "--cache-file", cache, "--cache-only", "--max-age=45m"}
	for _, source := range []string{"bl", "token-plan"} {
		now := time.Now().UTC()
		body := fmt.Sprintf(`{"source":%q,"observedAt":%q,"windows":[{"window":"1month","usedPercent":25,"resetTime":%q}]}`, source, now.Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano))
		if err := os.WriteFile(cache, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		r, ok := monthlyBLQuota(m.cfg)
		if ok != (source == "token-plan") || ok && r.Protocol != "qwen-token-plan-v1" {
			t.Fatal(source, ok, r.Protocol)
		}
	}
}

func TestQwenCloudTokenPlanDoesNotUseBailianQuotaCache(t *testing.T) {
	for _, tc := range []struct {
		commandSource string
		protocol      string
		cacheSource   string
	}{
		{"token-plan", "qwen-token-plan-v1", "token-plan"},
		{"coding-plan", "qwen-coding-plan-v1", "bl"},
	} {
		t.Run(tc.commandSource, func(t *testing.T) {
			dir := t.TempDir()
			cache := filepath.Join(dir, "quota.json")
			now := time.Now().UTC()
			body := fmt.Sprintf(`{"source":%q,"observedAt":%q,"windows":[{"window":"1month","usedPercent":25,"resetTime":%q}]}`, tc.cacheSource, now.Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano))
			if err := os.WriteFile(cache, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			m := commandManager(t, "coding")
			m.cfg.Command = filepath.Join(dir, "no-network-helper")
			m.cfg.CommandArgs = []string{"--source=" + tc.commandSource, "--protocol=" + tc.protocol, "--cache-file=" + cache, "--cache-only", "--max-age=45m"}
			if got, err := m.FetchQuota(context.Background(), quotaRequest()); err != nil || len(got.Groups) != 1 {
				t.Fatalf("Bailian quota control = %+v, %v", got, err)
			}
			for _, hostname := range []string{"token-plan.maas.qianwenaiapi.com", "token-plan.maas.qwencloudapi.com"} {
				base := "https://" + hostname + "/compatible-mode/v1"
				for _, product := range []string{"", "token-plan"} {
					req := quotaRequest()
					req.StorageJSON = storageJSON(t, "dummy-selected-key", base, product)
					got, err := m.FetchQuota(context.Background(), req)
					if err == nil || err.Error() != "needs_configuration: qwencloud_quota_unsupported" || len(got.Groups) != 0 || got.Subscription != nil {
						t.Fatalf("quota for %s product %q = %+v, %v", hostname, product, got, err)
					}
				}
			}
			m.cfg.QuotaSource = config.QuotaSourceManager
			if got, err := m.FetchQuota(context.Background(), quotaRequest()); err == nil || err.Error() != "needs_configuration: account_authority_unverified" || len(got.Groups) != 0 || got.Subscription != nil {
				t.Fatalf("manager mode used the legacy Bailian cache: %+v, %v", got, err)
			}
		})
	}
}

func TestMonthlyBLQuotaSkippedForCodingPlanProduct(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "qwen-quota.json")
	now := time.Now().UTC()
	observed := now.Add(-time.Minute).Format(time.RFC3339Nano)
	reset := now.Add(24 * time.Hour).Format(time.RFC3339Nano)
	body := fmt.Sprintf(`{"source":"bl","observedAt":%q,"windows":[{"window":"1month","usedPercent":25,"resetTime":%q}]}`, observed, reset)
	if err := os.WriteFile(cache, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	m := commandManager(t, "coding")
	m.cfg.Command = filepath.Join(dir, "no-network-helper")
	m.cfg.CommandArgs = []string{"--source=coding-plan", "--protocol=qwen-coding-plan-v1", "--cache-file=" + cache, "--cache-only", "--max-age=45m"}
	req := quotaRequest()
	req.StorageJSON = []byte(`{"api_key":"dummy-selected-key","base_url":"https://coding.dashscope.aliyuncs.com/v1","product":"coding-plan"}`)
	req.Attributes = map[string]string{"api_key": "dummy-selected-key", "base_url": "https://coding.dashscope.aliyuncs.com/v1"}
	_, err := m.FetchQuota(context.Background(), req)
	if err == nil {
		t.Fatal("coding-plan product accepted a Token Plan monthly cache")
	}
}

func TestMonthlyBLQuotaReadsTheSingleStoredWindow(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "qwen-quota.json")
	now := time.Now().UTC()
	observed := now.Add(-time.Minute).Format(time.RFC3339Nano)
	reset := now.Add(24 * time.Hour).Format(time.RFC3339Nano)
	window := fmt.Sprintf(`{"window":"1month","usedPercent":25,"resetTime":%q}`, reset)
	body := fmt.Sprintf(`{"source":"bl","observedAt":%q,"windows":[%s]}`, observed, window)
	for _, tc := range []struct {
		name, body string
		options    []string
		want       bool
	}{
		{"space-separated", body, []string{"--cache-only", "--max-age", "45m"}, true},
		{"equals-separated", body, []string{"--cache-only=true", "--max-age=45m"}, true},
		{"cache-only-absent", body, []string{"--max-age=45m"}, false},
		{"cache-only-false", body, []string{"--cache-only=false", "--max-age=45m"}, false},
		{"missing-max-age", body, []string{"--cache-only"}, false},
		{"excess-max-age", body, []string{"--cache-only", "--max-age=46m"}, false},
		{"two-windows", strings.Replace(body, window, window+","+window, 1), nil, false},
		{"wrong-window", strings.Replace(body, "1month", "5h", 1), nil, false},
		{"invalid-percentage", strings.Replace(body, `"usedPercent":25`, `"usedPercent":101`, 1), nil, false},
		{"wrong-source", strings.Replace(body, `"bl"`, `"bsk"`, 1), nil, false},
		{"future-observation", strings.Replace(body, observed, reset, 1), nil, false},
		{"expired-observation", strings.Replace(body, observed, now.Add(-time.Hour).Format(time.RFC3339Nano), 1), nil, false},
		{"past-reset", strings.Replace(body, reset, observed, 1), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(cache, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			options := tc.options
			if options == nil {
				options = []string{"--cache-only", "--max-age=45m"}
			}
			m := commandManager(t, "coding")
			m.cfg.Command = filepath.Join(dir, "no-network-helper")
			m.cfg.CommandArgs = append([]string{"--source=coding-plan", "--protocol=qwen-coding-plan-v1", "--cache-file=" + cache}, options...)
			got, err := m.FetchQuota(context.Background(), quotaRequest())
			if !tc.want {
				if err == nil || len(got.Groups) != 0 {
					t.Fatalf("invalid local cache became quota: %+v, %v", got, err)
				}
				return
			}
			if err != nil || len(got.Groups) != 1 || len(got.Groups[0].Buckets) != 1 {
				t.Fatalf("wanted exactly one quota bucket: %+v, %v", got, err)
			}
			if got.Subscription == nil || got.Subscription.Plan != "token-plan" {
				t.Fatalf("wanted token-plan subscription label, got %+v", got.Subscription)
			}
			if bucket := got.Groups[0].Buckets[0]; bucket.Window != "billing_month" || bucket.RemainingFraction != 0.75 || bucket.ResetTime != reset {
				t.Fatalf("wanted the stored monthly reading, got %+v", bucket)
			}
		})
	}
}
