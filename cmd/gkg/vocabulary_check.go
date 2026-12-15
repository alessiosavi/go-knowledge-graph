package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

const vocabularyCheckUsage = "usage: gkg vocabulary check --file F --domain D [--replacement-document ID]..."

var errVocabularyPassageTooLarge = errors.New("one or more passages exceed the runtime size limit")

type vocabularyCheckStore interface {
	vocabulary.StoreBinding
	WarmProductLinks(context.Context) error
	VocabularyReplacementPassages(ctx context.Context, scope vocabulary.Scope, passageID string, documentIDs []string) ([]vocabulary.Passage, error)
}

type vocabularyCheckBackend struct {
	store    vocabularyCheckStore
	reader   agent.TermReader
	embedder *vocabularyCheckEmbedder
	close    func()
}

type vocabularyCheckEmbedder struct {
	embedder interface {
		search.QueryEmbedder
		Space() string
	}
	calls atomic.Uint64
}

func (e *vocabularyCheckEmbedder) Space() string { return e.embedder.Space() }

func (e *vocabularyCheckEmbedder) EmbedQuery(ctx context.Context, text string) ([]float64, error) {
	e.calls.Add(1)
	return e.embedder.EmbedQuery(ctx, text)
}

func newVocabularyCheckEmbedding(cfg config.Config) (*vocabularyCheckEmbedder, search.QueryEmbedder, error) {
	counter := new(vocabularyCheckEmbedder)
	if !cfg.Embedder.Enabled || !cfg.ProductText.Search {
		return counter, nil, nil
	}
	emb, err := embedderFromConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	counter.embedder = emb
	return counter, counter, nil
}

func openVocabularyCheck(ctx context.Context) (vocabularyCheckBackend, error) {
	cfg, err := loadConfig()
	if err != nil {
		return vocabularyCheckBackend{}, err
	}
	counter, queryEmbedder, err := newVocabularyCheckEmbedding(cfg)
	if err != nil {
		return vocabularyCheckBackend{}, err
	}
	store, err := graph.Open(ctx, cfg)
	if err != nil {
		return vocabularyCheckBackend{}, err
	}
	closeStore := func() { _ = store.Close(context.Background()) }
	reader, err := agent.NewServer(cfg, store, queryEmbedder).TermReader()
	if err != nil {
		closeStore()
		return vocabularyCheckBackend{}, err
	}
	return vocabularyCheckBackend{store: store, reader: reader, embedder: counter, close: closeStore}, nil
}

func runVocabulary(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(stdout, vocabularyCheckUsage)
		return 0
	}
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintln(stderr, vocabularyCheckUsage)
		return 2
	}
	return runVocabularyCheck(args[1:], stdout, stderr, openVocabularyCheck)
}

func runVocabularyCheck(args []string, stdout, stderr io.Writer, open func(context.Context) (vocabularyCheckBackend, error)) (code int) {
	fs := flag.NewFlagSet("vocabulary check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, vocabularyCheckUsage)
		fs.PrintDefaults()
	}
	file := fs.String("file", "", "path to the staged vocabulary JSON")
	slug := fs.String("domain", "", "exact domain slug with one bound store")
	var documentIDs []string
	fs.Func("replacement-document", "ready document ID in the domain (repeatable)", func(id string) error {
		if strings.TrimSpace(id) == "" {
			return errors.New("replacement document ID is required")
		}
		if !slices.Contains(documentIDs, id) {
			documentIDs = append(documentIDs, id)
		}
		return nil
	})
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *file == "" || !domain.ValidDomain(*slug) || fs.NArg() != 0 {
		fs.Usage()
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out := bufio.NewWriter(stdout)
	defer func() {
		if err := out.Flush(); err != nil {
			fmt.Fprintf(stderr, "gkg vocabulary check: write report: %v\n", err)
			code = 1
		}
	}()
	v, raw, err := vocabulary.LoadFile(ctx, *file, *slug)
	var digest string
	if raw != nil {
		digest = fmt.Sprintf("%x", sha256.Sum256(raw))
		fmt.Fprintf(out, "sha256: %s\n", digest)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gkg vocabulary check: %v\n", err)
		return 1
	}
	backend, err := open(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "gkg vocabulary check: %v\n", err)
		return 1
	}
	defer backend.close()
	err = checkVocabulary(ctx, out, backend, v, digest, documentIDs)
	fmt.Fprintf(out, "Cost: query embedding calls=%d, chat calls=0; USD: not estimated (no published embedding rate in the repo)\n", backend.embedder.calls.Load())
	if err != nil {
		fmt.Fprintf(stderr, "gkg vocabulary check: %v\n", err)
		return 1
	}
	return 0
}

func checkVocabulary(ctx context.Context, out io.Writer, backend vocabularyCheckBackend, v vocabulary.Vocabulary, digest string, documentIDs []string) error {
	// Prepare returns an empty Active when every term is disabled. Discover
	// the scope independently so those terms still get a diagnostic Preview.
	scope, scopeErr := vocabularyCheckScope(ctx, backend.store, v.Domain)
	active, status := vocabulary.Prepare(ctx, v, digest, backend.store, backend.reader)
	encoded, err := json.Marshal(status)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Prepare: %s\n", encoded)
	if scopeErr != nil {
		return scopeErr
	}
	if status.Reason == "binding_changed" || (status.State == "on" && active.Scope != scope) {
		return vocabulary.ErrScopeUnavailable
	}

	var explicit []vocabulary.Passage
	if len(documentIDs) != 0 {
		explicit, err = backend.store.VocabularyReplacementPassages(ctx, scope, "", documentIDs)
		if err != nil {
			return err
		}
	}
	// A CLI process starts cold. Build the read-time index before Preview
	// applies the agent's short title-search deadline.
	if err := backend.store.WarmProductLinks(ctx); err != nil {
		return fmt.Errorf("prepare catalogue search: %w", err)
	}
	preview, previewErr := agent.Preview(ctx, backend.reader, scope, v)
	unverified, err := writeVocabularyPreview(ctx, out, backend.store, scope, preview, explicit, len(documentIDs) != 0)
	if err != nil || previewErr != nil {
		return errors.Join(previewErr, err)
	}
	current, err := vocabularyCheckScope(ctx, backend.store, v.Domain)
	if err != nil {
		return err
	}
	if current != scope {
		return vocabulary.ErrScopeUnavailable
	}
	if len(status.Disabled) != 0 {
		return errors.New("one or more terms are disabled")
	}
	if status.State != "on" {
		return fmt.Errorf("Prepare returned state %q", status.State)
	}
	if unverified {
		return errors.New("evidence changed after Prepare")
	}
	return nil
}

func vocabularyCheckScope(ctx context.Context, store vocabulary.StoreBinding, slug string) (vocabulary.Scope, error) {
	exists, stores, err := store.DomainStores(ctx, slug)
	if err != nil {
		return vocabulary.Scope{}, err
	}
	if !exists || len(stores) != 1 || stores[0] == "" {
		return vocabulary.Scope{}, vocabulary.ErrScopeUnavailable
	}
	return vocabulary.Scope{Domain: slug, Store: stores[0]}, nil
}

func writeVocabularyPreview(ctx context.Context, out io.Writer, store vocabularyCheckStore, scope vocabulary.Scope, preview agent.PreviewReport, explicit []vocabulary.Passage, useExplicit bool) (bool, error) {
	fmt.Fprintln(out, "Preview:")
	var unverified bool
	var sizeErr error
	for _, reading := range preview.Readings {
		fmt.Fprintf(out, "  term %q reading %q query %q\n", reading.TermID, reading.ReadingID, reading.Query)
		for _, passage := range reading.Passages {
			fmt.Fprintf(out, "    passage %s status=%s expected_sha256=%s", passage.ID, passage.Status, passage.ExpectedSHA256)
			if passage.SizeStatus != "" {
				fmt.Fprintf(out, " size=%s", passage.SizeStatus)
			}
			if passage.SizeStatus == "too_large" {
				sizeErr = errVocabularyPassageTooLarge
			}
			if passage.SHA256 != "" {
				fmt.Fprintf(out, " sha256=%s excerpt=%q", passage.SHA256, passage.Excerpt)
			}
			fmt.Fprintln(out)
			if passage.Status != "verified" {
				unverified = true
				if err := writeVocabularyReplacements(ctx, out, store, scope, passage.ID, explicit, useExplicit); err != nil {
					return unverified, errors.Join(err, sizeErr)
				}
			}
		}
		for _, record := range reading.Records {
			fmt.Fprintf(out, "    record %q key=%q matches=%t\n", record.ProductID, record.TextKey, record.Matches)
			unverified = unverified || !record.Matches
		}
		for _, hit := range reading.Hits {
			fmt.Fprintf(out, "    hit %q eligible=%t", hit.CanonicalID, hit.Eligible)
			if hit.FailingRule != "" {
				fmt.Fprintf(out, " failing_rule=%s", hit.FailingRule)
			}
			fmt.Fprintln(out)
		}
	}
	return unverified, sizeErr
}

func writeVocabularyReplacements(ctx context.Context, out io.Writer, store vocabularyCheckStore, scope vocabulary.Scope, id string, candidates []vocabulary.Passage, useExplicit bool) error {
	if !useExplicit {
		var err error
		candidates, err = store.VocabularyReplacementPassages(ctx, scope, id, nil)
		if err != nil {
			return err
		}
	}
	if len(candidates) == 0 {
		fmt.Fprintf(out, "    replacements for %s: none\n", id)
		return nil
	}
	fmt.Fprintf(out, "    replacements for %s:\n", id)
	for _, candidate := range candidates {
		excerpt := graph.ExcerptWindow(string(candidate.Text), 0, 600)
		fmt.Fprintf(out, "      chunk %s sha256=%s excerpt=%q\n", candidate.ID, candidate.SHA256, excerpt)
	}
	return nil
}
