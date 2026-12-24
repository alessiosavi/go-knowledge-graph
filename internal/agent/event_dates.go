package agent

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/eventdate"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func eventToolDate(ctx context.Context) (time.Time, bool) {
	today, ok := ctx.Value(responseDateKey{}).(time.Time)
	return today, ok && answerMode(ctx) != nil
}

func isEventProduct(p graph.Product) bool {
	return eventdate.IsEvent(p.Category, p.Subcategory)
}

func (s *Server) readToolEvents(ctx context.Context, today time.Time, ids []string) map[string]*eventdate.Result {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, productSearchTimeout)
	defer cancel()
	records, err := s.store.EventProducts(ctx, ids)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		slog.WarnContext(ctx, "agent: event date evidence unavailable", "err", err)
		return nil
	}
	out := make(map[string]*eventdate.Result, len(records))
	for id, record := range records {
		event := eventdate.Evaluate(today, record.Title, record.Texts)
		out[id] = &event
	}
	return out
}

func (s *Server) enrichEventHits(ctx context.Context, today time.Time, hits []searchHitOut) {
	var ids []string
	for _, hit := range hits {
		if hit.Kind == "product" {
			ids = append(ids, hit.ID)
		}
	}
	events := s.readToolEvents(ctx, today, ids)
	for i, hit := range hits {
		if hit.Kind == "product" {
			hits[i].Event = events[hit.ID]
		}
	}
}

func (s *Server) withholdPastEventCards(ctx context.Context, today time.Time, marks *markResult, cards graph.ProductCards) error {
	var ids []string
	for _, id := range slices.Concat(marks.Products, marks.Alternatives) {
		if card, ok := cards.Cards[id]; ok && isEventProduct(card.Product) {
			ids = append(ids, card.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	records, err := s.store.EventProducts(ctx, ids)
	if err != nil {
		return err
	}
	past := make(map[string]bool)
	for id, record := range records {
		past[id] = eventdate.Evaluate(today, record.Title, record.Texts).Status == eventdate.AllDatesPast
	}
	withheld := func(id string) bool { return past[cards.Cards[id].ID] }
	marks.Products = slices.DeleteFunc(marks.Products, withheld)
	marks.Alternatives = slices.DeleteFunc(marks.Alternatives, withheld)
	return nil
}
