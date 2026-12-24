package llmusage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// RateLimitStop records the first rate limit without retaining provider content.
type RateLimitStop struct {
	At         time.Time `json:"at"`
	RunID      string    `json:"run_id"`
	ID         string    `json:"id"`
	Source     string    `json:"source"`
	Status     int       `json:"status"`
	Code       string    `json:"code,omitempty"`
	RetryAfter string    `json:"retry_after"`
}

func (s *RateLimitStop) Error() string {
	if s.Code != "" {
		return fmt.Sprintf("HTTP %d (%s) from %s for %q", s.Status, s.Code, s.Source, s.ID)
	}
	return fmt.Sprintf("HTTP %d from %s for %q", s.Status, s.Source, s.ID)
}

func latchRateLimit(req *http.Request, resp *http.Response, source, code string) {
	var err error = &RateLimitStop{At: time.Now().UTC(), ID: requestID(req.Context()),
		Source: source, Status: resp.StatusCode, Code: code, RetryAfter: retryAfterHint(resp.Header.Get("Retry-After"))}
	dispatchMu.Lock()
	defer dispatchMu.Unlock()
	// A request admitted before a budget stop can still report a rate limit.
	var first *RateLimitStop
	if !errors.As(checkLedger(), &first) {
		ledgerStop.Store(&err)
	}
}

// retryAfterHint keeps the two forms the header may have, seconds or a date,
// so no other provider text reaches the stop file.
func retryAfterHint(header string) string {
	if _, err := strconv.ParseUint(header, 10, 32); err == nil {
		return header
	}
	if _, err := http.ParseTime(header); err == nil {
		return header
	}
	return ""
}

func rateLimitCode(raw json.RawMessage) string {
	var reported struct {
		Code   json.RawMessage `json:"code"`
		Status json.RawMessage `json:"status"`
		Type   json.RawMessage `json:"type"`
	}
	if json.Unmarshal(raw, &reported) != nil {
		return ""
	}
	for _, raw := range []json.RawMessage{reported.Code, reported.Status, reported.Type} {
		if string(raw) == "429" || string(raw) == `"429"` {
			return "429"
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			continue
		}
		switch {
		case strings.EqualFold(value, "RESOURCE_EXHAUSTED"):
			return "RESOURCE_EXHAUSTED"
		case strings.EqualFold(value, "rate_limit_exceeded"):
			return "rate_limit_exceeded"
		case strings.EqualFold(value, "rate_limited"):
			return "rate_limited"
		}
	}
	return ""
}

// CheckEvalStopFile returns the eval exit code for an existing or inaccessible marker.
func CheckEvalStopFile(path, command string, stderr io.Writer) int {
	if path == "" {
		return 0
	}
	if _, err := os.Lstat(path); err == nil {
		fmt.Fprintf(stderr, "%s: stop file already exists: %s\n", command, path)
		return 5
	} else if !os.IsNotExist(err) {
		fmt.Fprintf(stderr, "%s: inspect stop file: %v\n", command, err)
		return 2
	}
	// Without its folder the marker could not be written after a rate limit.
	if info, err := os.Stat(filepath.Dir(path)); err != nil || !info.IsDir() {
		fmt.Fprintf(stderr, "%s: the stop file folder does not exist: %s\n", command, filepath.Dir(path))
		return 2
	}
	return 0
}

// WriteEvalStopFile persists the first rate-limit marker without overwriting it.
func WriteEvalStopFile(path, runID string, stop *RateLimitStop) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	marker := *stop
	marker.RunID = runID
	err = json.NewEncoder(f).Encode(marker)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return SyncParentDir(path)
}

// SyncParentDir makes a newly created file's directory entry durable.
func SyncParentDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// EmbeddingRateLimitObserver lets a query adapter report rate limits that
// it decodes in its provider's response format.
func (t *EmbeddingTransport) EmbeddingRateLimitObserver(req *http.Request, resp *http.Response) func(string) {
	if !t.stopOn429 {
		return nil
	}
	return func(code string) { latchRateLimit(req, resp, "embeddings", code) }
}
