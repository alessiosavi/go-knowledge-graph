package ingest

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestMain doubles as the isolated PDF parser entry point: PDFToText
// re-executes this test binary with the "pdf-extract" argument (the
// production binary exposes the same hidden subcommand), so parser spins
// are killed by the parent's timeout instead of wedging the test process.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		switch {
		case len(os.Args) == 2 && os.Args[1] == "pdf-extract":
			os.Exit(PDFExtract(os.Stdin, os.Stdout, os.Stderr))
		case len(os.Args) == 3 && os.Args[1] == "pdf-extract" && os.Args[2] == "--with-title":
			os.Exit(PDFExtractWithTitle(os.Stdin, os.Stdout, os.Stderr))
		default:
			fmt.Fprintln(os.Stderr, "unrecognized ingest test subprocess mode")
			os.Exit(2)
		}
	}
	os.Exit(m.Run())
}
