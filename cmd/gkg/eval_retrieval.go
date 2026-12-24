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

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

func runEvalRetrieval(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "names":
			fs := flag.NewFlagSet("names", flag.ContinueOnError)
			fs.SetOutput(stderr)
			fs.Usage = func() { fmt.Fprintln(stderr, "usage: gkg eval-retrieval names FILE.jsonl") }
			if err := fs.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
				return 0
			} else if err != nil {
				return 2
			}
			if fs.NArg() != 1 {
				fs.Usage()
				return 2
			}
			f, err := os.Open(fs.Arg(0))
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			defer f.Close()
			report, err := reteval.ScoreNames(f)
			if err == nil {
				err = json.NewEncoder(stdout).Encode(report)
			}
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			return 0
		case "validate":
			return runEvalRetrievalValidate(args[1:], stdout, stderr)
		case "compare":
			return runEvalRetrievalCompare(args[1:], stdout, stderr)
		}
	}
	fs := flag.NewFlagSet("eval-retrieval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: gkg eval-retrieval [options] | validate [options] | compare [options] | names FILE.jsonl")
		fs.PrintDefaults()
	}
	questions := fs.String("questions", "", "schema-v1 or schema-v2 question JSON (required)")
	slug := fs.String("domain", "", "scope all questions to one domain slug")
	agentLevel := fs.Bool("agent", false, "run the configured agent (spends provider money)")
	replay := fs.String("replay", "", "re-score agent answers from a stored JSON report")
	kList := fs.String("k", "5,10,20", "comma-separated positive search cutoffs")
	out := fs.String("out", "", "write JSON report to this file")
	manifest := fs.String("manifest", "", "valid-row manifest from eval-retrieval validate")
	var opt reteval.Options
	fs.BoolVar(&opt.ExactScope, "exact-scope", false, "restrict to the exact domain")
	fs.IntVar(&opt.CandidateDepth, "candidate-depth", 0, "fixed search limit, at least the largest K")
	fs.StringVar(&opt.SnapshotID, "snapshot", "", "frozen snapshot identifier")
	fs.StringVar(&opt.Arm, "arm", "", "retrieval arm name (defaults to baseline for manifest runs)")
	evalLegFlags(fs, &opt.LegOverrides)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *questions == "" {
		fmt.Fprintln(stderr, "gkg eval-retrieval: --questions is required; positional arguments are not supported")
		return 2
	}
	if *agentLevel && *replay != "" {
		fmt.Fprintln(stderr, "gkg eval-retrieval: --agent and --replay cannot be used together")
		return 2
	}
	if *slug != "" && !graph.ValidDomain(*slug) {
		fmt.Fprintln(stderr, "gkg eval-retrieval: invalid domain slug")
		return 2
	}
	var ks []int
	for _, part := range strings.Split(*kList, ",") {
		k, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || k <= 0 {
			fmt.Fprintln(stderr, "gkg eval-retrieval: --k must contain positive integers")
			return 2
		}
		if opt.CandidateDepth < 0 || (opt.CandidateDepth > 0 && opt.CandidateDepth < k) {
			fmt.Fprintln(stderr, "gkg eval-retrieval: --candidate-depth must be zero or at least the largest K")
			return 2
		}
		ks = append(ks, k)
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(stderr, "gkg eval-retrieval: %v\n", err)
		return 1
	}
	if *agentLevel && !cfg.Agent.Enabled {
		fmt.Fprintln(stderr, "gkg eval-retrieval: agent is not enabled (agent.enabled=false)")
		return 2
	}
	if *agentLevel {
		fmt.Fprintln(stderr, "warning: --agent calls the configured agent provider and spends money")
	}
	set, err := reteval.Load(*questions)
	if err != nil {
		fmt.Fprintf(stderr, "gkg eval-retrieval: %v\n", err)
		return 2
	}
	if *manifest != "" {
		m, err := reteval.LoadManifest(*manifest)
		if err != nil {
			fmt.Fprintf(stderr, "gkg eval-retrieval: %v\n", err)
			return 2
		}
		if opt.SnapshotID != m.SnapshotID {
			fmt.Fprintln(stderr, "gkg eval-retrieval: --snapshot must match the manifest")
			return 2
		}
		opt.Manifest = &m
	} else if set.Schema == 2 || opt.Arm != "" || opt.SnapshotID != "" || len(opt.LegOverrides) != 0 {
		fmt.Fprintln(stderr, "gkg eval-retrieval: schema 2 and named arms require --manifest and --snapshot")
		return 2
	}
	opt.Domain, opt.Agent, opt.ReplayPath, opt.Ks = *slug, *agentLevel, *replay, ks
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, err := graph.Open(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "gkg eval-retrieval: %v\n", err)
		return 1
	}
	defer st.Close(ctx)
	// Frozen runs read a restored store with its indexes already provisioned.
	if opt.Manifest == nil {
		if err := st.Bootstrap(ctx); err != nil {
			fmt.Fprintf(stderr, "gkg eval-retrieval: %v\n", err)
			return 1
		}
	}
	var emb search.QueryEmbedder
	if cfg.Embedder.Enabled {
		emb, err = embedderFromConfig(cfg)
		if err != nil {
			fmt.Fprintf(stderr, "gkg eval-retrieval: %v\n", err)
			return 1
		}
	}
	if _, err := prepareChunkVectors(ctx, st, cfg, emb, nil, opt.LegOverrides["chunk_dense"], nil); err != nil {
		fmt.Fprintf(stderr, "gkg eval-retrieval: %v\n", err)
		return 1
	}
	d := reteval.Deps{Store: st, Embedder: emb}
	if *agentLevel {
		d.Agent = agent.NewServer(cfg, st, emb)
	}
	r, err := reteval.Run(ctx, d, set, opt)
	runErr := err
	if err != nil {
		fmt.Fprintf(stderr, "gkg eval-retrieval: %v\n", err)
		if r.Schema == 0 {
			return 1
		}
	}
	if len(r.Failed) > 0 {
		fmt.Fprintf(stderr, "gkg eval-retrieval: %d failed question(s)\n", len(r.Failed))
	}
	if *out != "" {
		if err := writeRetrievalJSON(*out, stdout, r); err != nil {
			fmt.Fprintf(stderr, "gkg eval-retrieval: write report: %v\n", err)
			return 1
		}
	}
	_, err = io.WriteString(stdout, reteval.Markdown(r))
	if err != nil {
		fmt.Fprintf(stderr, "gkg eval-retrieval: summary: %v\n", err)
		return 1
	}
	if runErr != nil || len(r.Failed) > 0 {
		return 1
	}
	return 0
}
