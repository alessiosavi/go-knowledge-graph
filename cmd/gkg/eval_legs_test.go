package main

import (
	"flag"
	"io"
	"testing"
)

func TestRejectUnknownRetrievalLeg(t *testing.T) {
	fs := flag.NewFlagSet("legs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var legs map[string]bool
	evalLegFlags(fs, &legs)
	if fs.Set("leg", "chunk_dens=true") == nil || fs.Set("leg", "chunk_dense=true") != nil || !legs["chunk_dense"] {
		t.Fatal(legs)
	}
	if err := fs.Set("leg", "chunk_same_text=false"); err != nil {
		t.Fatal(err)
	}
	if enabled, set := legs["chunk_same_text"]; !set || enabled {
		t.Fatal(legs)
	}
}
