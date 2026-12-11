package agent

import (
	"context"
	"maps"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

func (s *Server) responseReference(ctx context.Context, answer *answerLoopState, catalogue string) (responsePromptReference, error) {
	ref := responsePromptReference{context: answer.conversation, catalogue: catalogue}
	if c := answer.responses.conversation; c != nil {
		if c.parent != nil {
			if err := s.rehydrateResponse(ctx, answer, c, &ref); err != nil {
				return responsePromptReference{}, err
			}
			if err := s.compactResponseReplay(ctx, answer, &ref); err != nil {
				return responsePromptReference{}, err
			}
		}
		if c.save {
			// Start collecting this ask's evidence after loading the parent's.
			answer.Seen.observedProducts = make(map[string]struct{})
			answer.Seen.observedChunks = make(map[string]string)
		}
	}
	return ref, nil
}

type replayLedger struct {
	productIDs  []string
	aliases     map[string][]string
	chunkIDs    []string
	documentIDs map[string]string
	citedChunks map[string]bool
}

func (l *replayLedger) add(e conversation.Evidence) {
	for _, product := range e.Products {
		l.addProduct(product.ID)
		for _, alias := range product.Aliases {
			if !slices.Contains(l.aliases[product.ID], alias) {
				l.aliases[product.ID] = append(l.aliases[product.ID], alias)
			}
		}
	}
	for _, id := range e.CitedProducts {
		l.addProduct(id)
	}
	for _, passage := range e.Passages {
		l.documentIDs[passage.ID] = passage.DocumentID
	}
	for _, id := range e.CitedPassages {
		if !l.citedChunks[id] {
			l.chunkIDs = append(l.chunkIDs, id)
			l.citedChunks[id] = true
		}
	}
}

func (l *replayLedger) addProduct(id string) {
	if _, seen := l.aliases[id]; !seen {
		l.productIDs = append(l.productIDs, id)
		l.aliases[id] = nil
	}
}

func (s *Server) rehydrateResponse(ctx context.Context, answer *answerLoopState, c *responseConversation, ref *responsePromptReference) error {
	ledger := replayLedger{
		aliases: make(map[string][]string), documentIDs: make(map[string]string), citedChunks: make(map[string]bool),
	}
	if cp := c.parent.Checkpoint; cp != nil {
		ref.checkpointSummary = cp.Summary
		ref.cardOrders = append(ref.cardOrders, cp.Cards)
		ledger.add(cp.Evidence)
	}
	for _, turn := range c.parent.Turns {
		ref.replayedTurns = append(ref.replayedTurns, turn.History...)
		ref.replayedTurns = append(ref.replayedTurns,
			HistoryTurn{Role: "user", Text: turn.Input},
			HistoryTurn{Role: "assistant", Text: turn.Output},
		)
		ref.cardOrders = append(ref.cardOrders, turn.Cards)
		ledger.add(turn.Evidence)
	}
	if err := s.rehydrateProducts(ctx, answer, c, ref, ledger); err != nil {
		return err
	}
	return s.rehydratePassages(ctx, answer.Seen, ref, ledger)
}

func (s *Server) rehydrateProducts(ctx context.Context, answer *answerLoopState, c *responseConversation, ref *responsePromptReference, ledger replayLedger) error {
	if len(ledger.productIDs) == 0 {
		ref.cardOrders = nil
		return nil
	}
	ids := slices.Clone(ledger.productIDs)
	for _, id := range ledger.productIDs {
		ids = append(ids, ledger.aliases[id]...)
	}
	cards, err := s.store.ProductCards(ctx, c.access.Domain, ids, 0)
	if err != nil {
		return err
	}
	validAliases := make(map[string]bool)
	for _, id := range ledger.productIDs {
		card, found := cards.Cards[id]
		if !found || !slices.Contains(answer.stores, card.Store) {
			continue
		}
		answer.Seen.addProduct(card.ID, id)
		product := responsePromptProduct{productID: id, graphID: card.ID, title: card.Title}
		for _, alias := range ledger.aliases[id] {
			if cards.Resolved[alias] == id {
				product.requestedAliases = append(product.requestedAliases, alias)
				answer.Seen.addProduct(alias, id)
				validAliases[alias] = true
			}
		}
		ref.products = append(ref.products, product)
	}
	for i, order := range ref.cardOrders {
		// Keep original positions. A removed product must not change which
		// card "the second one" refers to.
		order = slices.Clone(order)
		for j, id := range order {
			if _, valid := answer.Seen.Product(id); !valid {
				order[j] = ""
			}
		}
		ref.cardOrders[i] = order
	}
	if cp := c.parent.Checkpoint; cp != nil {
		for _, product := range cp.Evidence.Products {
			for _, alias := range product.Aliases {
				if validAliases[alias] {
					c.requested = append(c.requested, alias)
				}
			}
		}
	}
	for _, turn := range c.parent.Turns {
		for _, id := range turn.ContextProductIDs {
			if validAliases[id] {
				c.requested = append(c.requested, id)
			}
		}
	}
	return nil
}

func (s *Server) rehydratePassages(ctx context.Context, seen *seenIndex, ref *responsePromptReference, ledger replayLedger) error {
	if len(ledger.chunkIDs) == 0 {
		return nil
	}
	scope := requestScope(ctx)
	docs, err := s.store.ChunkDocuments(ctx, scope, ledger.chunkIDs)
	if err != nil {
		return err
	}
	var ids []string
	for _, id := range ledger.chunkIDs {
		doc, ok := docs[id]
		if expected := ledger.documentIDs[id]; ok && (expected == "" || expected == doc.DocumentID) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	chunks, err := s.store.ChunkExcerpts(ctx, scope, ids, chunkread.ChunkTextCap)
	if err != nil {
		return err
	}
	for _, id := range ids {
		chunk, ok := chunks[id]
		doc := docs[id]
		if !ok || chunk.ID != id || chunk.DocID != doc.DocumentID || !scope.Contains(chunk.Domain) {
			continue
		}
		text, truncated := chunkread.BoundText(chunk.Text)
		seen.addExcerpt(id, Excerpt{Tool: "get_chunks", Text: text, Truncated: truncated})
		ref.passages = append(ref.passages, responsePromptPassage{chunkID: id, documentID: doc.DocumentID, documentTitle: doc.Title})
	}
	return nil
}

func (s *seenIndex) responseEvidence(turn conversation.Turn, result answerHTTPResult) conversation.Evidence {
	evidence := conversation.Evidence{CitedProducts: slices.Clone(turn.Cards)}
	for _, card := range result.answer.Alternatives {
		evidence.CitedProducts = append(evidence.CitedProducts, card.ProductID)
	}
	products := maps.Clone(s.observedProducts)
	for _, id := range evidence.CitedProducts {
		products[id] = struct{}{}
	}
	aliases := make(map[string][]string)
	for _, id := range turn.ContextProductIDs {
		owner := result.resolved[id]
		if owner != "" && !slices.Contains(aliases[owner], id) {
			products[owner] = struct{}{}
			aliases[owner] = append(aliases[owner], id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(products)) {
		evidence.Products = append(evidence.Products, conversation.ProductRef{ID: id, Aliases: aliases[id]})
	}
	chunks := maps.Clone(s.observedChunks)
	for _, passage := range result.answer.Passages {
		evidence.CitedPassages = append(evidence.CitedPassages, passage.ChunkID)
		chunks[passage.ChunkID] = passage.DocumentID
	}
	for _, id := range slices.Sorted(maps.Keys(chunks)) {
		evidence.Passages = append(evidence.Passages, conversation.PassageRef{ID: id, DocumentID: chunks[id]})
	}
	return evidence
}
