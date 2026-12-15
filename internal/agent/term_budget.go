package agent

import "time"

// TermBudget keeps the reply reserve outside the term read's deadline.
func TermBudget(parentRemaining, deadline, reserve time.Duration) time.Duration {
	return min(deadline, parentRemaining-reserve)
}
