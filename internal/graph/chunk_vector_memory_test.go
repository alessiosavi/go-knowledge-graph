package graph

import (
	"testing"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

func TestChunkTrackedMemoryAcceptsCompactAndSpacedUnits(t *testing.T) {
	for _, value := range []string{"12.50MiB", "12.50 MiB"} {
		got, err := parseTrackedMemory(value)
		if want := int64(13_112_443); err != nil || got != want {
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

func TestTrackedMemoryUsesReportedPrecision(t *testing.T) {
	below, err := parseTrackedMemory("1023.99MiB")
	if err != nil {
		t.Fatal(err)
	}
	at, err := parseTrackedMemory("1.00GiB")
	if err != nil {
		t.Fatal(err)
	}
	if at-below > 6<<20 {
		t.Fatalf("crossing the 1 GiB display boundary adds %d bytes to admission's estimate", at-below)
	}
}

func TestTrackedMemoryPrefersRawByteCount(t *testing.T) {
	keys := []string{"storage info", "value"}
	const raw = int64(1073732042)
	got, err := trackedMemoryBytes([]*neo4j.Record{
		{Keys: keys, Values: []any{"memory_tracked", "1.00GiB"}},
		{Keys: keys, Values: []any{"memory_tracked_bytes", raw}},
	})
	if err != nil || got != raw {
		t.Fatalf("tracked memory = %d, want %d, error = %v", got, raw, err)
	}
}
