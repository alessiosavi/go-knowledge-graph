package embed

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

var (
	ErrRateLimited   = errors.New("embed: rate limited")
	ErrTransport     = errors.New("embed: transport failure")
	ErrInputRejected = errors.New("embed: request rejected its inputs")
)

// HTTPError describes a rejected response or a response carrying a retry hint.
type HTTPError struct {
	Status     int
	RetryAfter time.Duration
	ReceivedAt time.Time
}

func (e HTTPError) Error() string { return fmt.Sprintf("embed: furls: HTTP %d", e.Status) }

func (e HTTPError) RetryDelay() time.Duration { return e.RetryAfter }

func (e HTTPError) ResponseTime() time.Time { return e.ReceivedAt }

func (e HTTPError) Is(target error) bool {
	switch e.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return target == ErrInputRejected
	case http.StatusTooManyRequests:
		return target == ErrRateLimited
	default:
		return false
	}
}
