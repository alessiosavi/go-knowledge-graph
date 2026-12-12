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
}

func TestGraphLegFlags(t *testing.T) {
	fs := flag.NewFlagSet("legs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var legs map[string]bool
	evalLegFlags(fs, &legs)
	for _, leg := range []string{"chunk_dense=true", "graph_one_hop=false", "graph_ppr=true"} {
		if err := fs.Set("leg", leg); err != nil {
			t.Fatal(err)
		}
	}
	if fs.Set("leg", "graph_two_hop=true") == nil {
		t.Fatal("enabled incompatible graph arms")
	}
}
