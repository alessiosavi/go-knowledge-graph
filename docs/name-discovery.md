# Catalogue and entity name discovery

The primary journey starts with a shopper who only knows a spoken or approximate
name. The agent keeps ordinary passages, suggests possible products and uses
`get_product` to check them. If a word has both meanings, ask for a brand or code
when the question and retrieved evidence cannot distinguish them.

## Integrators

`POST /v1/products/search` and MCP `find_products` accept a third mode.

```json
{"name":"Crystle","domain":"shop","limit":5}
```

Supply 1–500 trimmed characters and only an optional exact domain and a limit
of 1–20 (default 10). The result has `mode: name` and `hits` with a product,
a match reason and, for suggestions, the matched query span. A lookup can
return no hits. If the base title index exceeds 200,000 searchable rows or
its estimated 64 MiB budget, REST returns HTTP 503 with `index_too_large`.
When the base index is available, `partial` signals an incomplete optional
source such as the code or spelling index. Spelling checks
get up to 50 ms, reserving 5 ms before the caller deadline. When that budget
expires, completed code and title hits remain available as partial results. The existing
feature cursor, semantic query, identifiers, canonical keys, folds and
`get_entity` selectors keep their original meaning.

## Operations

Discovery uses only observed catalogue names, brands, variant titles,
released name fields and scoped entity labels. Exact SKU and reference
lookups use the identifier index. The search component accepts the deprecated
`GKG_DISCOVERY_WORD_LISTS` and `GKG_DISCOVERY_LOCALE` inputs for compatibility.
Remove those settings from deployment configuration. Search owns removing
them one release after migration is confirmed. No dictionary file is read.

The Unicode trie compares observed spans after the existing catalogue fold.
Queries of up to four characters use exact and boundary matches. Five to
seven characters permit one edit and eight to 32 permit two. Digits must
agree. The agent preserves the ordinary ranking and offers at most one
separate unverified suggestion covering half the query terms. An open and
independent context are required to establish ambiguous names. Explicit
REST and MCP name mode retains its bounded merged list.

Each product partition is built from the same versioned snapshot as title
search. Under memory pressure a domain falls back to single-word matching
and reports partial coverage. Identifier and title reads remain independent.

## Reproduction

Run `memcap 4G -- go test -p 1 ./internal/graph -run TestNameReplay -count=1 -v`
with `GKG_REPLAY_DIR` containing the private catalogue export, `testset.jsonl`,
`meaning-live.jsonl` and `logq.jsonl`. Set `GKG_REPLAY_CATALOGUE` to the export
filename. For the deletion-index control set `GKG_REPLAY_INDEX=deletion`.
Run `TestNameIndexComparison` separately with `GKG_SCALE` set to 1, 10 and 100.
The replay excludes generated matches and development product IDs. It measures
candidate availability, including the first three ordinary results plus one
suggestion. It cannot measure final answer quality.

See the [grounded retrieval measurements](grounded-retrieval.md) for the
paired comparison, supported selections and scale limits.
