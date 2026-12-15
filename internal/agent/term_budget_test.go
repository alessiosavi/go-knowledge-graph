package agent

import (
	"testing"
	"time"
)

func TestTermBudget(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		remaining, deadline, reserve, want time.Duration
	}{
		{"term deadline", 30, 3, 10, 3},
		{"reply reserve", 12, 3, 10, 2},
		{"exact reserve", 10, 3, 10, 0},
		{"below reserve", 9, 3, 10, -1},
		{"disabled deadline", 30, 0, 10, 20},
		{"negative deadline", 30, -1, 10, 20},
		{"disabled deadline below reserve", 9, 0, 10, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TermBudget(tc.remaining*time.Second, tc.deadline*time.Second, tc.reserve*time.Second); got != tc.want*time.Second {
				t.Fatalf("budget = %v, want %v", got, tc.want*time.Second)
			}
		})
	}
}
