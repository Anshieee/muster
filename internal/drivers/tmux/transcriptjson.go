package tmux

import "encoding/json"

// parseTranscriptObject decodes one transcript line. A line that is not a JSON
// object is not an entry, and is skipped rather than treated as an error: a
// transcript is written by another program while this one reads it, and a
// half-written last line is ordinary.
func parseTranscriptObject(line []byte) (map[string]any, bool) {
	var obj map[string]any
	if err := json.Unmarshal(line, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

// walkStrings calls visit on every string value under v, depth first, stopping
// as soon as visit returns true.
func walkStrings(v any, visit func(string) bool) bool {
	switch x := v.(type) {
	case string:
		return visit(x)
	case map[string]any:
		for _, e := range x {
			if walkStrings(e, visit) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if walkStrings(e, visit) {
				return true
			}
		}
	}
	return false
}
