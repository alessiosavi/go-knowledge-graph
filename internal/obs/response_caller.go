package obs

import "context"

type responseCallerKey struct{}

// WithResponseCaller records the caller resolved by the REST middleware.
func WithResponseCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, responseCallerKey{}, caller)
}

func ResponseCaller(ctx context.Context) string {
	caller, _ := ctx.Value(responseCallerKey{}).(string)
	return caller
}
