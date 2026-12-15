package evalgate

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/answermarks"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

type evidenceProduct struct {
	ID        string `json:"id"`
	ProductID string `json:"product_id"`
}

// Only fields that supply marker IDs in Responses tool results are needed.
type evidenceResult struct {
	evidenceProduct
	Store           string            `json:"store"`
	SelectedVariant string            `json:"selected_variant"`
	Variants        []evidenceProduct `json:"variants"`
	Hits            []struct {
		evidenceProduct
		Kind    string          `json:"kind"`
		Snippet *string         `json:"snippet"`
		Product evidenceProduct `json:"product"`
	} `json:"hits"`
	Chunks []struct {
		ID       string            `json:"id"`
		Products []evidenceProduct `json:"products"`
	} `json:"chunks"`
	Mentions []struct {
		ChunkID string `json:"chunk_id"`
	} `json:"mentions"`
}

func evidenceResolver(raw json.RawMessage, returned map[string]bool) answermarks.Resolver {
	products := make(map[string]string)
	recoverable := make(map[string]string)
	chunks := maps.Clone(returned)
	stores := make(map[string]bool)
	addProduct := func(product evidenceProduct) {
		store, err := productobs.ProductStoreFromID(product.ProductID)
		if err != nil {
			return
		}
		stores[store] = true
		products[product.ProductID], recoverable[product.ProductID] = product.ProductID, product.ProductID
		if product.ID != "" {
			products[product.ID], recoverable[product.ID] = product.ProductID, product.ProductID
		}
	}

	var entries []json.RawMessage
	_ = json.Unmarshal(raw, &entries)
	for _, entry := range entries {
		var item struct {
			Tool    string `json:"tool"`
			Visible string `json:"visible"`
			Error   bool   `json:"error"`
		}
		var result evidenceResult
		if json.Unmarshal(entry, &item) != nil || item.Error || json.Unmarshal([]byte(item.Visible), &result) != nil {
			continue
		}
		switch item.Tool {
		case "search":
			for _, hit := range result.Hits {
				if hit.Kind == "product" {
					addProduct(hit.evidenceProduct)
				} else if hit.Kind == "chunk" && hit.Snippet != nil && hit.ID != "" {
					chunks[hit.ID] = true
				}
			}
		case "find_products":
			for _, hit := range result.Hits {
				addProduct(hit.Product)
				addProduct(hit.evidenceProduct)
			}
		case "get_product":
			addProduct(result.evidenceProduct)
			addVariant := func(id string) {
				if id != "" && result.ProductID != "" {
					products[id] = result.ProductID
					products[productobs.ProductID(result.Store, id)] = result.ProductID
				}
			}
			addVariant(result.SelectedVariant)
			for _, variant := range result.Variants {
				addVariant(variant.ProductID)
			}
			for _, mention := range result.Mentions {
				if mention.ChunkID != "" {
					chunks[mention.ChunkID] = true
				}
			}
		case "get_chunks":
			for _, chunk := range result.Chunks {
				if chunk.ID != "" {
					chunks[chunk.ID] = true
				}
				for _, product := range chunk.Products {
					addProduct(product)
				}
			}
		}
	}

	resolve := func(id, product string) answermarks.Citation {
		if product != "" {
			return answermarks.Citation{ProductID: product}
		}
		if chunks[id] {
			return answermarks.Citation{ChunkID: id}
		}
		return answermarks.Citation{}
	}
	return answermarks.Resolver{
		Exact:        func(id string) answermarks.Citation { return resolve(id, products[id]) },
		PrefixSuffix: func(id string) answermarks.Citation { return resolve(id, recoverable[id]) },
		KnownIDs:     func() []string { return slices.AppendSeq(slices.Collect(maps.Keys(products)), maps.Keys(chunks)) },
		IsStore:      func(store string) bool { return stores[store] },
	}
}
