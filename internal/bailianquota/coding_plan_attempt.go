package bailianquota

import (
	"errors"
	"os"
	"path/filepath"
)

// A receipt binds cache production/freshness only, never selected-key/account
// authority. Same-cache producers must be externally serialized.
type codingPlanCacheAttempt struct {
	Version     int    `json:"version"`
	State       string `json:"state"`
	StartedAt   string `json:"startedAt"`
	CompletedAt string `json:"completedAt,omitempty"`
	ObservedAt  string `json:"observedAt,omitempty"`
	CacheSHA256 string `json:"cacheSHA256,omitempty"`
	// ErrorCode is a bounded classification of the terminal failure, never
	// helper text or account data. It is absent from running and success frames
	// and is cleared by the next successful attempt.
	ErrorCode string `json:"errorCode,omitempty"`
}

// codingPlanAttemptErrorCodes is the fixed set a terminal failed receipt may
// publish. It stays a diagnostic fact: cache read codes, transport and
// maintenance codes are deliberately absent so a stale, corrupt or unwritable
// cache can never read as a login or quota statement.
var codingPlanAttemptErrorCodes = map[string]bool{
	"not_logged_in":       true,
	"timeout":             true,
	"invalid_quota":       true,
	"invalid_response":    true,
	"needs_configuration": true,
}

// codingPlanAttemptErrorCode returns the allowlisted Failure code carried by
// err, or "" when err carries no controlled classification.
func codingPlanAttemptErrorCode(err error) string {
	var failure *Failure
	if !errors.As(err, &failure) || !codingPlanAttemptErrorCodes[failure.Code] {
		return ""
	}
	return failure.Code
}

func writeCodingPlanAttempt(cachePath string, attempt codingPlanCacheAttempt) error {
	path := cachePath + ".attempt.json"
	file, err := os.CreateTemp(filepath.Dir(path), ".coding-plan-attempt-*")
	if err != nil {
		return failure("cache_attempt_error", "cannot_publish_coding_plan_cache_attempt")
	}
	defer os.Remove(file.Name())
	if err := writeJSON(file, false, attempt); err != nil {
		file.Close()
		return failure("cache_attempt_error", "cannot_publish_coding_plan_cache_attempt")
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return failure("cache_attempt_error", "cannot_publish_coding_plan_cache_attempt")
	}
	if err := file.Close(); err != nil {
		return failure("cache_attempt_error", "cannot_publish_coding_plan_cache_attempt")
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return failure("cache_attempt_error", "cannot_publish_coding_plan_cache_attempt")
	}
	return nil
}
