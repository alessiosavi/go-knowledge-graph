package settings

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
)

func SHA256(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func Secret(value string) string {
	if value == "" {
		return "<unset>"
	}
	return "<set>"
}

// Endpoint URLs can carry credentials in userinfo or query parameters.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return Secret(raw)
	}
	query := redactSettingsQuery(u.RawQuery)
	if u.User == nil && query == u.RawQuery {
		return raw
	}
	u.RawQuery = query
	if u.User == nil {
		return u.String()
	}
	user := Secret(u.User.Username())
	userinfo := user
	if password, ok := u.User.Password(); ok {
		marker := Secret(password)
		u.User = url.UserPassword(user, marker)
		userinfo += ":" + marker
	} else {
		u.User = url.User(user)
	}
	// URL.String escapes userinfo but writes RawQuery verbatim.
	return strings.Replace(u.String(), "//"+u.User.String()+"@", "//"+userinfo+"@", 1)
}

func redactSettingsQuery(raw string) string {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return Secret(raw)
	}
	var parts []string
	changed := false
	for _, key := range slices.Sorted(maps.Keys(query)) {
		normalized := strings.ToLower(key)
		sensitive := strings.Contains(normalized, "token") || strings.Contains(normalized, "secret") ||
			strings.Contains(normalized, "password") || strings.Contains(normalized, "signature") ||
			normalized == "key" || normalized == "api_key" || normalized == "api-key" || normalized == "apikey"
		changed = changed || sensitive
		prefix := url.QueryEscape(key) + "="
		for _, value := range query[key] {
			if sensitive {
				value = Secret(value)
			} else {
				value = url.QueryEscape(value)
			}
			parts = append(parts, prefix+value)
		}
	}
	if changed {
		return strings.Join(parts, "&")
	}
	return raw
}
