package llmusage

// ToolCallSlots assigns streamed tool-call fragments to calls, numbered in
// order of their first fragment. A fragment whose id is already known joins
// that call. A fragment with a new id starts a new call when the newest call
// at its index already has an id: Gemini's OpenAI-compatible stream sends
// each parallel call whole and without an index, so every call arrives at
// index 0. A fragment without an id extends the newest call at its index.
type ToolCallSlots struct {
	byID   map[string]int
	latest map[int]int
	hasID  []bool
}

// Slot returns the call a fragment belongs to and whether it starts that call.
func (s *ToolCallSlots) Slot(index int, id string) (pos int, created bool) {
	if s.byID == nil {
		s.byID, s.latest = map[string]int{}, map[int]int{}
	}
	if id != "" {
		if pos, ok := s.byID[id]; ok {
			return pos, false
		}
	}
	pos, ok := s.latest[index]
	if !ok || (id != "" && s.hasID[pos]) {
		pos, created = len(s.hasID), true
		s.hasID = append(s.hasID, false)
		s.latest[index] = pos
	}
	if id != "" {
		s.byID[id] = pos
		s.hasID[pos] = true
	}
	return pos, created
}
