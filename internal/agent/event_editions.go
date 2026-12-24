package agent

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/alessiosavi/go-knowledge-graph/internal/eventdate"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const (
	eventEditionCandidateLimit = 50
	laterEditionLimit          = 5
)

type productDetailEvent struct {
	eventdate.Result
	// A completed lookup keeps the array even when no editions match.
	LaterEditions []laterEdition `json:"editions_still_to_come,omitzero"`
}

type laterEdition struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Date  string `json:"date"`
}

func (s *Server) readProductEvent(ctx context.Context, today time.Time, product graph.Product) *productDetailEvent {
	event := s.readToolEvents(ctx, today, []string{product.ID})[product.ID]
	if event == nil {
		return nil
	}
	out := &productDetailEvent{Result: *event}
	if event.State == eventdate.AllDatesPast || event.State == eventdate.NoDate {
		out.LaterEditions = s.readLaterEditions(ctx, today, product)
	}
	return out
}

func (s *Server) readLaterEditions(ctx context.Context, today time.Time, product graph.Product) []laterEdition {
	ctx, cancel := context.WithTimeout(ctx, productSearchTimeout)
	defer cancel()
	type result struct {
		editions []laterEdition
		err      error
	}
	results := make(chan result, 1)
	go func() {
		editions, err := s.findLaterEditions(ctx, today, product)
		results <- result{editions, err}
	}()

	var found result
	select {
	case found = <-results:
		if ctx.Err() != nil {
			found.err = ctx.Err()
		}
	case <-ctx.Done():
		found.err = ctx.Err()
	}
	if found.err != nil {
		slog.WarnContext(ctx, "agent: later event editions unavailable", "err", found.err)
		return nil
	}
	return found.editions
}

func (s *Server) findLaterEditions(ctx context.Context, today time.Time, product graph.Product) ([]laterEdition, error) {
	candidates, err := s.store.SearchProductLinks(ctx, product.Title, product.Domain, eventEditionCandidateLimit)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	words := eventTitleWords(product.Title)
	matches := make([]graph.Product, 0, len(candidates))
	ids := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.ID != product.ID && candidate.Store == product.Store && sameEventTitle(words, candidate.Title) {
			matches = append(matches, candidate)
			ids = append(ids, candidate.ID)
		}
	}
	if len(ids) == 0 {
		return []laterEdition{}, nil
	}
	records, err := s.store.EventProducts(ctx, ids)
	if err != nil {
		return nil, err
	}
	type datedEdition struct {
		laterEdition
		date eventdate.Date
	}
	var dated []datedEdition
	for _, candidate := range matches {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		record, ok := records[candidate.ID]
		if !ok {
			continue
		}
		event := eventdate.Evaluate(today, record.Title, record.Texts)
		if event.State != eventdate.AllDatesAhead && event.State != eventdate.SomeDatesAhead {
			continue
		}
		for _, date := range event.Dates {
			if !date.Past {
				edition := laterEdition{ID: candidate.ID, Title: candidate.Title, Date: date.Date}
				dated = append(dated, datedEdition{edition, date})
				break
			}
		}
	}
	slices.SortStableFunc(dated, func(a, b datedEdition) int { return a.date.Compare(b.date) })
	out := make([]laterEdition, min(len(dated), laterEditionLimit))
	for i := range out {
		out[i] = dated[i].laterEdition
	}
	return out, nil
}

func eventTitleWords(title string) map[string]struct{} {
	words := make(map[string]struct{})
	for _, word := range graph.ProductSearchTokens(graph.FoldProductSearchText(title)) {
		if !graph.IsProductSearchStopword(word) && strings.TrimFunc(word, unicode.IsDigit) != "" {
			words[word] = struct{}{}
		}
	}
	return words
}

func sameEventTitle(words map[string]struct{}, title string) bool {
	other := eventTitleWords(title)
	common := 0
	for word := range other {
		if _, ok := words[word]; ok {
			common++
		}
	}
	union := len(words) + len(other) - common
	return common > 0 && common*2 >= union
}
