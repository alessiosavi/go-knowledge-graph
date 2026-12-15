package agent

import "time"

// TermBudget reserves reply time and applies the term deadline when positive.
func TermBudget(parentRemaining, deadline, reserve time.Duration) time.Duration {
	available := parentRemaining - reserve
	if deadline <= 0 {
		return available
	}
	return min(deadline, available)
}
