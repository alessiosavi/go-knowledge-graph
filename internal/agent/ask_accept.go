package agent

import (
	"regexp"
	"strconv"
	"strings"
)

// RFC 9110 permits up to three fractional digits and only zeros after 1.
var askQValue = regexp.MustCompile(`^(0(\.[0-9]{0,3})?|1(\.0{0,3})?)$`)

const (
	askJSON = "application/json"
	askSSE  = "text/event-stream"
)

// askRepresentation scores each representation using its most specific match.
// JSON wins ties to preserve the default for clients accepting both formats.
func askRepresentation(accept []string) string {
	if len(accept) == 0 {
		return askJSON
	}
	type preference struct {
		specificity int
		weight      float64
	}
	var jsonPref, ssePref preference
	match := func(p *preference, specificity int, weight float64) {
		if specificity > p.specificity || (specificity == p.specificity && weight > p.weight) {
			*p = preference{specificity, weight}
		}
	}
	for _, line := range accept {
	ranges:
		for part := range acceptRanges(line) {
			media, params, _ := strings.Cut(part, ";")
			weight := 1.0
			seenWeight := false
			for param := range strings.SplitSeq(params, ";") {
				param = strings.Trim(param, " \t")
				if param == "" {
					continue
				}
				// Neither representation has media parameters. Only a
				// single raw qvalue can affect the range's weight.
				name, q, ok := strings.Cut(param, "=")
				if seenWeight || !ok || !strings.EqualFold(name, "q") || !askQValue.MatchString(q) {
					continue ranges
				}
				seenWeight = true
				weight, _ = strconv.ParseFloat(q, 64)
			}
			switch strings.ToLower(strings.Trim(media, " \t")) {
			case "*/*":
				match(&jsonPref, 1, weight)
				match(&ssePref, 1, weight)
			case "application/*":
				match(&jsonPref, 2, weight)
			case "text/*":
				match(&ssePref, 2, weight)
			case askJSON:
				match(&jsonPref, 3, weight)
			case askSSE:
				match(&ssePref, 3, weight)
			}
		}
	}
	switch {
	case ssePref.weight > jsonPref.weight:
		return askSSE
	case jsonPref.weight > 0:
		return askJSON
	default:
		return ""
	}
}

// acceptRanges separates list elements while preserving quoted media parameters.
func acceptRanges(line string) func(func(string) bool) {
	return func(yield func(string) bool) {
		start := 0
		var quoted, escaped bool
		for i, ch := range line {
			switch {
			case escaped:
				escaped = false
			case quoted && ch == '\\':
				escaped = true
			case ch == '"':
				quoted = !quoted
			case ch == ',' && !quoted:
				if !yield(line[start:i]) {
					return
				}
				start = i + 1
			}
		}
		yield(line[start:])
	}
}
