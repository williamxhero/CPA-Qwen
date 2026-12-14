package bailianquota

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"os"
	"strings"
	"time"
)

// plan-auto is the refresh producer lane: try Coding Plan first, and only when
// that reading is absent (invalid_quota) fall back to Token Plan monthly BL.
// It never invents Coding Plan three-window data from Token Plan percentages.
func runPlanAutoCLI(ctx context.Context, flags *flag.FlagSet, stdout, stderr io.Writer, client *Client, pretty bool, timeout time.Duration, blPath, cacheFile string) int {
	allowed := true
	blPathSet := false
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "bl-path":
			blPathSet = true
		case "source", "json", "pretty", "timeout", "cache-file":
		default:
			allowed = false
		}
	})
	if !allowed || flags.NArg() != 0 || timeout <= 0 || !blPathSet || strings.TrimSpace(blPath) == "" || strings.TrimSpace(cacheFile) == "" {
		return writeError(stdout, pretty, failure("needs_configuration", "plan_auto_requires_bl_path_cache_file_and_timeout"))
	}
	attempt := codingPlanCacheAttempt{Version: 1, State: "running", StartedAt: client.Now().UTC().Format(time.RFC3339Nano)}
	failAttempt := func(err error) int {
		failed := codingPlanCacheAttempt{Version: 1, State: "failed", StartedAt: attempt.StartedAt, CompletedAt: client.Now().UTC().Format(time.RFC3339Nano), ErrorCode: codingPlanAttemptErrorCode(err)}
		if receiptErr := writeCodingPlanAttempt(cacheFile, failed); receiptErr != nil {
			err = receiptErr
		}
		return writeError(stdout, pretty, err)
	}
	if err := writeCodingPlanAttempt(cacheFile, attempt); err != nil {
		return failAttempt(err)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if flags.Lookup("source").Value.String() == "plan-auto" {
		coding, codingErr := client.fetchCodingPlanBL(fetchCtx, blPath)
		if codingErr == nil {
			hash, err := writeCodingPlanCache(cacheFile, coding)
			if err != nil {
				return failAttempt(err)
			}
			attempt.State = "success"
			attempt.CompletedAt = client.Now().UTC().Format(time.RFC3339Nano)
			attempt.ObservedAt, attempt.CacheSHA256 = coding.ObservedAt, hash
			if err := writeCodingPlanAttempt(cacheFile, attempt); err != nil {
				return failAttempt(err)
			}
			if writeJSON(stdout, pretty, coding) != nil {
				return failAttempt(failure("output_error", "cannot_write_coding_plan_result"))
			}
			return 0
		}
		if !isInvalidQuota(codingErr) {
			return failAttempt(codingErr)
		}
	}
	token, tokenErr := client.FetchBL(fetchCtx, blPath, false)
	if tokenErr != nil {
		if isInvalidQuota(tokenErr) || failureCode(tokenErr) == "invalid_response" {
			return failAttempt(failure("invalid_quota", "no_active_coding_or_token_plan"))
		}
		return failAttempt(tokenErr)
	}
	token.Source = TokenPlanSource
	if err := writeCache(cacheFile, token); err != nil {
		return failAttempt(err)
	}
	body, err := os.ReadFile(cacheFile)
	if err != nil {
		return failAttempt(failure("cache_file_error", "cannot_hash_token_plan_cache"))
	}
	sum := sha256.Sum256(body)
	attempt.State = "success"
	attempt.CompletedAt = client.Now().UTC().Format(time.RFC3339Nano)
	attempt.ObservedAt, attempt.CacheSHA256 = token.ObservedAt, hex.EncodeToString(sum[:])
	if err := writeCodingPlanAttempt(cacheFile, attempt); err != nil {
		return failAttempt(err)
	}
	if writeJSON(stdout, pretty, token) != nil {
		return failAttempt(failure("output_error", "cannot_write_token_plan_result"))
	}
	return 0
}

func isInvalidQuota(err error) bool {
	return failureCode(err) == "invalid_quota"
}

func failureCode(err error) string {
	var known *Failure
	if !errors.As(err, &known) {
		return ""
	}
	return known.Code
}
