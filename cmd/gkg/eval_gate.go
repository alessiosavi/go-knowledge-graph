package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
)

const evalGateUsage = `usage:
  gkg eval-gate score --manifest M --run DIR --out DIR
  gkg eval-gate labels export --manifest M --run DIR
  gkg eval-gate labels import [--manifest M [--run DIR]] FILE
  gkg eval-gate import --panel FILE --out DIR
`

func runEvalGate(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprint(stdout, evalGateUsage)
		return 0
	}
	if len(args) == 0 {
		fmt.Fprint(stderr, evalGateUsage)
		return 2
	}
	command := args[0]
	args = args[1:]
	if command == "labels" && len(args) > 0 {
		command += " " + args[0]
		args = args[1:]
	}

	flags := flag.NewFlagSet("eval-gate "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, evalGateUsage) }
	var manifest, runDir, out, panel string
	switch command {
	case "score", "labels export", "labels import":
		flags.StringVar(&manifest, "manifest", "", "manifest JSON path")
		flags.StringVar(&runDir, "run", "", "runner artifact directory")
	case "import":
		flags.StringVar(&panel, "panel", "", "calibration panel JSON path")
	default:
		flags.Usage()
		return 2
	}
	if command == "score" || command == "import" {
		flags.StringVar(&out, "out", "", "report directory")
	}
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "gkg eval-gate %s: %v\n", command, err)
		return 2
	}
	badUsage := func() int {
		flags.Usage()
		return 2
	}
	switch command {
	case "score":
		if manifest == "" || runDir == "" || out == "" || flags.NArg() != 0 {
			return badUsage()
		}
		return publishEvalGate(out, true, func() (evalgate.Verdict, evalgate.Meta) {
			return evalgate.ScoreRun(manifest, runDir)
		}, stdout, fail)
	case "import":
		if panel == "" || out == "" || flags.NArg() != 0 {
			return badUsage()
		}
		verdict, meta, err := evalgate.ImportPanel(panel)
		if err != nil {
			return fail(err)
		}
		return publishEvalGate(out, false, func() (evalgate.Verdict, evalgate.Meta) {
			return verdict, meta
		}, stdout, fail)
	case "labels export":
		if manifest == "" || runDir == "" || flags.NArg() != 0 {
			return badUsage()
		}
		if err := evalgate.ExportLabels(manifest, runDir, stdout); err != nil {
			return fail(err)
		}
	case "labels import":
		if flags.NArg() != 1 || runDir != "" && manifest == "" {
			return badUsage()
		}
		file, err := os.Open(flags.Arg(0))
		if err != nil {
			return fail(err)
		}
		defer file.Close()
		var labels evalgate.Labels
		if runDir == "" {
			labels, err = evalgate.LoadLabels(file)
		} else {
			labels, err = evalgate.ResolveBlindLabels(manifest, runDir, file)
		}
		if err != nil {
			return fail(err)
		}
		if manifest == "" {
			err = evalgate.WriteLabels(stdout, labels)
		} else {
			err = evalgate.InstallLabels(manifest, labels)
		}
		if err != nil {
			return fail(err)
		}
	}
	return 0
}

func publishEvalGate(out string, requireEmpty bool, evaluate func() (evalgate.Verdict, evalgate.Meta), stdout io.Writer, fail func(error) int) int {
	status, err := evalgate.PublishReport(out, requireEmpty, evaluate)
	if err != nil {
		return fail(err)
	}
	if _, err := fmt.Fprintln(stdout, status); err != nil {
		return fail(err)
	}
	return 0
}
