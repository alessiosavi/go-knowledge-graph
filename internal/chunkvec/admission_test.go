package chunkvec

import (
	"context"
	"testing"
)

type trackedMemory int64

func (m trackedMemory) ChunkVectorMemoryBytes(context.Context) (int64, error) { return int64(m), nil }

func TestChunkAdmissionUsesConfiguredReserve(t *testing.T) {
	const ceiling = 768 * 1024
	st := trackedMemory(ceiling - 6_000)
	if err := Admission(st, 1, 100, 0)(t.Context(), 1); err != nil {
		t.Fatalf("default 4,896-byte reserve should fit: %v", err)
	}
	if err := Admission(st, 1, 100, 8_000)(t.Context(), 1); err == nil {
		t.Fatal("configured 8,000-byte reserve should exceed the ceiling")
	}
}
