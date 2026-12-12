package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval"
)

func evalLegFlags(fs *flag.FlagSet, legs *map[string]bool) {
	fs.Func("leg", "read override name=true|false (repeatable)", func(value string) error {
		name, raw, ok := strings.Cut(value, "=")
		enabled, err := strconv.ParseBool(raw)
		if !ok || err != nil || name == "" || strings.ContainsAny(name, " \t\r\n") {
			return errors.New("expected a leg name and boolean")
		}
		switch name {
		case "chunk_dense":
		case "graph_one_hop", "graph_two_hop", "graph_ppr":
			if enabled {
				for other, on := range *legs {
					if on && other != name && strings.HasPrefix(other, "graph_") {
						return errors.New("enable only one graph retrieval mode")
					}
				}
			}
		default:
			return fmt.Errorf("unsupported retrieval leg %q", name)
		}
		if _, exists := (*legs)[name]; exists {
			return fmt.Errorf("duplicate leg %q", name)
		}
		if *legs == nil {
			*legs = map[string]bool{}
		}
		(*legs)[name] = enabled
		return nil
	})
}

func runEvalRetrievalValidate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval-retrieval validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	questions := fs.String("questions", "", "schema-v1 or schema-v2 questions JSON")
	out := fs.String("out", "", "write the valid-row manifest to this file")
	disjointFrom := fs.String("disjoint-from", "", "require document-family disjointness from this validated manifest")
	partSuffix := fs.String("part-suffix", "", "terminal document part suffix regex for the disjointness check")
	var opt reteval.Options
	fs.StringVar(&opt.SnapshotID, "snapshot", "", "frozen snapshot identifier")
	fs.StringVar(&opt.Domain, "domain", "", "override the domain of every row")
	fs.BoolVar(&opt.ExactScope, "exact-scope", false, "restrict to the exact domain")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *questions == "" || *out == "" || strings.TrimSpace(opt.SnapshotID) == "" ||
		(opt.Domain != "" && !graph.ValidDomain(opt.Domain)) || (*partSuffix != "" && *disjointFrom == "") {
		fs.Usage()
		return 2
	}
	fail := func(err error, code int) int {
		fmt.Fprintf(stderr, "gkg eval-retrieval validate: %v\n", err)
		return code
	}
	set, err := reteval.Load(*questions)
	if err != nil {
		return fail(err, 2)
	}
	var other reteval.Manifest
	if *disjointFrom != "" {
		other, err = reteval.LoadManifest(*disjointFrom)
		if err != nil {
			return fail(err, 2)
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		return fail(err, 1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, err := graph.Open(ctx, cfg)
	if err != nil {
		return fail(err, 1)
	}
	defer st.Close(context.Background())
	manifest, err := reteval.Validate(ctx, st, set, opt)
	if err != nil {
		return fail(err, 1)
	}
	if *disjointFrom != "" {
		if err := reteval.CheckFamilyDisjoint(other, manifest, *partSuffix); err != nil {
			return fail(err, 1)
		}
	}
	if err := writeRetrievalJSON(*out, stdout, manifest); err != nil {
		return fail(err, 1)
	}
	fmt.Fprintf(stdout, "%d valid rows, %d invalid rows\n", len(manifest.Rows), len(manifest.Invalid))
	for _, q := range set.Questions {
		if reason := manifest.Invalid[q.ID]; reason != "" {
			fmt.Fprintf(stderr, "%s: %s\n", q.ID, reason)
		}
	}
	return 0
}

func runEvalRetrievalCompare(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval-retrieval compare", flag.ContinueOnError)
	fs.SetOutput(stderr)
	manifest := fs.String("manifest", "", "shared valid-row manifest JSON")
	baseline := fs.String("baseline", "", "baseline retrieval report JSON")
	treatment := fs.String("treatment", "", "treatment retrieval report JSON")
	var opt reteval.CompareOptions
	fs.StringVar(&opt.PartSuffix, "part-suffix", "", "regular expression for a terminal document part suffix")
	fs.IntVar(&opt.Resamples, "resamples", 10000, "paired family bootstrap resamples (at least 2)")
	fs.Uint64Var(&opt.Seed, "seed", 1, "bootstrap random seed")
	fs.IntVar(&opt.MinFamilies, "min-families", reteval.DefaultMinFamilies, "minimum independent family clusters per slice metric (at least 2)")
	out := fs.String("out", "", "write JSON comparison to this file instead of stdout")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *manifest == "" || *baseline == "" || *treatment == "" || opt.Resamples < 2 || opt.MinFamilies < 2 {
		fs.Usage()
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "gkg eval-retrieval compare: %v\n", err)
		return 1
	}
	m, err := reteval.LoadManifest(*manifest)
	if err != nil {
		return fail(err)
	}
	base, err := reteval.LoadReport(*baseline)
	if err != nil {
		return fail(err)
	}
	treat, err := reteval.LoadReport(*treatment)
	if err != nil {
		return fail(err)
	}
	comparison, err := reteval.Compare(m, base, treat, opt)
	if err != nil {
		return fail(err)
	}
	if err := writeRetrievalJSON(*out, stdout, comparison); err != nil {
		return fail(err)
	}
	return 0
}

func writeRetrievalJSON(path string, stdout io.Writer, value any) error {
	if path == "" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(value)
	}
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0600)
}
