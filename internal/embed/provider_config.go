package embed

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

// allowedFurlsModels is the embeddings service's model allowlist: anything
// else 400s every call, so a non-allowlisted model fails at startup.
var allowedFurlsModels = map[string]bool{"gemini-embedding-2": true}

// validateFurl rejects a missing or non-http(s) Function URL, naming the
// environment variable to fix (the raw value is never echoed: the URL is a
// capability).
func validateFurl(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("embedder furls: %s must be a valid http(s) URL", name)
	}
	return nil
}

// FromConfigWithQueryTransport builds the configured provider and meters only query requests when a transport is supplied.
func FromConfigWithQueryTransport(cfg config.Config, transport http.RoundTripper) (Provider, error) {
	switch cfg.Embedder.Provider {
	case "", "openai":
		return newOpenAI(cfg, transport), nil
	case "furls":
		if err := validateFurl("EMBED_PRODUCT_FURL", cfg.Embedder.ProductFURL); err != nil {
			return nil, err
		}
		if err := validateFurl("EMBED_QUERY_FURL", cfg.Embedder.QueryFURL); err != nil {
			return nil, err
		}
		if cfg.Embedder.APIKey == "" {
			return nil, errors.New("embedder furls: EMBED_API_KEY must be set (keep it in .env; never commit it)")
		}
		if m := cfg.Embedder.Model; m != "" && !allowedFurlsModels[m] {
			return nil, fmt.Errorf("embedder furls: GKG_EMBEDDER_MODEL %q is not allowed by the embeddings service (allowed: gemini-embedding-2)", m)
		}
		return newFurls(cfg, nil, transport), nil
	default:
		return nil, fmt.Errorf("embedder: unknown provider %q (want openai or furls)", cfg.Embedder.Provider)
	}
}
