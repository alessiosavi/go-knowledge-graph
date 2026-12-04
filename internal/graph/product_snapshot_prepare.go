package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

const (
	maxProductImportEdges     = 60000
	maxProductStoreVariants   = 50000
	maxProductImportPropBytes = 64 << 20
	maxProductReportDetails   = 1000
)

type ProductImportReport struct {
	Store                string                    `json:"store"`
	Release              string                    `json:"release_id"`
	SnapshotSeq          int64                     `json:"snapshot_seq"`
	SnapshotDigest       string                    `json:"snapshot_digest,omitempty"`
	Status               string                    `json:"status"`
	Error                string                    `json:"error,omitempty"`
	ProductCount         int                       `json:"product_count"`
	EdgeCount            int                       `json:"edge_count"`
	VariantCount         int                       `json:"variant_count,omitempty"`
	PropertyBytes        int                       `json:"property_bytes"`
	TextCount            int                       `json:"text_count"`
	TextEdgeCount        int                       `json:"text_edge_count"`
	TextBytes            int                       `json:"text_bytes"`
	TextsSkipped         int                       `json:"texts_skipped"`
	TextsSkippedKey      int                       `json:"texts_skipped_key"`
	TextsTruncated       int                       `json:"texts_truncated"`
	TextAction           string                    `json:"text_action"`
	PreviousProductCount int                       `json:"previous_product_count"`
	AllowShrink          bool                      `json:"allow_shrink"`
	ShrinkAllowed        bool                      `json:"shrink_allowed"`
	Rejections           []ProductImportRejection  `json:"rejections"`
	RejectionCount       int                       `json:"rejection_count"`
	UnmappedKeys         map[string]int            `json:"unmapped_keys"`
	UnmappedCount        int                       `json:"unmapped_count"`
	Conflicts            int                       `json:"conflicts"`
	ParseStatus          map[string]map[string]int `json:"parse_status_by_feature"`
}

type ProductImportRejection struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

func (r *ProductImportReport) Reject(line int, err error) {
	r.RejectionCount++
	if len(r.Rejections) < maxProductReportDetails {
		r.Rejections = append(r.Rejections, ProductImportRejection{Line: line, Reason: err.Error()})
	}
}

func (r *ProductImportReport) RejectionError() error {
	if r.RejectionCount == 0 {
		return nil
	}
	first := r.Rejections[0]
	return fmt.Errorf("%w: %d records rejected (line %d: %s)", ErrProductData, r.RejectionCount, first.Line, first.Reason)
}

type productReplacement struct {
	products      []map[string]any
	variants      []map[string]any
	variantOwners map[string]string
	edges         []map[string]any
	texts         productTextProjection
}

func prepareProductReplacement(ctx context.Context, input ProductSnapshotInput, source io.Reader, domain, rev string,
	registry *productobs.Registry, release *productobs.Release, report *ProductImportReport) (productReplacement, error) {
	batch := productReplacement{variantOwners: make(map[string]string)}
	report.UnmappedKeys = make(map[string]int)
	report.ParseStatus = make(map[string]map[string]int)
	productIDs := make(map[string]bool)
	var changedInput bool
	digest, err := productobs.ScanImportRecords(ctx, source, input.Store, func(_ int, _ error) {
		changedInput = true
	}, func(line int, record productobs.Record) error {
		// The emitter computes conflicts across mapped aliases before projecting the release.
		observations := registry.Observations(record, release)
		if err := validateProductObservations(observations); err != nil {
			report.Reject(line, err)
			return nil
		}
		props := productRecordProperties(record, domain)
		id := props["id"].(string)
		propBytes := productPropertyBytes(props)
		if owner := batch.variantOwners[id]; owner != "" && owner != id {
			report.Reject(line, errors.New("product_id conflicts with a variant of another product"))
			return report.RejectionError()
		}
		productIDs[id] = true
		variants, variantBytes := productVariantRows(record, id)
		for position, variant := range variants {
			if len(batch.variants) == maxProductStoreVariants {
				return rejectVariantStoreCap(report, line, "snapshot exceeds 50,000 variants")
			}
			variantID := variant["id"].(string)
			if batch.variantOwners[variantID] != "" || (productIDs[variantID] && variantID != id) {
				report.Reject(line, fmt.Errorf("variants[%d].id conflicts with another product or variant", position))
				return report.RejectionError()
			}
			batch.variantOwners[variantID] = id
			batch.variants = append(batch.variants, variant)
		}
		propBytes += variantBytes
		report.VariantCount = len(batch.variants)
		report.PropertyBytes += propBytes
		for sourceKey := range record.Attributes {
			if _, mapped := registry.Lookup(record.Store, sourceKey); !mapped {
				report.UnmappedCount++
				if _, tracked := report.UnmappedKeys[sourceKey]; tracked || len(report.UnmappedKeys) < maxProductReportDetails {
					report.UnmappedKeys[sourceKey]++
				}
			}
		}
		for _, obs := range observations {
			if len(batch.edges) == maxProductImportEdges {
				report.Reject(line, errors.New("snapshot exceeds 60,000 released edges"))
				return report.RejectionError()
			}
			edge, edgeBytes := productProjectedEdge(record, obs, registry, input.Release, rev, id)
			propBytes += edgeBytes
			report.PropertyBytes += edgeBytes
			if report.PropertyBytes > maxProductImportPropBytes {
				return rejectProductPropertyCap(report, line)
			}
			batch.edges = append(batch.edges, edge)
			report.EdgeCount++
			if obs.Conflict {
				report.Conflicts++
			}
			status := "not_applicable"
			if obs.Typed != nil {
				status = obs.Typed.Status
			}
			if report.ParseStatus[obs.Feature] == nil {
				report.ParseStatus[obs.Feature] = make(map[string]int)
			}
			report.ParseStatus[obs.Feature][status]++
		}
		if report.PropertyBytes > maxProductImportPropBytes {
			return rejectProductPropertyCap(report, line)
		}
		props["prop_bytes"] = int64(propBytes)
		batch.products = append(batch.products, props)
		stats := batch.texts.add(record, id)
		report.TextsSkipped += stats.SkippedValues
		report.TextsSkippedKey += stats.SkippedKeys
		report.TextsTruncated += stats.Truncated
		counts := batch.texts.counts()
		report.TextCount, report.TextEdgeCount, report.TextBytes = counts.count, counts.edges, counts.bytes
		if err := counts.checkCap(); err != nil {
			report.Reject(line, err)
			return report.RejectionError()
		}
		return nil
	})
	if err != nil {
		return productReplacement{}, err
	}
	if changedInput || digest != report.SnapshotDigest {
		return productReplacement{}, errors.New("records changed after preflight")
	}
	return batch, report.RejectionError()
}

func rejectProductPropertyCap(report *ProductImportReport, line int) error {
	report.Reject(line, errors.New("replacement properties exceed 64 MiB"))
	return report.RejectionError()
}

func rejectVariantStoreCap(report *ProductImportReport, line int, reason string) error {
	report.Reject(line, errors.New(reason))
	return &ProductMutationError{Status: "store_cap", cause: report.RejectionError()}
}

func validateProductObservations(observations []productobs.Observation) error {
	for _, obs := range observations {
		if len(obs.Raw) > productobs.MaxImportValueBytes {
			return errors.New("released feature value exceeds 1 KiB")
		}
		if len(obs.Items) > productobs.MaxImportItems {
			return errors.New("feature value splits into more than 64 items")
		}
		for _, item := range obs.Items {
			if len(item) > productobs.MaxImportValueBytes {
				return errors.New("released feature item exceeds 1 KiB")
			}
		}
	}
	return nil
}

func productRecordProperties(record productobs.Record, domain string) map[string]any {
	props := map[string]any{"id": productobs.ProductID(record.Store, record.ProductID), "store": record.Store,
		"product_id": record.ProductID, "domain": domain, "title": record.Title, "brand": record.Brand,
		"category": record.Category, "subcategory": record.Subcategory, "link": record.Link}
	if record.ProductType != nil {
		props["product_type"] = *record.ProductType
	}
	return props
}

func productVariantRows(record productobs.Record, owner string) ([]map[string]any, int) {
	rows := make([]map[string]any, 0, len(record.Variants))
	var bytes int
	for position, variant := range record.Variants {
		props := map[string]any{
			"id": productobs.ProductID(record.Store, variant.ID), "store": record.Store, "variant_id": variant.ID, "owner": owner,
			"position": int64(position), "title": variant.Title, "option": variant.Option, "sku": variant.SKU, "link": variant.Link,
		}
		rows = append(rows, props)
		bytes += productPropertyBytes(props)
	}
	return rows, bytes
}

func productProjectedEdge(record productobs.Record, obs productobs.Observation, registry *productobs.Registry,
	release, rev, id string) (map[string]any, int) {
	mapping, _ := registry.Lookup(record.Store, obs.SourceKey)
	edge := productEdgeProperties(obs, release, mapping.NumericSearch)
	return map[string]any{"product": id, "feature": rev + "/" + obs.Feature, "props": edge}, productPropertyBytes(edge)
}

func productEdgeProperties(obs productobs.Observation, release string, numeric bool) map[string]any {
	props := map[string]any{"source_key": obs.SourceKey, "raw": obs.Raw, "split_status": obs.SplitStatus,
		"conflict": obs.Conflict, "release_id": release, "numeric": numeric}
	if obs.Items == nil {
		props["value_fold"] = obs.ValueFold()
	} else {
		// Items are validated strings, so this encoding cannot fail.
		items, _ := json.Marshal(obs.Items)
		props["items_json"] = string(items)
		props["items_fold"] = obs.ItemsFolds()
	}
	if obs.Typed == nil {
		return props
	}
	typed := obs.Typed
	props["status"] = typed.Status
	for key, value := range map[string]*string{
		"lo": typed.Lo, "hi": typed.Hi, "lo_canonical": typed.LoCanonical, "hi_canonical": typed.HiCanonical,
		"qualifier": typed.Qualifier, "unit_in": typed.UnitIn, "canonical_unit": typed.CanonicalUnit,
	} {
		if value != nil {
			props[key] = *value
		}
	}
	if typed.Inclusive != nil {
		props["inclusive"] = *typed.Inclusive
	}
	if numeric && typed.Status == "ok" && typed.Qualifier != nil && *typed.Qualifier == "exact" && typed.LoCanonical != nil {
		// For an exact observation the engine sets both bounds to the same value.
		if scaled, ok := scaleProductDecimal(*typed.LoCanonical); ok {
			props["lo_scaled"], props["hi_scaled"] = scaled, scaled
		}
	}
	return props
}

func scaleProductDecimal(decimal string) (int64, bool) {
	if strings.HasPrefix(decimal, "-") || strings.HasPrefix(decimal, "+") {
		return 0, false
	}
	whole, fraction, _ := strings.Cut(decimal, ".")
	if len(fraction) > 6 {
		return 0, false
	}
	n, err := strconv.ParseInt(whole+fraction+strings.Repeat("0", 6-len(fraction)), 10, 64)
	return n, err == nil
}

// Count property names plus their payloads, including both JSON and folded
// item values. Integers use eight bytes and booleans use one. The projection
// excludes the prop_bytes bookkeeping property itself.
func productPropertyBytes(props map[string]any) int {
	var bytes int
	for key, value := range props {
		bytes += len(key)
		switch v := value.(type) {
		case string:
			bytes += len(v)
		case int64:
			bytes += 8
		case bool:
			bytes++
		case []string:
			for _, item := range v {
				bytes += len(item)
			}
		}
	}
	return bytes
}
