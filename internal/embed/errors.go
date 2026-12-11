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

// HTTPError is a non-success response from the single-request embed path.
type HTTPError struct {
	Status     int
	RetryAfter time.Duration
}

func (e HTTPError) Error() string { return fmt.Sprintf("embed: furls: HTTP %d", e.Status) }

func (e HTTPError) RetryDelay() time.Duration { return e.RetryAfter }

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
