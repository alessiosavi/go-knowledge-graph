package obs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
)

const AskIDHeader = "X-Gkg-Ask-Id"

type responseRequestKey struct{}

// ResponseRequest identifies one Responses request in the handler and access log.
type ResponseRequest struct {
	ID     string
	Caller string
}

func WithResponseRequest(ctx context.Context, req ResponseRequest) context.Context {
	return context.WithValue(ctx, responseRequestKey{}, req)
}

func ResponseRequestFrom(ctx context.Context) (ResponseRequest, bool) {
	req, ok := ctx.Value(responseRequestKey{}).(ResponseRequest)
	return req, ok
}

// NewAgentResponseID supplies the ask ID until T1's ask lifecycle lands.
func NewAgentResponseID() string {
	var randomBytes [12]byte
	rand.Read(randomBytes[:])
	return "ask_" + hex.EncodeToString(randomBytes[:])
}
