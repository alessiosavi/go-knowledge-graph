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

Exact codes, titles and changed title boundaries are available in explicit
name mode. Without configured word lists, boundary suggestions are ambiguous
and the ordinary agent search retains its existing behaviour. Set
`GKG_DISCOVERY_WORD_LISTS` to comma-separated local UTF-8 files with one word
per line (the first field is used). Include ordinary and inflected vocabulary
for all served languages. A missing configured file or empty combined vocabulary
fails startup. Limits are 24 MiB of input and 1.2 million entries. Set
`GKG_DISCOVERY_LOCALE=it` only to enable the Italian phonetic fallback.
Restart to replace dictionaries or unset both settings to roll back.
No dictionaries, customer records or external services are bundled.

With word lists the agent searches the same catalogue snapshot for title,
meaning and spelling candidates. A title boundary match outranks a single edit.
A second edit requires eight query characters. Digits must match within an
edited span. Only rare spans and unfamiliar words qualify for edits. An
exact code or title leads. At most five name suggestions interleave with
existing results, subject to the existing product and passage budgets.

A suggestion alone never enters the structured answer citation ledger. Ambiguous
suggestions also require a brand or category token from the original question,
or a visible code match in an independently retrieved passage. Free-form prose
and external clients still require their own grounding checks.

Entity text search uses the same spelling rules and exact aliases when word
lists are configured. It rechecks proposed labels against live entities within
the resolved scope. The one-minute cache admits at most 16,000 labels across
the graph and skips labels over 256 bytes. Oversized graphs, store errors
and builds exceeding the 150 ms budget fall back to text search with a
30-second retry interval. A caller cancellation or shorter deadline permits
immediate retry. Edits to aliases may take a minute to appear.

## Reproduction

Run `memcap 4G -- go test -p 1 ./internal/graph -run TestNameReplay -count=1 -v`
with `GKG_REPLAY_DIR` containing the private catalogue export, `testset.jsonl`,
`meaning-live.jsonl` and `logq.jsonl`. Set `GKG_REPLAY_CATALOGUE` to the catalogue
filename, `GKG_REPLAY_WORD_LISTS` to the dictionary paths and `GKG_REPLAY_LOCALE`
to the serving locale. The replay compares title plus frozen meaning hits with
the new interleaving. Timing excludes remote embedding and graph reads.
The replay excludes generated matches and any test query sharing a development
gold ID. Treat it as development data once used for tuning. The regression check requires 84% Hit@1, 89% Hit@3, no exact or top-three losses, no net loss of labelled fits per surface, full index coverage and local p95 under 200 ms. Use a fresh,
independently labelled catalogue before enabling a new language.
