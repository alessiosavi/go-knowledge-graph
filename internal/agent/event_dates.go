package agent

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/eventdate"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// eventCardSlack is how many marked products beyond the card limit are read, so
// that events that are over can be replaced by the products marked after them.
const eventCardSlack = 20

func eventToolDate(ctx context.Context) (time.Time, bool) {
	today, ok := ctx.Value(responseDateKey{}).(time.Time)
	return today, ok && answerMode(ctx) != nil
}

func isEventProduct(p graph.Product) bool {
	return eventdate.IsEvent(p.Category, p.Subcategory)
}

func (s *Server) readEventProducts(ctx context.Context, ids []string) (map[string]graph.EventProduct, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, productSearchTimeout)
	defer cancel()
	records, err := s.store.EventProducts(ctx, ids)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		slog.WarnContext(ctx, "agent: event date evidence unavailable", "err", err)
		return nil, err
	}
	return records, nil
}

func (s *Server) readToolEvents(ctx context.Context, today time.Time, ids []string) map[string]*eventdate.Result {
	records, _ := s.readEventProducts(ctx, ids)
	if len(records) == 0 {
		return nil
	}
	out := make(map[string]*eventdate.Result, len(records))
	for id, record := range records {
		event := eventdate.Evaluate(today, record.Title, record.Texts)
		out[id] = &event
	}
	return out
}

func (s *Server) hasScreenEvent(ctx context.Context, answer *answerLoopState) bool {
	if s.store == nil || answer.conversation == nil || len(answer.conversation.ProductIDs) == 0 {
		return false
	}
	// Resolve caller IDs, including variants, within the authorized domain
	// before passing the owning graph IDs to EventProducts.
	cardCtx, cancel := context.WithTimeout(ctx, productSearchTimeout)
	defer cancel()
	cards, err := s.store.ProductCards(cardCtx, requestScope(ctx).Root, answer.conversation.ProductIDs, 0)
	if err == nil {
		err = cardCtx.Err()
	}
	if err != nil {
		slog.WarnContext(ctx, "agent: event date evidence unavailable", "err", err)
		return false
	}
	ids := make([]string, 0, len(cards.Cards))
	for _, card := range cards.Cards {
		if slices.Contains(answer.stores, card.Store) {
			ids = append(ids, card.ID)
		}
	}
	slices.Sort(ids)
	records, _ := s.readEventProducts(ctx, ids)
	return len(records) > 0
}

func (s *Server) hasReplayEvent(ctx context.Context, products []responsePromptProduct) bool {
	ids := make([]string, 0, len(products))
	for _, product := range products {
		ids = append(ids, product.graphID)
	}
	records, _ := s.readEventProducts(ctx, ids)
	return len(records) > 0
}

func toolResultHasEvent(result any) bool {
	switch record := result.(type) {
	case searchOut:
		return slices.ContainsFunc(record.Hits, func(hit searchHitOut) bool { return hit.Event != nil })
	case productDetailOut:
		return record.Event != nil
	default:
		return false
	}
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

// withholdEventCards reports whether the date read was unavailable.
func (s *Server) withholdEventCards(ctx context.Context, today time.Time, marks *markResult, cards graph.ProductCards) bool {
	var ids []string
	for _, id := range slices.Concat(marks.Products, marks.Alternatives) {
		if card, ok := cards.Cards[id]; ok && isEventProduct(card.Product) {
			ids = append(ids, card.ID)
		}
	}
	if len(ids) == 0 {
		return false
	}
	records, err := s.readEventProducts(ctx, ids)
	past := make(map[string]bool)
	for id, record := range records {
		past[id] = eventdate.Evaluate(today, record.Title, record.Texts).State == eventdate.AllDatesPast
	}
	withheld := func(id string) bool {
		card, ok := cards.Cards[id]
		if err != nil {
			return ok && isEventProduct(card.Product)
		}
		return past[card.ID]
	}
	marked := len(marks.Products) + len(marks.Alternatives)
	marks.Products = slices.DeleteFunc(marks.Products, withheld)
	marks.Alternatives = slices.DeleteFunc(marks.Alternatives, withheld)
	recordWithheldEventCards(ctx, marked-len(marks.Products)-len(marks.Alternatives))
	return err != nil
}
