package bailianquota

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTokenPlanOnly(t *testing.T) {
	client := testClient()
	calls := 0
	client.RunBL = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		calls++
		if !reflect.DeepEqual(args, []string{"usage", "token-plan", "--output", "json"}) {
			t.Fatal(args)
		}
		return []byte(blUsage), nil, nil
	}
	cache := filepath.Join(t.TempDir(), "quota.json")
	var out bytes.Buffer
	code := runCLI(context.Background(), []string{"--source", "token-plan", "--bl-path", "synthetic-bl", "--cache-file", cache}, &out, io.Discard, client)
	var result Result
	if code != 0 || calls != 1 || json.Unmarshal(out.Bytes(), &result) != nil || result.Source != TokenPlanSource || len(result.Windows) != 1 || result.Windows[0].Window != "1month" {
		t.Fatal("missing direct Token Plan result", code, calls)
	}
}

func TestPlanAutoPrefersCodingPlan(t *testing.T) {
	client := testClient()
	var calls [][]string
	client.RunBL = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		calls = append(calls, append([]string{}, args...))
		if !reflect.DeepEqual(args, []string{"usage", "coding-plan", "--output", "json"}) {
			t.Fatalf("unexpected command %v", args)
		}
		return []byte(codingBLFixture), nil, nil
	}
	cache := filepath.Join(t.TempDir(), "quota.json")
	var out bytes.Buffer
	code := runCLI(context.Background(), []string{"--source", "plan-auto", "--bl-path", "synthetic-bl", "--cache-file", cache, "--timeout", "15s"}, &out, io.Discard, client)
	if code != 0 {
		t.Fatalf("plan-auto coding success failed: %d %s", code, out.String())
	}
	assertCodingBLReading(t, out.Bytes())
	saved, err := os.ReadFile(cache)
	if err != nil || !bytes.Equal(saved, out.Bytes()) {
		t.Fatal("coding cache mismatch", err)
	}
	if len(calls) != 1 {
		t.Fatalf("token-plan was queried after coding success: %v", calls)
	}
}

func TestPlanAutoFallsBackToTokenPlanOnInvalidQuota(t *testing.T) {
	client := testClient()
	var calls [][]string
	client.RunBL = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		calls = append(calls, append([]string{}, args...))
		switch {
		case reflect.DeepEqual(args, []string{"usage", "coding-plan", "--output", "json"}):
			return []byte(`{}`), nil, nil
		case reflect.DeepEqual(args, []string{"usage", "token-plan", "--output", "json"}):
			return []byte(blUsage), nil, nil
		default:
			t.Fatalf("unexpected command %v", args)
			return nil, nil, nil
		}
	}
	cache := filepath.Join(t.TempDir(), "quota.json")
	var out bytes.Buffer
	code := runCLI(context.Background(), []string{"--source", "plan-auto", "--bl-path", "synthetic-bl", "--cache-file", cache, "--timeout", "15s"}, &out, io.Discard, client)
	if code != 0 {
		t.Fatalf("token fallback failed: %d %s", code, out.String())
	}
	var result Result
	if json.Unmarshal(out.Bytes(), &result) != nil || result.Source != TokenPlanSource || len(result.Windows) != 1 || result.Windows[0].Window != "1month" {
		t.Fatalf("wanted token-plan monthly reading, got %s", out.String())
	}
	saved, err := os.ReadFile(cache)
	if err != nil || !bytes.Equal(bytes.TrimSpace(saved), bytes.TrimSpace(out.Bytes())) {
		t.Fatal("token cache mismatch", err, string(saved), out.String())
	}
	if len(calls) != 2 {
		t.Fatalf("expected coding then token queries, got %v", calls)
	}
	var attempt codingPlanCacheAttempt
	body, err := os.ReadFile(cache + ".attempt.json")
	if err != nil || json.Unmarshal(body, &attempt) != nil || attempt.State != "success" || attempt.CacheSHA256 == "" {
		t.Fatalf("token success must publish a success attempt: %v %s", err, body)
	}
}

func TestPlanAutoDoesNotFallbackOnNotLoggedIn(t *testing.T) {
	client := testClient()
	var calls [][]string
	client.RunBL = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		calls = append(calls, append([]string{}, args...))
		return []byte(`{"error":{"code":3,"message":"private-secret"}}`), nil, fakeExitError{code: 3}
	}
	cache := filepath.Join(t.TempDir(), "quota.json")
	var out bytes.Buffer
	code := runCLI(context.Background(), []string{"--source", "plan-auto", "--bl-path", "synthetic-bl", "--cache-file", cache, "--timeout", "15s"}, &out, io.Discard, client)
	if code != 1 {
		t.Fatalf("not_logged_in became success: %d %s", code, out.String())
	}
	assertBLFailure(t, out.Bytes(), "not_logged_in")
	if len(calls) != 1 || strings.Contains(out.String(), "private-secret") {
		t.Fatalf("fallback or leak: %v %s", calls, out.String())
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatal("not_logged_in wrote a cache")
	}
}

func TestPlanAutoNoActivePlanWhenBothMissing(t *testing.T) {
	client := testClient()
	client.RunBL = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if reflect.DeepEqual(args, []string{"usage", "coding-plan", "--output", "json"}) {
			return []byte(`{}`), nil, nil
		}
		return []byte(`{}`), nil, nil
	}
	cache := filepath.Join(t.TempDir(), "quota.json")
	prior := []byte(`{"source":"bl","observedAt":"2026-11-06T14:55:04+08:00","windows":[{"window":"1month","usedPercent":1,"resetTime":"2026-12-18T00:00:00+08:00"}],"notes":[]}`)
	if err := os.WriteFile(cache, prior, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := runCLI(context.Background(), []string{"--source", "plan-auto", "--bl-path", "synthetic-bl", "--cache-file", cache, "--timeout", "15s"}, &out, io.Discard, client)
	if code != 1 {
		t.Fatalf("empty plans became success: %d %s", code, out.String())
	}
	assertBLFailure(t, out.Bytes(), "invalid_quota")
	saved, _ := os.ReadFile(cache)
	if !bytes.Equal(saved, prior) {
		t.Fatal("failed auto refresh replaced the prior reading")
	}
}

func TestPlanAutoRejectsMixedFlags(t *testing.T) {
	var out bytes.Buffer
	code := RunCLI(context.Background(), []string{"--source", "plan-auto", "--protocol", CodingPlanProtocol, "--bl-path", "synthetic", "--cache-file", "x"}, &out, io.Discard)
	if code != 1 {
		t.Fatal(code, out.String())
	}
	assertBLFailure(t, out.Bytes(), "needs_configuration")
}

func TestPlanAutoRequiresCacheFile(t *testing.T) {
	client := testClient()
	client.Now = func() time.Time { return observed }
	var out bytes.Buffer
	code := runCLI(context.Background(), []string{"--source", "plan-auto", "--bl-path", "synthetic", "--timeout", "15s"}, &out, io.Discard, client)
	if code != 1 {
		t.Fatal(code, out.String())
	}
	assertBLFailure(t, out.Bytes(), "needs_configuration")
}
