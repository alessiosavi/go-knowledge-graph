package graph

import "testing"

func TestChunkTrackedMemoryAcceptsCompactAndSpacedUnits(t *testing.T) {
	for _, value := range []string{"12.50MiB", "12.50 MiB"} {
		got, err := parseTrackedMemory(value)
		if want := int64(13.5 * (1 << 20)); err != nil || got != want {
			t.Errorf("parse %q = %d, %v, want %d", value, got, err, want)
		}
	}
	got, err := parseTrackedMemory("4096")
	if err != nil || got != 4096 {
		t.Errorf("numeric tracked memory = %d, %v", got, err)
	}
	if _, err := parseTrackedMemory("12.50 widgets"); err == nil {
		t.Error("accepted an unknown storage memory unit")
	}
}
