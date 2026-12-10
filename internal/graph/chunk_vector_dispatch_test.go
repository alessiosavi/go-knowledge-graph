package graph

import (
	"testing"
	"time"
)

func TestChunkDispatchOrdersMoveAfterTransportHandoff(t *testing.T) {
	st := &Store{}
	checked := make(chan bool)
	retry := make(chan struct{})
	moved := make(chan struct{})
	handedOff, err := st.withChunkDispatchLock(func(handoff func()) error {
		// Start the mutation after the dispatch approval check.
		go func() {
			blocked := !st.mu.TryLock()
			if !blocked {
				st.mu.Unlock()
			}
			checked <- blocked
			<-retry
			st.mu.Lock()
			defer st.mu.Unlock()
			close(moved)
		}()
		if !<-checked {
			t.Error("revocation could commit before transport handoff")
		}
		handoff()
		close(retry)
		select {
		case <-moved:
		case <-time.After(time.Second):
			t.Error("revocation still blocked while the provider response is pending")
		}
		return nil
	})
	if err != nil || !handedOff {
		t.Fatalf("handoff = %v, %v", handedOff, err)
	}
}
