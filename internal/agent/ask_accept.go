package agent

import (
	"mime"
	"strconv"
)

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
		for part := range acceptRanges(line) {
			media, params, err := mime.ParseMediaType(part)
			if err != nil {
				continue
			}
			weight := 1.0
			if q, ok := params["q"]; ok {
				weight, err = strconv.ParseFloat(q, 64)
				if err != nil || !(0 <= weight && weight <= 1) {
					continue
				}
				delete(params, "q")
			}
			if len(params) != 0 {
				continue // The offered representations have no media parameters.
			}
			switch media {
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
