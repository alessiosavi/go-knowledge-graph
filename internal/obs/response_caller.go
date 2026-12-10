package obs

import "context"

type responseCallerKey struct{}

type ResponseCallerSource string

const (
	ResponseCallerDirect       ResponseCallerSource = "direct"
	ResponseCallerEdgeAttested ResponseCallerSource = "edge_attested"
)

type ResponsePrincipal struct {
	Name   string
	Source ResponseCallerSource
}

// WithResponseCaller records the caller resolved by the REST middleware.
func WithResponseCaller(ctx context.Context, caller ResponsePrincipal) context.Context {
	return context.WithValue(ctx, responseCallerKey{}, caller)
}

func ResponseCaller(ctx context.Context) ResponsePrincipal {
	caller, _ := ctx.Value(responseCallerKey{}).(ResponsePrincipal)
	return caller
}
