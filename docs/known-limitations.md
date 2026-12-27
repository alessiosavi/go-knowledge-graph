# Known limitations

## Agent Responses conversations

- `GKG_AGENT_STATE=off` (the default) keeps `POST /v1/agent/responses`
  stateless: callers keep their history and send it in `context.history`.
- `GKG_AGENT_STATE=memory` stores conversations in process memory only
  (bounded slots and bytes): a restart loses every stored conversation.
- `GKG_AGENT_STATE=sqlite` persists conversations on the state volume. Idle
  retention and disk-pressure eviction can remove conversations. A pinned
  WAL may delay reclamation and lead to `not_stored` responses.
- Restoring a disk snapshot or SQLite export can bring back conversations
  deleted after capture. Re-apply known deletions before allowing traffic.
  See [conversation state backup and restore](deploy-aws.md#conversation-state-backup-and-restore).
- Replayed history is not compacted yet: every stored turn of the path is
  replayed on a continuation, so long conversations grow the prompt.
- Stateful requests through the edge need `GKG_EDGE_ASSERTION_KEY`; a caller
  header without a valid assertion gets `403 caller_unattested`.
- The web UI uses stateless `/v1/agent/responses` requests and keeps follow-up history in the page.

## Document dates and windows

- Undated documents use their ingest time (`document_date_source=ingest`).
- Chunk deduplication keeps facts restated verbatim in a later document
  attributed to the first document and its date. A window that excludes the
  first document hides those facts. The restating chunk is still searchable.
- Entity hits, co-mentions and hidden counts ignore the window.
- Chunk search is exact only within Tantivy's first approximately 1,000 matches.
- A parent scope shares the same text cap across the parent and its subdomains.
  The date window is applied after the cap. More than 1,000 higher-ranked
  matches outside the window in one child can displace an eligible match in
  another child.
- Scoped entity vector search still over-fetches 5× before filtering by
  domain membership, so a parent search can return fewer vector hits than
  requested.
- Eligibility is evaluated per read. A document redated during a request can
  show a date outside the window, or be eligible in one traverse pass and
  ineligible in the next. A top-up can skip or repeat an edge.
- Historical `as_of` reads across versions are unavailable.
- Ranking does not use recency.
- Eval artifacts omit dates.
- A dated resubmit of a document that is still processing returns busy.

## Exact-content ingest deduplication

- Cross-name deduplication requires identical binary decoder input (format,
  text cleaner version and decoder bytes) and a domain resolved before
  conversion. Re-encoded copies, HTML, Markdown and text follow normal
  ingest. Product page URLs in the resolved domain keep their own source.
- Legacy versions acquire a decoder key on a same-source binary re-push or a
  force re-ingest. A first legacy re-push still converts the bytes.
- The guarantee covers one server process. Concurrent standalone CLI
  processes against the same database have no shared admission lock.
- A duplicate submission leaves the target as stored. It cannot attach
  extra refs or clear existing refs. If a target later fails, a subsequent
  submission can be ingested normally.

## PDF extraction (best-effort, pure Go)

When conversion is off (including light mode), PDF text extraction uses
`github.com/dslipak/pdf` v0.0.2 (pinned) and is **best-effort by design**:

- **No OCR** — scanned or image-only PDFs fail with a clear
  "no extractable text" error; they are never silently ingested empty.
- **No tables, columns or figures** — text is extracted in content-stream
  order.
- **Header constraint** — the library accepts only `%PDF-1.0` … `%PDF-1.7`
  at byte 0; a `%PDF-2.0`/`1.8` header is rejected with a clear open error
  (the dispatcher's `%PDF` magic is wider than what can succeed).
- **Trailer pre-flight + isolated parser** — dslipak/pdf v0.0.2 has an
  uncatchable EOF-spin (a lexer loop that never sets its EOF flag) triggered
  by crafted `startxref` offsets, in-range as well as out-of-range.
  `PDFToText` therefore (a) fast-fails unusable trailers
  (missing/malformed/out-of-range `startxref`) and (b) **parses in a
  killable subprocess** (`gkg pdf-extract`, 30 s timeout): a hostile
  document costs one killed child process, never a wedged worker. Panics
  from other malformed inputs are recovered into errors (pinned by walking
  truncated prefixes); both containment layers are pinned by watchdog
  tests.
- The optional sidecar's higher-quality PDF text path is an explicit v0.1
  deferral; the sidecar in v0.1 extracts entities only.
- With the default `GKG_CONVERTER_MODE=docling` (see
  [quickstart](quickstart.md#7-high-quality-document-ingestion-docling))
  docling converts PDFs (scans included) and Office formats
  to markdown before the pipeline; a conversion failure fails the
  document with the converter's reason instead of falling back to the
  best-effort path.
- Conversion runs synchronously within the ingest request. Once conversion
  succeeds, REST returns HTTP 202 for a new submission queued for processing.
  `GKG_CONVERTER_TIMEOUT_S` is gkg's HTTP timeout to the converter (300 seconds
  when unset or 0). `GKG_CONVERTER_SYNC_WAIT_S` is docling's synchronous wait
  (`max(10, HTTP timeout - 20)` when unset or 0). Compose gives
  `DOCLING_MAX_SYNC_WAIT` precedence and uses the same value for both services.
  `GKG_CONVERTER_DOCUMENT_TIMEOUT_S` is the processing budget
  (`max(1, sync wait - max(30, sync wait / 10))` with integer division when
  unset or 0). All three settings are in seconds. With conversion enabled,
  the sync wait must be at least 6 and below the HTTP timeout. The effective
  processing budget must be at least 1 and at least 5 below the sync wait.
  Docling checks the budget between stages and may overrun briefly while a
  stage finishes. After `504 converter_timeout` with no `Retry-After`, the
  converter may still be processing the file. Retry once it is idle or split
  the file. Split very slow scans or catalogues that return
  `400 conversion_timeout` and submit each part separately.
- **Image limits:** conversion is enabled by default, with Tesseract OCR.
  The docling image ships English OCR data only; Italian accents can be
  misread. OCR can drop decimal separators and dashes in small type (a scanned
  brochure's “1.59 – 1.60 mm” was stored as “159-160 mm”), so treat figures
  from scanned PDFs as unverified and correct them by rerunning OCR with
  different settings and resubmitting under the same source, since an admin
  rebuild re-extracts from stored chunks.
  Images above `GKG_CONVERTER_MAX_IMAGE_MP` (12.5 MP by default) are
  refused before conversion; downscale them or raise the cap only on a bigger
  machine after measuring concurrent conversion memory. PNG/JPEG/GIF/BMP/WEBP
  and the first TIFF image directory are checked; unknown or corrupt image
  headers are refused. HEIC/AVIF are unsupported: export as PNG or JPEG.
  Transparent PNGs are flattened onto white. Figures become image placeholders
  instead of embedded base64. Set `GKG_CONVERTER_IMAGES=false` to refuse images.

### Fixture extraction results (recorded)

| Fixture                                                              | Result                                                                      |
| -------------------------------------------------------------------- | --------------------------------------------------------------------------- |
| `internal/ingest/testdata/sample.pdf` (cupsfilter-generated, 1 page) | Full phrase extracted: "GKG sample PDF fixture text for extraction checks." |
| `internal/ingest/testdata/sample.md`                                 | Passed through unchanged; `#`/`##` headings become chunker boundaries       |
| HTML bodies                                                          | Article text via readability or tag stripping, with bounded JSON-LD sections appended as searchable text. Other scripts and styles are stripped. |

### JSON-LD in HTML

- The page must contain a literal, case-insensitive `ld+json` marker. The
  extractor parses up to 64 matching blocks, 256 KiB per block and
  512 KiB total, with a JSON nesting limit of 16. Invalid UTF-8, unpaired
  surrogates, malformed JSON and unterminated blocks are skipped.
- Each distinct node is rendered as a heading and compact JSON property
  lines. Within each group, member order and duplicate keys are preserved.
  Numeric spelling and string contents are preserved. Top-level `@context`
  and media properties are omitted, including embedded media metadata such
  as image captions and licences. Context expansion and reference resolution
  are outside ingest.
- The tail is limited to 500 lines and 128 KiB. Oversized object or
  object-array lines are split into indexed properties where applicable.
  Members with values up to 64 encoded bytes are grouped first, followed by
  those up to 512 bytes that fit on the same line. Other members get separate
  lines. FAQ Question objects stay intact in the rendered tail. Property
  keys over 256 bytes are skipped. Overlong lines use sentence-based chunking
  with UTF-8 byte cuts as needed. Each structured chunk fits in the 4 KiB
  chunk-read window. At most 500 structured chunks are retained per document.
  Omitted keys, lines and chunks are counted in ingest logs. The document
  chunk limit still applies.
- Search and extraction consume the serialized JSON. Property names can
  appear as search terms, and escaped characters may affect text matching.
  Chunks cite the original page. Prices can become stale, and JSON-LD does
  not create or update product records. Resubmit existing pages to index
  their JSON-LD with this decoder. Resubmission is a no-op when the decoded
  text is identical to the indexed text, which includes JSON-LD edits that
  render identically. Facts shown on the page and repeated in its JSON-LD are
  indexed twice: as page text and in the structured section.
- DEL, C1 and bidi control characters inside values are written as JSON
  escapes, so the text carries no hidden characters and values stay the same.
- XHTML is tokenized as HTML, so XML self-closing scripts can hide later
  blocks. Foreign-content handling covers common SVG and MathML cases.
  HTML integration points such as SVG `foreignObject` and MathML
  `mtext` can yield different results from a browser.

## Restart behaviour of in-flight documents

- Accepted **file, text and URL** submissions persist their converted text
  before `202`; queued uploads survive restarts without re-conversion.
  Recovery checks the payload against the graph's content hash. Corrupt
  payloads fail rather than ingesting under a stale identity.
- The private spool is removed once chunks are durable, or the document
  fails or is superseded. Startup sweeps orphan payloads and abandoned
  temporary files before requeueing in-flight documents in the background.
  Retain Compose's `gkg-data` volume as well as Memgraph's volume across
  redeploys.
- **Extraction-schema upgrades:** v2 introduced name-only entity identity;
  v3 links every extracted mention to its chunk and sets entity types by a
  majority vote of typed mentions (ties alphabetical). `gkg serve`, `gkg mcp`
  and `gkg migrate` upgrade outdated graphs by clearing derived entities,
  mentions, facts and judge audits, then re-extracting
  previously extracted live documents from stored chunk text. Documents,
  chunks and fingerprints are retained; no source re-fetch is needed. The
  graph is partial until the recovery queue drains (`gkg migrate` waits for
  re-extraction to finish; it exits nonzero if any document fails and leaves
  those documents queued for `gkg serve`), and judge audits are regenerated.
  Previously failed and superseded documents are not requeued. `gkg ingest`
  refuses an outdated graph; run `gkg migrate` or start `gkg serve` before
  ingesting.
  Schema v4 migrations require `GKG_DOMAIN_SEED_FILE` covering every live source
  (or `detect-all` for development). `gkg preflight` is read-only, and
  `gkg migrate --schema-only` leaves re-extraction to the next `serve` startup.
  After the rebuild, run `gkg judge backfill --budget-calls N` with the owner's
  approved call budget: a crash during verification can leave unjudged candidates
  in a completed document; those candidates remain invisible until backfilled.
- Legacy or missing-spool **URLs** re-fetch and re-convert, then hash-check;
  a mismatch after a source or decoder change fails with a resubmit hint.
  Missing-spool **files/text**
  cannot reload; re-push them. **Failed** documents are not automatically
  retried: re-push the content, including after an extraction timeout.
- The spool supports one gkg process per directory and defaults to 1024
  entries / 1 GiB of serialized payloads. Full spools return `503` and
  `Retry-After: 30`; write failures return `500` before acceptance. See
  [USAGE](../USAGE.md) for standalone paths and configuration.
- Sidecar inference is serialized per process. The 300-second default
  `GKG_EXTRACTOR_SIDECAR_TIMEOUT_S` includes queueing behind other workers,
  so slow batches or a larger pool can still require a higher timeout.

## Deleting documents

Deletion is permanent: `DELETE /v1/documents/{id}` removes the document
node with its chunks, fact edges and mentions, the judge verdicts cached
for its facts, its rejected-fact audits, and prunes the entities left without relationships. There
is no undo and no tombstone. A verdict belongs to the document that first
asked for it; an identical request from another document reuses it, and
pays the judge again only after that first document is deleted.

`?chain=1` removes every version of the same source identity — superseded
history included — in one all-or-nothing transaction; the API default
without the flag is strictly per-version (the UI's ✕ always sends the
chain flag, matching "remove this document from the graph").

Deleting a document whose pipeline job is still running is benign: the
worker's later writes fail with `not found`, are logged, and the job is
dropped — the document does not come back. A concurrent resubmit of
identical content can recreate the same content-addressed id after the
delete.

A per-version delete of an older version while a newer version is finishing
is benign: the newer version completes normally.

## Other v0.1 notes

- With the stack down, a host-run binary's ingests fail at extraction or
  conversion because the defaults need sidecar/docling. There is no silent
  fallback; set the modes explicitly for a setup without those services.

- No crawling/scheduling, no multi-tenancy (see the design's non-goals).
- The gliner2.5 (Apache-2.0) local extraction swap is a v0.1 item: the
  pinned `glinerel-fast` 0.1.1 runtime only loads GLiNEREL checkpoints (its
  config contract rejects the gliner2.5 architecture). For a fully free
  extraction path in v0, point the `openai` provider at any
  OpenAI-compatible endpoint.
- URL fetches are capped at `Ingest.MaxURLMB` (default 10 MiB), uploads at
  `Ingest.MaxUploadMB` (default 20 MiB), and JSON bodies on the read
  endpoints at 1 MiB.

## Product page association

Exact URL matching lowercases the scheme and host, removes the fragment and
strips trailing path slashes. HTTP and HTTPS, `www` and apex hosts, Unicode
IDNs and punycode, percent-encoding case in paths and queries, dot segments
and explicit default ports are compared as-is and identify different pages.
Redirect targets can still match through the document's `final_url`.

Page-key inference scans done documents in the product's bound domain and
matches eligible opaque sources by their last segment. A namespaced source
can match an unrelated product when it shares that product's unique page key.
When multiple products in the domain share a key, page-key inference drops
that key. The URL and page-key index legs each have a 200,000-row and 64 MiB
input budget. When page-key coverage is unavailable, product detail reports
`pages_partial`, retains direct pages and sets `pages_missing` to false.
Page-key matches can reflect a later snapshot than the record and direct
pages.

Chunk product enrichment reads documents and live refs in one batch, then
resolves inferred links against the catalogue snapshot. The two reads can
reflect different instants. If either inferred leg is capped or unavailable,
`get_chunks` reports `links_partial` and keeps available document links.
When a display row is missing, only that product's inferred links are dropped.
`products_total` includes up to 50 URL owners per document across the source
and redirect URLs, in store, product ID, and graph ID order. Extra URL owners
are excluded from the count unless supported by other evidence. When the
inferred links are otherwise available, truncation reports
`links_partial: owners_truncated`.
The code-matching leg reports its own status in `products_error`. The
reported total counts the available associations when either status is set.

## Read-only Cypher surface

- `POST /v1/cypher` (and the future MCP `cypher` tool) accepts one
  statement; write clauses and data loaders are rejected, and `CALL` is
  limited to the `vector_search.` / `text_search.` namespaces.
- `UNION` is rejected: a Cypher `UNION` applies its `LIMIT` per branch, so
  the post-union row cap (`Limits.CypherRows`) cannot be enforced on a
  single statement. Queries without a LIMIT gain `LIMIT $cypher_rows`; a
  LIMIT that is not a plain integer or `$cypher_rows` is rejected because
  an expression (`LIMIT 2 * 1000`) would exceed the cap.

## Ask the graph agent (optional)

- Off by default (`GKG_AGENT_ENABLED=false`); while off, `POST /v1/agent/ask`
  answers 501 and the web UI keeps its panel hidden.
- Answers are LLM-generated and can be wrong: the response's `evidence`
  array carries the raw tool results, which are the source of truth.
- Needs an OpenAI-compatible chat endpoint; function calling is preferred,
  and endpoints that reject the `tools` parameter fall back to a
  constrained JSON plan (one round of tool calls, then a final answer).
  When streaming is supported, these providers keep streaming the final
  answer and pay one extra rejected request per streamed ask.
- A provider that does not actually stream is detected automatically
  (`GKG_AGENT_STREAM`, default on). With default generation settings, the
  agent remembers the fallback to non-streamed answers for the process lifetime.
  A request with explicit generation settings negotiates its own fallback
  without changing the streaming capabilities recorded for future requests.
- Provider cost and latency apply to every ask. Each ask is bounded by
  `GKG_AGENT_MAX_STEPS` (default 6, hard cap 30 model turns that request
  tools), `GKG_AGENT_MAX_CALLS_PER_STEP` (`agent.max_calls_per_step`, default
  16, valid integers 1–32), and `GKG_AGENT_TIMEOUT_S` (default 60),
  including one final tools-less turn when the step or context
  budget is reached. A failed or empty budget final turn returns a bounded
  notice with the gathered evidence; cancellation/deadline errors still
  fail the ask.
- Tool-result transcript copies are capped at 32 KiB each. Clipped copies
  include truncation guidance. `GKG_AGENT_CONTEXT_BUDGET_KB` (default 256 KiB)
  stops further tools once cumulative copies reach the budget. With parallel
  tools (`GKG_AGENT_PARALLEL_TOOLS`, default 4) the check runs once per model
  turn, so one turn can add up to `GKG_AGENT_MAX_CALLS_PER_STEP` × 32 KiB
  (default 512 KiB) past it; with `GKG_AGENT_PARALLEL_TOOLS=1` only the final
  result may cross the threshold. Skipped calls still get paired budget-error
  results. This budget counts tool-result bytes. Questions, tool arguments,
  and other messages also consume model context. Evidence may be large when
  it retains the full tool result. The product tools fit their results to
  the 32 KiB budget and report omissions using
  `features_omitted`, `mentions_omitted_for_budget`, `pages_omitted_for_budget`,
  `truncated`/`omitted`, or a shorter `find_products` page with a cursor.
  The agent's `search` tool also fits `auto` and `product` results before
  recording evidence and reports the number of hits dropped for the budget in
  `hits_omitted`. In an answer mode mixed search, the products listed past half
  the limit are dropped first.
- In answer mode, mixed searches list up to 20 products (the limit if lower,
  half of it above 40), with room for passages of at least half the limit beside
  them. A result can hold more hits than the limit, which the tool description
  still calls a maximum. A search with limit 1 returns a passage. Outside answer mode,
  `GKG_AGENT_SEARCH_PRODUCTS` (`agent.search_products`, default 3, valid integers
  1–20) caps product hits, up to half the result limit. The prompt rule to search
  with the shopper's whole description is active only with `GKG_PRODUCT_TEXT_SEARCH=on`.
- Structured answers share a card limit across products and alternatives.
  `GKG_AGENT_ANSWER_MAX_PRODUCTS` (`agent.answer_max_products`, default 10,
  valid integers 1–10) sets that limit, and the request's `max_products`
  can lower it. The model is prompted to open and cite fitting products
  within the limit. Search coverage and tool budgets can further reduce
  the selection. Passage citations have a separate limit of 10.
- An answer for which the model opened no product record shows cards only for
  products on screen or known from the stored conversation, so a fitting product
  cited straight from a search list has no card. Reading a passage linked to a
  product does not count as opening its record. When the model opened any record,
  products it cites can have cards without having been opened, if the reply holds
  more than half of the words of their title. A product it names in another way,
  such as by code only, then has no card. A reply that marks
  only alternatives does not resolve variant IDs on screen, so such a product can
  lose its card.
- Answer HTML uses the reader’s sanitized Markdown pipeline, with all images
  omitted. Raw HTML is omitted and unsafe link destinations become `#`.
  Progressive deltas remain plain text until the done event replaces them.
- The edge defaults its ask timeout to `GKG_AGENT_TIMEOUT_S + 30`; explicit
  `EDGE_ASK_TIMEOUT_S` values below agent timeout + 15 prevent startup.
  Raising the agent timeout increases the time and provider cost an ask may
  consume; both JSON and streamed edge routes use the aligned timeout.
- Read-only by design: the tool set mirrors the MCP read set — no ingest in
  v1. Tool outputs are treated as untrusted data in the prompt, but
  ingested documents can still attempt prompt injection; the read-only
  boundary and the step/timeout caps are the hard limits.
- No chat memory: each ask is independent.

## Entity embeddings (optional)

- With `Embedder.Enabled` the pipeline embeds each ingested document's
  distinct entity names after merge (batches of ≤64) and ensures the
  `entity_vec` vector index (cosine, capacity 10k); the provider is the
  OpenAI-compatible default or the asymmetric `furls` service (see
  [quickstart](quickstart.md#6-optional-embeddings-and-the-judge)). With
  `Embedder.Dim > 0`
  the dimension is requested from the provider (`dimensions` parameter) and
  validated on every response; `Dim = 0` accepts the provider's native
  dimension. Embedder failures are logged and never fail a document:
  entities simply stay unembedded.
- The index dimension is fixed at creation: pointing embeddings at a
  different model dimension later fails with a clear dimension-mismatch
  error instead of silently skipping vectors.
- Embedding runs after merge like the judge: recovery of a `merged` /
  `verifying` document skips it, and an unchanged re-submit is a no-op —
  use `force` to re-embed such documents.
- Entity deletes clear the `embedding` property first so the index drops
  the entry. Out-of-band deletes can leave stale index entries that make
  vector searches error until Memgraph reclaims them (observed within about
  a minute); searches degrade to text-only meanwhile (never dropping text
  recall) — rebuild the index after such maintenance.
- **Entity embedding-space switches warn when there is no chunk vector marker**: vectors from different
  providers/models live in different spaces, and two 768d spaces are
  indistinguishable to the store. At startup gkg records the active space
  (`provider|model|dim`) in a `:GkgMeta` marker node and logs a prominent
  warning when it differs from the stored one; the migration is to clear
  `Entity.embedding`, `DROP VECTOR INDEX entity_vec` and re-ingest (see
  [quickstart](quickstart.md#6-optional-embeddings-and-the-judge)).
- With the `furls` provider, every distinct entity name embedded at ingest
  becomes a persisted document-side row in the embeddings service (its
  content-hash cache, no TTL) — that is the service's contract and what
  makes unchanged re-ingests cheap.
- Vector search is approximate: entities whose distances are exactly tied
  (for example, distinct entities that share an identical embedding) may be
  selected arbitrarily among the tied set.

## Dense chunk vectors (optional)

- Dense passage search defaults off. The index uses one shared model,
  dimension and prefix generation. In an enabled mode, an established chunk
  vector marker blocks shared model and dimension changes until migration
  support exists. Prefix
  changes require a fenced backfill. See the [switch procedure](../USAGE.md#dense-passage-search).
- The first version uses the deterministic document title and passage text.
  It budgets 8,192 UTF-8 bytes per input, 32,768 input bytes per request and
  at most 32 entries on furls. A crashed worker may resubmit an entry after
  provider success. Token metrics estimate successful input volume.
- Furls keeps document-side inputs in a content-hash cache without a TTL.
  Domain approval controls future dispatches. A move, rewrite, deletion or
  pause affects graph records and future requests. Provider-side deletion
  requires a separate retention capability.
- Run one `gkg serve` process per database. Serve binds its REST listener
  before starting the worker. Instances on different addresses can dispatch
  independently. A replacement can also bind after the old listener closes
  while the old worker is shutting down. The Compose deployment stops the old
  container before starting its replacement.
- The worker compares the approval snapshot with the serving process's
  mutation counter before dispatch. A move or deletion after the check can
  race with the start of the request, and an in-flight request cannot be
  recalled. The worker discards the result at commit if the document has
  been deleted or is outside the configured approval list.
- The 75% memory admission ceiling and resize reserve are provisional.
  Pinned-image measurements and deployment admission before Memgraph
  recovery belong to T6a2. Size the initial index for the approved corpus.
  Index drops can materialize vectors as properties and require a maintenance
  window. The worker leaves existing index configuration in place.
- Global ANN underfills when many nearest candidates fall outside the resolved
  scope or date window. Retrieval starts at five times the requested limit and
  grows up to 640 candidates per round within the read budget. A later timeout
  preserves usable earlier rounds. BM25 and entity results remain available
  through optional vector failures.

## Text search and aliases

- Entity text search is **name-only by design**: `entity_text_v2` indexes
  `name` and `domain_tok`, and excludes `aliases`. Alias-only lookups miss
  (pinned by `TestSearchAliasesAreNotIndexed`). Memgraph text indexes
  (Tantivy) do not index list properties.
- Bootstrap references `text` and `name` before `domain_tok` for rollback
  compatibility with Memgraph 3.14. That version skips a text-index property
  declared after one with a higher internal ID (IDs follow the first use of
  a property name). Memgraph 3.15 indexes `domain_tok` without this ordering.
- Outside answer mode, `kind: auto` merges entity and passage hits. Dense
  passage hits put exact entity names first, then alternate passages and
  entities by rank within each kind. With a small `limit`, entity matches can
  crowd passages out. In answer mode, mixed search lists products and passages.
- Traversal surfaces one edge per (head, rel, tail, chunk); the same triple
  appearing in several chunks is intentionally several evidence rows.

## Edge (nginx + ModSecurity)

- **One password = full access**: every login can ingest, delete and ask; there
  are no per-user permissions.
- **JSON bodies are capped at 4 MiB at the edge** (pasted text, MCP calls);
  files keep 20 MiB. In `DetectionOnly` mode the cap is not enforced
  (ModSecurity processes oversized bodies partially) — keep that mode short.
- **Not exposed through the edge:** `/v1/admin/rebuild`, `/v1/admin/domains/*`, `/v1/cypher`, `/metrics`, `/readyz`; use
  the `cypher` MCP tool, the host loopback port for rebuild, and the
  in-container CLI for domain mutations.
- **Free-text fields are not WAF-inspected for attack payloads**: document
  text, search queries and agent questions are data to gkg (parameterized
  Cypher, no shell, sanitized rendering), so the SQLi/RCE/XSS/LFI/RFI/injection
  and protocol rule tags skip exactly those fields; every other field, header
  and the URI stay inspected.
- **Java-exploit rules skip the raw body of `POST /v1/ingest` and `POST /mcp`**
  (gkg runs no JVM; design documents contain Java code); they still inspect
  query parameters and headers. The restricted-upload filename rule (932180)
  is off for ingest uploads only, because it substring-matches names such as
  `dockerfile-notes.md` and gkg never writes uploads by name.
- **Matched request data reaches the WAF audit log** for blocked requests (an
  attack excerpt, never the password or the internal key); the log stays on
  the box with Docker's rotation (3 × 10 MB per service).
- **Reload and long streams:** after a certificate renewal an old nginx worker
  stays alive while an MCP session it serves remains open (the pinned image
  has no place for `worker_shutdown_timeout`).

### Domain filtering

`GET /v1/domains` lists domains with done-document counts, including empty
domains created through the admin API. Text search scopes inside the v2 index
using an opaque token and then checks the exact slug before ranking/limiting. Scoped entity vector
search over-fetches 5× and post-filters; a small domain can return fewer
results than the requested limit. Ask scope is enforced on answer tools;
guarded Cypher is not domain-enforced and relies on the stated prompt scope.
Name lookup uses indexed `Entity.name_key` and `EntityKey` folding at v4
(possessives and edge punctuation included); legacy graphs retain the
case-folded name scan. Ambiguous unscoped names return one candidate per domain.
Name lookup also matches folded variants on an exact miss, and entity selectors
follow merge redirects one hop.
Domains created after the last advisory fold rebuild need another rebuild before fold name lookup can match them.

### Subdomains

- The hierarchy has one level and at most 100 children per parent. A product
  store binding on either domain blocks linking, and a linked domain refuses
  product store binding.
- A linked parent or child refuses move, merge, undo and empty-domain
  deletion. Clear the relevant links before the operation and relink any
  surviving domains afterward. Undo restores document domains and does not
  recreate cleared links.
- Before manually rolling back to a pre-hierarchy build, clear each link
  with `gkg domain parent -domain <child> -clear`. Clearing works even with
  stranded operations or a legacy binding. Verify that
  `MATCH ()-[r:PART_OF]->() RETURN count(r)` returns zero before starting the
  older build. Older builds ignore links and can bind product stores to linked
  domains. They cannot delete a domain with a remaining relationship.

## Admin reachability and historical audits

`POST /v1/admin/rebuild` is protected by the configured internal bearer, the
`127.0.0.1` port publish and the closed edge route map. It has no socket peer
check, so the host curl in the quickstart works. Domain admin routes additionally
require a loopback peer: host requests through the published port arrive from the
Docker gateway and receive 403 `loopback_only`. Run `docker compose exec gkg gkg
domain create|parent|move|merge|rename|undo …` on the box from the deployment directory (or pass
its existing Compose project name) so the CLI calls serve on `127.0.0.1` inside
the container.

Audit rows written before relation-ID sanitation retain their unsanitized
relations and IDs; judging the same fact again can create a second audit row.
The v4 rebuild resets these audits.

## Product attribute meaning search

- Version 1 uses one embedding space, FURLs Gemini Embedding 2 at 768 dimensions.
- The evaluation gates use cross-vertical negatives. Same-store “no such
  product” queries are reported separately.
- A small store can be missed when more than 16,384 closer vectors belong to
  other stores. `candidates_truncated` reports the candidate cap.
- Stored attribute texts retain at most the first 2,048 UTF-8 bytes.
- `checked` means the store and source key belong to the active release.
  A key can be checked before the product has a released observation for it.
- The FURLs embedding service retains its own copy of the document-side
  texts it embeds, including product attribute texts.
