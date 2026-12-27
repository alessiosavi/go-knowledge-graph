# gkg usage guide

Practical day-to-day usage of **go-knowledge-graph**: ingest knowledge,
explore the graph, and query it from agents. Installation and configuration
live in the [README](README.md) and [quickstart](docs/quickstart.md);
product limits are recorded in [docs/known-limitations.md](docs/known-limitations.md).

## 1. Ingest knowledge

Ingest text, files (Markdown/txt/PDF/DOCX/… — rich formats convert through
docling by default) or URLs. Every submission becomes a
document with full provenance. Within the same source identity, unchanged
content is a no-op and changed content supersedes the previous version.

**CLI** (runs the pipeline synchronously):

```sh
gkg ingest notes.md                      # a file
gkg ingest https://example.com/article   # a URL
echo "Ada Lovelace wrote the first algorithm." | gkg ingest -
gkg ingest -source notes/ada renamed.md  # keep an earlier source's identity
gkg ingest -date 2024-03-01 catalogue.md # record the source's publication date
```

**REST**:

```sh
curl -s -F 'file=@notes.pdf' -F 'document_date=2024-03-01' localhost:8080/v1/ingest
curl -s -H 'Content-Type: application/json' \
     -d '{"url":"https://example.com/article","document_date":"2024-03-01T12:30:00+01:00"}' localhost:8080/v1/ingest
curl -s -H 'Content-Type: application/json' \
     -d '{"text":"...","source":"notes/ada"}' localhost:8080/v1/ingest
```

**Choose a domain.** Pass `domain` in REST JSON, a multipart form, or
the MCP `ingest` arguments. Use an existing ID or a unique exact display
name, matched case-insensitively. gkg trims the value and checks IDs first.
Omit it or pass an empty string for automatic detection. Find IDs and names
with `GET /v1/domains` or find a document's domain ID with MCP
`list_documents`. Poll REST or MCP status for the assigned domain.

```sh
curl -s -F 'file=@notes.md' -F 'domain=d-33749d74' localhost:8080/v1/ingest
curl -s -H 'Content-Type: application/json' \
     -d '{"text":"Research notes","source":"notes/lab","domain":"Research / Lab"}' localhost:8080/v1/ingest
```

With extraction schema v4, a new version is assigned to the chosen domain
at admission. Older versions retain their domains. If the exact content
already exists in another domain, the submission returns `domain_conflict`
even with `force`. To place those same bytes in the chosen domain, delete
the existing version and submit again. A single product-ref pin on a new
version must match the choice. An unknown domain returns `unknown_domain`,
and a name shared by several domains returns `ambiguous_domain` with the
matching IDs.

**Document date.** Use the optional `document_date` field in REST or MCP,
`-date` in the CLI, or **Document date** in the web UI for text, URLs and
files. Enter the date the source was written, sent or published as
`YYYY-MM-DD` (midnight UTC) or an RFC 3339 timestamp with an offset.
gkg normalizes the value to UTC and rejects dates before 1900 or more than
24 hours ahead of the server clock.

Document views show the effective `document_date` and
`document_date_source`. The origin is `caller` for a supplied date and
`ingest` for the version's ingest timestamp, with creation time as the
fallback for older records. Omitting the date on a reused version keeps
its stored date. An unchanged-content resubmission can update the date and
return `noop: true` without reprocessing. Changed content still creates a
new version, with its own date. Supersession follows ingest version order.

Submissions are queued: poll the returned id until it reaches `done`:

```sh
curl -s localhost:8080/v1/documents/<id>/status
```

Before returning `202`, gkg saves the converted text and submission metadata
to a private spool. Queued files, text and URLs survive a gkg restart without
re-uploading or converting again. Once chunks are persisted, recovery uses
them and removes the spool entry. Failed documents still need a re-push.

gkg cleans decoded text from Docling, native PDF extraction, Markdown,
plain text, and HTML before hashing or chunking it. It replaces invalid UTF-8,
strips control characters except tabs and line breaks, and removes bidi
embedding, override, and isolate controls (U+202A–U+202E and U+2066–U+2069).
A run of these bidi controls becomes one ASCII space only when both adjacent
characters are non-whitespace, the right character is not a combining mark,
and exactly one side is a right-to-left letter. If the left character is a
combining mark, gkg uses the preceding base character for the letter check.
gkg preserves left-to-right and right-to-left marks (U+200E and U+200F).
gkg repairs a repeated standalone right-to-left glyph when it is the only
distinct lone RTL letter outside fenced code, occurs on at least three lines
there, and the document has no multi-letter RTL token after bidi
normalization. It removes every occurrence of the glyph from a line whose body
starts with it when the line has a Markdown list marker or contained a bidi
control before normalization. It also repairs reversed Markdown list items
where the token before the last glyph starts with an uppercase letter or digit.
gkg collapses long dot leaders after text on the same line. Glyph repair and
leader collapse skip fenced Markdown code blocks. Indented code blocks are
eligible for cleaning.

The Memgraph `:Document` node records `text_clean_version` (currently `1`) and
the counts `text_invalid_utf8`, `text_controls`, `text_bidi_controls`, `text_glyph_lines`,
`text_leader_runs`, `text_fffd_removed`, and `text_fffd_remaining`. An
invalid byte run counts as one replacement. The `gkg_text_clean_total{step}`
metric adds these counts on each admitted submission, including force
resubmissions. Duplicate no-op submissions and reloads skip the increment.

For a binary document with a stored decoder key, an unchanged resubmission
under the same source identity is a no-op before decoding. After a converter
or text cleaner upgrade, resubmit the original input under that source with
`force: true` (REST or MCP) or `gkg ingest -force` to reprocess it. If the
cleaned hash changes, gkg creates a new version and supersedes the old one
when processing succeeds. Use the admin rebuild to rerun extraction from
stored chunks. Text submitted without a source gets its source identity from
the content hash. To supersede an existing text version, resubmit with the
same explicit source.

A rejected fact stays rejected on a forced re-ingest while its chunk text is
unchanged. The rejection covers every occurrence of the same head key,
relation and tail key in that chunk. Ingest skips writing or judging the fact
and increments `gkg_sticky_rejections_total` once per suppressed fact after
per-chunk deduplication. Rejections recorded only for falling below
`store_floor` are re-evaluated against the current score.

Editing or re-splitting text clears rejections for changed and removed
chunks. A new document version has its own chunk IDs. Restoring a superseded
version reuses its chunk IDs. Recreating those chunks clears their earlier
rejections so the facts can be judged again.
The admin extraction rebuild clears all rejections for the document,
including when used to switch presets. Section-label repair clears
rejections whose endpoint mentions are no longer present in the chunk.

A queued submission from before this change can still use its original
spooled text if it matches the stored hash. Without a spool entry, a queued
URL is fetched and cleaned again. If the new hash differs from the stored
hash, processing fails with `source content changed`, and you must resubmit.
Queued file and inline text submissions without a spool entry also need
to be resubmitted.

Compose stores the spool in the `gkg-data` named volume; keep that volume
alongside Memgraph's data. For standalone `gkg serve`, the default is
`$HOME/.local/share/gkg/ingest-spool` (created automatically); set
`GKG_INGEST_SPOOL_DIR` to another writable persistent directory if needed.
Use one gkg process per spool directory. `GKG_INGEST_SPOOL_MAX_COUNT` (1024)
and `GKG_INGEST_SPOOL_MAX_BYTES` (1073741824, 1 GiB of serialized payloads)
bound queued storage, including leftover `.prev` backups. When full, REST returns `503` (`error: ingest_busy`)
with `Retry-After: 30`; retry after capacity is freed. A forced resubmit,
a failed or superseded version retry, or a date change can return `503`
(`error: document_busy`) with the same retry header while a worker holds the
document's processing lock. An unchanged live version without force returns
a no-op immediately when the date is omitted or equals the date an earlier
submission stored on that version,
even while processing or when the spool is full or unavailable. A spool write failure returns `500`
(`error: ingest_unavailable`).

`GKG_INGEST_STOPLIST_FILE` optionally points to a private entity-name stoplist
overlay: one literal entry per line; blank lines and lines beginning with `#`
are ignored. Entries match normalized names without case or diacritic differences.

Set `GKG_INGEST_FETCH_PROXY` (`ingest.fetch_proxy` in YAML) to route ingest URL
fetches through one trusted HTTP proxy (`http://` URLs only), for example to fetch a site's
regional content. The URL can carry credentials in its userinfo. Empty or unset
uses direct fetches. Ingest ignores `HTTP_PROXY` and `HTTPS_PROXY`. The SSRF
guard checks each destination URL and the proxy's public dial address. The
proxy controls the connection to the destination. A proxied fetch must land on
the requested host and escaped path. Host case, one leading `www.`, the scheme's
default port (80 for http, 443 for https), one trailing slash, scheme, query,
and fragment are ignored. An empty path is treated as `/`.

`GKG_INGEST_FETCH_RETRIES` (`ingest.fetch_retries` in YAML) sets the number of
additional proxied attempts (0–10, default 3). Wrong-page landings, transport and
body read errors, and HTTP 429, 500, 502, 503, and 504 trigger retries. Each
attempt opens a fresh proxy connection so a rotating proxy can assign a new exit.
Attempts have their own `GKG_INGEST_FETCH_TIMEOUT_S` limit and wait 1, 2, 4, then
up to 8 seconds between retries. Setting retries to 0 still checks the landing
page. If the final error reports another page, submit that landing URL when
it is the page you want. The URL fetch runs inside `POST /v1/ingest`; the edge
derives `EDGE_INGEST_TIMEOUT_S` from these settings when it is unset. An explicit
value should cover the worst case: (retries + 1) ×
`GKG_INGEST_FETCH_TIMEOUT_S` + the backoff waits (1 + 2 + 4 + 8 … s) +
`GKG_CONVERTER_TIMEOUT_S` for a converted body + a margin. With the defaults the
fetch alone can take 4 × 30 + 7 = 127 seconds.

When a submission needs conversion, it runs synchronously. A successful new
REST submission enters the worker queue and returns HTTP 202. The three
converter settings are in seconds.

| Environment setting | YAML key under `converter` | Purpose and default |
| --- | --- | --- |
| `GKG_CONVERTER_TIMEOUT_S` | `timeout_s` | gkg's HTTP timeout to the converter. Unset or 0 uses 300. |
| `GKG_CONVERTER_SYNC_WAIT_S` | `sync_wait_s` | Docling's synchronous wait. Unset or 0 uses `max(10, HTTP timeout - 20)`, normally 280. With conversion enabled it must be at least 6 and below the HTTP timeout. |
| `GKG_CONVERTER_DOCUMENT_TIMEOUT_S` | `document_timeout_s` | Docling's processing budget for one document. Unset or 0 uses `max(1, sync wait - max(30, sync wait / 10))` with integer division, normally 250. With conversion enabled the effective budget must be at least 1 and at least 5 below the sync wait. |

Compose gets the document budget from gkg's service env file (`GKG_ENV_FILE`,
default `.env`). Compose interpolates the shared sync wait for both services
and gives `DOCLING_MAX_SYNC_WAIT` precedence. If you set `GKG_ENV_FILE`
directly, also pass that file to `docker compose --env-file` to apply its
sync-wait setting to both services. `make up ENV_FILE=…` handles both inputs.
With a separately managed docling service, match `GKG_CONVERTER_SYNC_WAIT_S`
to its `DOCLING_SERVE_MAX_SYNC_WAIT`.

- `converter_timeout` (HTTP 504) means the converter's synchronous wait or
  gkg's converter HTTP deadline expired. The file may still be processing.
  The response omits `Retry-After`. Retry once the converter is idle or split
  the file.
- `conversion_timeout` (HTTP 400) means the document exceeded its conversion
  budget. Split the file into smaller parts and submit the parts separately.

Sidecar inference runs one request at a time per process, using the available
CPU threads. `GKG_EXTRACTOR_SIDECAR_TIMEOUT_S` defaults to 300 seconds per
batch of up to eight chunks, including time queued behind other workers
(four by default). Tune it for slower machines or larger worker pools;
serialization avoids CPU oversubscription but cannot guarantee a deadline.

**From the UI**: the ingest box also takes one file — pick Kind → File,
choose it, and the Source field prefills with the filename (it stays
editable). Keep the same source string when re-uploading a changed or
renamed file and it supersedes its previous version (`gkg ingest -source
notes/ada renamed.md` is the CLI equivalent). The optional Labels field
suggests the shipped presets listed below and accepts custom preset names.
Leave it empty for `general`. Rich formats (pdf, docx, …)
convert through docling by default. Extraction uses the GLiNEREL sidecar
by default; both services start with `make up`.

The graph stores `decoder_input_sha256` for binary files and fetched binary
URLs. This key includes the decoder route, normalized content type, canonical
filename extension, text cleaner version, and exact bytes passed to the
decoder. PDFs identified by their bytes use the same PDF hints for uploads
and fetched URLs. An unchanged key under the same source skips decoding.
For a new source in an explicitly selected or product-ref-pinned domain,
matching decoder input returns the existing live document, including targets
still processing. If that target fails, a later push can be ingested normally.
Changed decoder input under the same source follows the ordinary versioning
rules. HTML, Markdown and text keep their existing ingest behavior. A binary
URL keeps its own source if its stored source, submitted URL, or redirect
destination matches a product page in the resolved domain.

REST and MCP return `noop: true` and `duplicate_of` for a cross-name match.
The target keeps its date, labels and product refs. If supplied refs differ,
`products_not_applied` lists the missing refs, possibly none. An ignored
clear sets `products_clear_ignored`. In the UI, **Already stored as** opens the existing
document. The CLI adds `duplicate_of=<source> (<id>)` and, when applicable,
`products_not_applied=<comma list>`. The CLI escapes line breaks and control
characters in that output. Use `gkg ingest -force …` or send
`force: true` to bypass deduplication and reprocess the source, including
after a converter or text cleaner upgrade.

Documents stored before this feature acquire a decoder key after a same-source
binary re-push or a force re-ingest. The first legacy re-push converts once.
The concurrency guarantee applies to one server process. Standalone CLI
processes that share a database can race each other.

Presets in `labels/` choose the vocabulary for future extractions:

- `general`: broad default for mixed content.
- `documentation`: integration guides, runbooks, READMEs and design documents.
- `code`: source code, pull requests and diffs.
- `mail`: administrative and marketing mail, including invoices and orders.
- `meeting`: meeting notes and transcripts, with decisions, actions and risks.
- `demo`: demo scripts, recordings and product feedback.
- `news`: people, organizations, places and events in news articles.

Choose one in the UI's Labels field, or send `labels` in a REST submission:

```sh
curl -s -F 'file=@runbook.md' -F 'labels=documentation' localhost:8080/v1/ingest
curl -s -H 'Content-Type: application/json' \
     -d '{"text":"...","labels":"meeting"}' localhost:8080/v1/ingest
```

Custom presets are YAML files under `labels.presets_dir`
(`GKG_LABELS_PRESETS_DIR`). The built-in defaults match `general`.
Mail amounts and dates, and meeting dates, use document-local identity so
unrelated documents do not merge their value entities.

Presets also configure entity-name hygiene with `allowlist:` (exact tokens allowed
at two characters or fewer), `stoplist:` (folded exact matches and regular
expressions), and `code_tokens:` (allow path and code tokens; enabled in `code`
and `documentation`):

```yaml
allowlist: [AI, EU, UK, US, UE, IT]
section_label_keep_types: [location]
stoplist:
  exact: [Descrizione, Informazioni, Indice, Introduzione]
  patterns: ['^Sezione \d+$', '^Section \d+$']
code_tokens: true
```

`section_label_keep_types` lists entity label names whose mentions are exempt
from `heading_lead` during ingest and `gkg repair-labels`. Matching is
case-insensitive. Omit the key (or leave it empty) to use `[location]`; write `[]`
to apply `heading_lead` to all types. The `lead_in` rule still applies to every type.
`gkg preset check` and `gkg eval -replay` reject a name that is not an entity label
of the preset; ingest and `gkg repair-labels` ignore such a name.

Entity labels with `scope: document` are value labels: they skip the no-letter,
short-name, CLI-flag, path and code shape rules, while normalization and newline,
length, markdown-link, heading and stoplist checks still apply.

A custom preset can include an optional top-level `validity:` block with
`rules: catalog-v3` and a lexicon for catalog validity planning. Supply a
nonempty `product_types` map (for example, `{zorbs: zorb}`) and nonempty
`stop_tokens`, `quality_nouns`, `class_nouns`, `evaluative_stems`,
`evaluative_words`, `sensory_stems`, `sensory_words`, and `function_words`
lists. Use lowercase ASCII letters for stems and lowercase ASCII letters or
digits for other tokens. `gkg preset check` validates the block. Omit it to
leave validity rules off. An invalid `validity:` block fails every preset
loader, including those used by ingest, eval, and rejudge planning.

**From an agent**: the MCP `ingest` tool takes `url` or `text`, plus an
optional `source` label, `domain` choice and `force` to re-run an unchanged
document in its domain.

### Link a document to products

A document can name the products it describes, for example a product page or
a catalogue that lists them. Pass product IDs in the `store:suffix` form used
by product imports (at most 50, each at most 1 KiB):

```bash
# JSON
curl -sS -u USER:PASS -H 'Content-Type: application/json' \
  -d '{"url":"https://www.example.com/p/1000","products":["example.com:1000"]}' \
  https://HOST/v1/ingest
# Multipart: repeat the field
curl -sS -u USER:PASS -F file=@catalogue.pdf \
  -F products=example.com:1000 -F products=example.com:1001 https://HOST/v1/ingest
# CLI and MCP
gkg ingest --product example.com:1000 --product example.com:1001 catalogue.pdf
```

The MCP `ingest` tool takes the same `products` list. When a submission
supplies a set that differs from the stored one, every store must be bound to
a domain by a product release, and when all stores share one bound domain the
document is placed in that domain; IDs from several domains leave the domain
to detection. A submission that repeats or inherits the stored set skips both
checks, so its domain comes from detection or the previous version even if a
store has since been unbound or rebound.

Refs can name a product or one of its variants. A ref to a variant resolves
to the owning product when the document is read. A manual that names both
the product and its variants links to that product once.

The refs are kept as a set, so order and repetition across submissions do
not matter:

| Submission | `products` supplied | `products` omitted | Cleared |
| --- | --- | --- | --- |
| New source | Stored | None | None |
| Changed content | Stored | Inherited from the newest done version | Cleared |
| Unchanged content | Same set: no-op. Different set: 409 `refs_changed_use_force` | Kept | 409 `refs_changed_use_force` if refs are stored |
| `force` or a retry of a failed version | Replaced | Kept | Cleared |

Clear the refs with `"products": []` in JSON, `products_clear=true` in a
multipart form, an empty MCP `products` list, or `gkg ingest
--clear-products`. Errors: 400 `invalid_products` (format, count, duplicates)
and `products_unknown_store` (no bound store); 409 `refs_changed_use_force`,
`domain_pin_conflict` (forced refs would move an existing version to another
domain: delete it and ingest again) and `domain_missing` (the bound domain no
longer exists). Refs survive product re-imports and pushes because they
point at the stable product ID.

## 2. Explore the graph

The graph is plain Memgraph — anything that speaks Bolt works. Three easy
options:

- **Built-in Web UI**: open `http://localhost:8080/ui/` (the binary serves
  it — no extra service). Search entities and chunks, open entity cards
  with their evidenced facts, browse documents, submit text or URLs, and
  see a one-hop neighborhood graph of the selected entity. Clicking a
  document row, a chunk hit, or an evidence link opens the **document
  reader**: the document's stored text rendered as markdown (tables, code,
  links) by `GET /v1/documents/{id}/content`. A row's ✕ button deletes the
  document with its chunks, facts, mentions and older versions of the same
  source (`DELETE /v1/documents/{id}?chain=1`) — permanently, after a
  confirm. The UI is otherwise read-only, and asks for the API key once
  when `GKG_API_KEY` is set.
- **gkg REST**: `POST /v1/search` (entity + chunk hits), `GET /v1/entities/{id-or-key}`
  (entity card with evidenced facts), `POST /v1/traverse` (fact-edge walk),
  `POST /v1/cypher` (guarded read-only Cypher).

  Passages with the same text share one search result across REST, MCP, the
  web UI and the agent. Search removes HTML comments and collapses whitespace
  for comparison, preserving case, digits and punctuation. The best ranked
  passage keeps its place. With repeats, search can return fewer hits than
  requested. A hit can list up to 20 other passages in `same_text` and gives
  the candidate count for those copies in `same_text_total`. Open a listed
  passage by ID with `get_chunks` to see its document, pages and products.

  In Memgraph 3.15, `text_search.search` through `POST /v1/cypher` or the MCP
  `cypher` tool rejects unquoted `/.../` terms. Quote slash-containing literals
  such as `"/usr/"`. Move regex queries to `text_search.regex_search` and verify
  their matches after upgrading.
  See the [Memgraph text search docs](https://memgraph.com/docs/querying/text-search).
  Single-term phrase prefixes such as `data.name:"quillon"*` also cause errors.
  Named-field phrase prefix and slop modifiers and large `cardinality`
  aggregations may return different results. See the [Memgraph 3.15 release notes](https://memgraph.com/docs/release-notes).

  By default, entity and traversal reads show typed facts that meet the assert
  floor or that the judge confirmed. Set `include_low_confidence` or check
  **Include low-confidence facts** in the viewer to show all typed facts.
  For judge-confirmed facts only, send
  `?confirmed_only=true` on the entity GET or `"confirmed_only": true` in the
  traverse POST body. This applies at every hop, includes judge-confirmed facts
  at any confidence, and takes precedence over both inclusion flags.
  Otherwise, `include_unverified` adds marked candidates when
  `facts.allow_unverified_reads` is enabled. When the server setting is disabled,
  `unverified_ignored:true` explains the ignored request. When any `hidden`
  count is nonzero, the response reports distinct facts per state from unjudged
  and unclear `FactCandidate` records and `RejectedFact` audits touching the
  viewed entity or traversal start. These counts are independent of read filters
  and exclude typed edges suppressed by `confirmed_only` or the default
  low-confidence filter.
  See [visibility options](docs/quickstart.md).
- **Memgraph Lab**: run `memgraph/lab`, point it at the Bolt endpoint
  (`bolt://localhost:7687`; credentials from your `.env`) and use the Query
  editor with the Graph view. Handy starting queries:

```cypher
// documents → chunks → entities
MATCH p=(d:Document)-[:HAS_CHUNK]->(:Chunk)-[:MENTIONS]->(:Entity) RETURN p LIMIT 150
// extracted facts between entities
MATCH p=(h:Entity)-[r]->(t:Entity) WHERE NOT h.id = t.id RETURN p LIMIT 200
// inventory: what has been ingested
MATCH (d:Document) RETURN d.source, d.status, d.title ORDER BY d.created_at DESC
```

REST, MCP and agent reads include `document_date` (effective date in RFC 3339
UTC) and `document_date_source` on chunk search hits, entity facts, traverse
edges and product mentions. A source of `caller` means the supplied date
describes when the source was written, sent or published. A source of `ingest`
means the date comes from the document version's ingest time, or its creation
time for older records. Entity search hits and evidence with no owning document
omit both fields.

### Filter by document date

`since` and `until` are optional, inclusive bounds on the effective document date.
Use `YYYY-MM-DD` or an RFC 3339 timestamp with an offset. A date-only `since`
starts at midnight UTC, and a date-only `until` includes its entire UTC day.
The UTC year must be 1900 or later. Supply either bound or both.

- REST takes the bounds in the JSON body for `POST /v1/search` and
  `POST /v1/traverse`, and in the query string for `GET /v1/entities/{id}`
  and `GET /v1/documents`. Invalid or inverted bounds return HTTP 400
  (`invalid_request`).
- MCP and the built-in agent tools accept the same arguments on `search`,
  `get_entity`, `traverse` and `list_documents`. Invalid or inverted bounds
  return a tool error.

```sh
curl -s http://localhost:8080/v1/search -H 'Content-Type: application/json' \
  -d '{"query":"catalogue","kind":"chunk","since":"2024-01-01","until":"2024-12-31"}'
```

The window filters chunk hits, fact evidence and its group counts, traverse
edges, and listed documents. Entity hits, co-mentions and hidden counts
ignore it. Evidence without an owning document is excluded from windowed
reads. See [document date limitations](docs/known-limitations.md#document-dates-and-windows).

## 3. Query from an agent (MCP)

`gkg` is an MCP server (stdio and streamable HTTP) exposing
`ingest`, `status`, `search`, `get_entity`, `get_chunks`, `traverse`, `list_documents`,
`cypher`, `get_product`, `find_products`, and `list_features`. It also exposes
`ask` when `GKG_AGENT_ENABLED=true`. See
[docs/agent-setup.md](docs/agent-setup.md) for OpenCode and Claude Desktop
configuration examples.

- **stdio**: run `gkg mcp` with `GKG_MEMGRAPH_URI` (+ credentials) in the
  environment — the agent host starts the process.
- **streamable HTTP**: `POST /mcp` on the `serve` surface; set
  `GKG_API_KEY` to require `Authorization: Bearer <key>`. Through the edge,
  use `https://<host>/mcp` with `Authorization: Basic <base64 of login:password>`.

Prefer `ask` for natural-language questions. Pass `question` and optionally
`domain` to get the Markdown answer as text and `answer` and `steps` in
`structuredContent`. Each call uses the server's LLM budget and the agent
timeout. Request `include_evidence: true` to add evidence within a 32 KiB
budget for `structuredContent`. Clients that previously parsed JSON from
`content[0].text` must read `structuredContent`. Use `content[0].text` for the
projected Markdown. With `GKG_AGENT_ASK_VIEW=true`, MCP `ask` uses the same
agent run as `POST /v1/agent/ask`.
`truncated: true` means evidence was shortened or omitted. An answer that
exhausts the budget is returned in full with no evidence.
Use `search`, `get_entity`, `get_chunks`, and `traverse` for targeted lookups.

`get_chunks` includes `document_title`, `document_date`, and `document_date_source`
when available for each returned center or neighbour with an owning document.
The title is capped at 512 UTF-8 bytes. A chunk carries up to 4 KiB of text.
The 24 KiB response budget may omit chunks, including neighbours, whose IDs are listed in
`meta.omitted_for_budget`.

`get_chunks` accepts `with_products: true` to list products linked to each
chunk's done document and exact product identifier matches on the full stored
text. Document links appear first. They come from explicit refs, exact source
or redirect URLs, and unambiguous page keys. URL and page-key links require
the product store to be bound to the document's domain. Refs and code matches
can span domains. Identifiers shared by multiple products are excluded from
code matching.

`products_total` now counts unique products from both sources, before
`products_limit` (1–50, default 10). Both sources count toward the limit.
Each document contributes up to 50 distinct URL owners across its source and
redirect URLs, ordered by store, product ID, and graph ID. Additional owners
are excluded from the URL count and set `links_partial` to `owners_truncated`
when the inferred links are otherwise available. Other evidence can still
include those products.
Each entry includes `brand` and lists its evidence in `via` in the order
`ref`, `url`, `page`, `code`. `matched` contains up to eight unique code
evidence entries and is empty for document-only products.
`outside_returned_text` means every matching code span extends beyond the
displayed text. `products_omitted_for_budget` counts additional products
trimmed to fit the JSON response. Retry a single chunk with a higher
`products_limit` for more results, or use `gkg products mentions-scan` for the
complete offline code scan of done documents.

The tool reads document metadata and live refs after reading the chunks, then
uses a catalogue snapshot for inferred links and code matching. A code-leg
failure reports `products_error` as `index_too_large`, `index_unavailable`,
or `match_budget`, while available document links are still returned.
On a knowledge-only graph, successful enrichment returns `products: []` and
`products_total: 0` with both status fields omitted. Incomplete document links can
also report `links_partial` as `index_too_large` or `index_unavailable`.
A missing display row removes the affected product's inferred links.
A domain-scoped agent can list cross-domain products
and can open products in its own domain with `get_product`.

Example prompts:

- "Ingest <url> and tell me when it is done."
- "Search for 'Widget Pro' and summarise the top chunks with their sources."
- "Show everything the graph knows about Ada Lovelace, with citations."
- "Traverse from `ada lovelace` two hops and list the evidence."

## 4. Ask the graph (in-UI agent)

With `GKG_AGENT_ENABLED=true` the web UI grows an **Ask the graph** panel
and `POST /v1/agent/ask` answers natural-language questions server-side: an
OpenAI-compatible model plans and runs the graph read tools —
search, entity cards, chunks, traversal, documents, status, guarded Cypher,
`get_product`, `find_products`, and `list_features`. The response carries the
tool results as `evidence`, so every answer is checkable. Answers use
GitHub-flavoured Markdown. The `answer` field gives the source text and
`answer_html` gives server-sanitized HTML, shared with the document reader.
The renderer omits raw HTML and images. Links follow the
reader’s policy. The UI falls back to plain text if `answer_html` is absent.
The browser never sees the provider key.

When `GET /v1/agent/status` reports `answer: true`, the **Mode** selector
offers **Structured answer**. Choose one domain. The panel selects it for you
when exactly one domain has a product store binding. In **Answer**, product
names in the unverified model summary jump to their cards. Use **Only
differences** to find specs that vary across products and open **Sources**
to read cited excerpts. Switch to **Data** to inspect, copy, or download the
response as JSON.
Tick **Use in follow-up** on up to ten cards to send them with the next question.
The panel also sends recent turns. When the server reports `ask_context: true`,
**Answer (text)** and **Structured answer** share those turns and keep your
selections when you switch modes. **New conversation**, changing the domain,
and reloading the page clear the conversation. On older servers, switching
modes also clears it.

Open **Answer settings** in either mode to enter a **System prompt**
(up to 32 KiB of UTF-8) and choose **Append** or **Replace**. Text mode also
limits the prompt to one quarter of the server's context budget. Append adds
the prompt after gkg's answer defaults. Replace uses your prompt in place of
those defaults. gkg keeps its fixed tool, product and citation rules.
The panel sends the prompt on every ask, including after **New conversation**.
A page reload clears the settings.

In structured mode, set **Max products** from 1 to 10 or **Max tool calls** to a
positive integer within the server's limit. Blank limits use server defaults.
Structured questions can be up to 8,000 Unicode code points. The panel sends
`store: false` on every structured turn.

Product searches default to 10 hits and cap the requested limit at 20. The
byte budget can shorten a page or omit hit evidence. Pass the returned cursor
with the same filters and effective limit to continue. The feature list shows
IDs, names, release status and numeric-search support without source-key rows.
Use its case-insensitive `query` over feature IDs and names to narrow a result
marked `truncated`.
The `omitted` count reports how many matching features were dropped. A
product tool returns an error if its required metadata exceeds the budget.

For product questions, the agent is prompted to read the product record and
linked passages, cite both, and say whether they agree. Agent search can return
product hits, and product pages expose `chunk_ids` for reading passages with
`get_chunks`. In mixed search (`kind=auto` or omitted), answer mode lists up to
20 products (the limit if lower, half of it above 40), with room for passages of at
least half the limit beside them. A result can hold more hits than the limit: by
default up to 20 products and 10 passages, if they are found and fit the 32 KiB budget.
Outside answer mode, `GKG_AGENT_SEARCH_PRODUCTS` (`agent.search_products`, default 3,
valid integers 1–20) caps product hits, up to half the result limit. With
`GKG_PRODUCT_TEXT_SEARCH=on`, both agent prompt modes ask for an additional
`kind=product` search with `limit=10` using the shopper's whole description in
their language.

In the agent, `get_product` defaults `with_mentions` to `true` to
retrieve exact identifier matches in passages from done documents. `mentions_limit`
accepts integers from 1 to 20 and defaults to 5. The ask domain filters passage
evidence. Agent `get_chunks` defaults `with_products` to `true` to show products
linked to the document or identified in the chunk. Set either flag to `false`
to skip its enrichment.

To fit the byte budget, `get_product` preserves the first page and first
mention when available. It drops additional mentions and pages before
trimming features. The counts appear in `mentions_omitted_for_budget`,
`pages_omitted_for_budget` and `features_omitted`.
See [Catalogue passages for a product](#catalogue-passages-for-a-product) for
the mention fields and retrieval limits.

Open **Generation settings** before asking a question. Temperature ranges
from 0 to 2. An ask without a temperature uses the deployment setting, which
defaults to 0. Top-p ranges from 0 to 1 and uses the provider
default when blank. Sampling top-k accepts a positive integer when the
operator enables `GKG_AGENT_TOP_K_ENABLED=true` after confirming provider
support. It controls token sampling. The graph search result limit is separate.

`GKG_AGENT_REASONING_EFFORTS` sets the allowed reasoning choices for the
deployment. Without that setting, the `DeepSeek-V4.1-Flash-1017` deployment
name offers **Provider default**, **None**, **High** and **Max**. The default leaves the
choice to the model. Each provider determines which sampling parameters take
effect in a given reasoning mode. The form keeps your choices until reload.

JSON and streaming clients can send the same optional settings, for example
`{"question":"Who owns Zorbo?","generation":{"temperature":0.3,"top_p":0.95,"reasoning_effort":"high"}}`.
They apply to every provider turn for that question. After a completed answer,
**Download Markdown** saves the reader-facing Markdown locally as `gkg-answer.md`.
Text answers cite products, documents, and entities by name. The reader-facing
projection removes recognized internal citation IDs and markers from prose.
Caller-requested formats such as JSON or code are best effort. Use
`POST /v1/agent/responses` for structured output.

Set `GKG_AGENT_ASK_VIEW=true` to use the structured run for HTTP text
answers and both event-stream routes. The first cited passage from each
document adds its source as `[Title]`. Titles are omitted in JSON, in code,
in single-word replies, and when the title is unknown. Tool results follow
the structured run's size limits. A provider that rejects tool calls
produces HTTP 502 for JSON or an `error` event after streaming starts.
Text asks are stateless. When `GET /v1/agent/status` reports `"ask_context": true`,
send the same `context` object to JSON and streaming asks as to
`POST /v1/agent/responses`. For example,
`{"question":"Does it come in blue?","context":{"history":[{"role":"user","text":"I need a desk lamp."}]}}`.
History accepts six earlier user or assistant turns, up to 1,000 characters
each and 4 KiB total. Up to ten product IDs can be supplied with a domain
whose stores match the IDs. History can be supplied without a domain.
`context: null` is equivalent to omission. With the setting off, non-null
context returns HTTP 400 (`invalid_request`). Invalid context fields also
return `invalid_request`. Invalid limits, roles, or product scope return
`invalid_context`. Both errors are JSON responses before SSE starts.

JSON and streaming asks accept optional `instructions` and
`instructions_mode` (`append` by default, or `replace`). The instruction limit
is 32 KiB of UTF-8 or one quarter of the server's context budget, whichever is
smaller. The default 256 KiB budget allows the full 32 KiB. Requests above
the limit return HTTP 400 (`invalid_request`) before SSE starts.

```sh
# in .env: GKG_AGENT_ENABLED=true plus GKG_AGENT_BASE_URL/API_KEY/MODEL
curl -s localhost:8080/v1/agent/ask -H 'Content-Type: application/json' \
     -d '{"question":"What does the graph know about Ada Lovelace?"}'
# → {"answer":"...","answer_html":"<p>...</p>\n","evidence":[{"tool":"search","label":"Searching the catalogue: Ada Lovelace","arguments":{...},"result":{...}}],"steps":2}
```

**Streaming** extends the same answer with live progress. Send
`Accept: text/event-stream` to `POST /v1/agent/ask`. JSON is the default
and wins equal Accept weights. If neither format is acceptable, the server
returns HTTP 406. The former `POST /v1/agent/ask/stream` and
`POST /v1/agent/answer` routes were removed in favor of negotiated Ask and Responses.
After preflight, the server flushes an opening SSE comment and then a
`status` event with `{"label":"Working"}`. It sends `tool` events
when a read-only call is about to run. On success a single `delta`
carries the complete reader-facing answer immediately before the authoritative
`done` event with the same `{"answer","answer_html","evidence","steps"}` payload
(`error` events are classified). The stream disables proxy buffering
(`X-Accel-Buffering: no`) and sends a `: ping` heartbeat every ~15s. With GCP auth, the stream obtains its first
token before sending SSE headers. Token acquisition failure at that point returns
JSON with HTTP 502. Once streaming starts, authentication failures arrive as
`error` events. JSON asks return HTTP 502 for authentication failures. Both
surfaces report `auth_permanent` or `auth_transient` in the `error` field.
Each `tool` event carries `name`, raw `arguments`, and a human-readable
`label` such as `Searching the catalogue: Ada Lovelace`. Budget-refused calls
use `Skipped (limit reached)`. The UI shows the label during the ask and in
the final evidence, where **Raw data** expands the arguments and result.

```sh
curl -N -s localhost:8080/v1/agent/ask -H 'Content-Type: application/json' \
     -H 'Accept: text/event-stream' \
     -d '{"question":"What does the graph know about Ada Lovelace?"}'
```

`GET /v1/agent/status` reports the capability as
`{"enabled":true,"answer":false,"stream":true,"generation":{"top_k":false,"reasoning_efforts":["none","high","max"]},"vocabulary":{"state":"off","domains":[]}}`.
An empty `reasoning_efforts` list disables that control.
With `GKG_AGENT_STREAM=false`, SSE requests still receive the same SSE events
and the panel requests JSON. After a failed stream, submit the question again
if you want to retry.
The agent detects providers that cannot stream. With default generation settings
it remembers the fallback to non-streamed answers for the process lifetime.
An ask with explicit generation settings negotiates its own fallback for that ask.

Each ask is independent (no chat memory) and bounded:
`GKG_AGENT_MAX_STEPS` model turns that request tools (default 6, hard cap
30) and `GKG_AGENT_TIMEOUT_S` (default 60). Each turn can execute up to
`GKG_AGENT_MAX_CALLS_PER_STEP` calls (`agent.max_calls_per_step`, default 16,
valid integers 1–32), including the JSON plan fallback. Up to
`GKG_AGENT_PARALLEL_TOOLS` calls run concurrently per turn
(`agent.parallel_tools`, default 4, valid integers 1–16). Results are applied
in request order. Set the limit to 1 for serial execution.
Model-facing tool results are capped at 32 KiB each. With caller instructions,
the instruction bytes count toward the context budget and results are clipped
to fit the remaining bytes. For asks without instructions, parallel tool
admission checks the cumulative transcript against
`GKG_AGENT_CONTEXT_BUDGET_KB` (default 256 KiB) once per model turn, before
the turn's calls start: one turn can add up to
`GKG_AGENT_MAX_CALLS_PER_STEP` × 32 KiB (default 16 × 32 KiB = 512 KiB) past
the budget. Serial execution (`GKG_AGENT_PARALLEL_TOOLS=1`) checks again
before each call, so only the final result can cross it. Reaching either the
step or context budget triggers one final turn
without tools, using the gathered results within the same timeout. If that
turn fails or is empty, the response carries a bounded notice and the full
evidence. `steps` counts tool turns only. The question, tool arguments, and
other transcript messages are outside the context byte budget.

The edge derives `EDGE_ASK_TIMEOUT_S` from the agent timeout plus 30 seconds
when unset (90 by default). An explicit value below the agent timeout plus
15 seconds prevents edge startup. For a 300-second agent timeout, leaving
the edge timeout unset produces 330 seconds for both JSON and streamed asks.

Set `EDGE_MAINTENANCE_MODE=1` and recreate the edge service to pause writes
during maintenance. Both edge listeners return HTTP `503` with
`{"error":"maintenance"}` for `POST`, `PUT`, `PATCH`, and `DELETE` other than
`/healthz`. This also pauses POST-based search and asks from the UI while
pages and GET requests remain available. Set the flag to `0` (the default)
and recreate the edge to restore write access.

While the agent is disabled the endpoint
answers `501` and the panel stays hidden. Answers are LLM-generated — the
`evidence` array is the source of truth
([known limits](docs/known-limitations.md)).

### Structured answers

Enable `GKG_AGENT_ENABLED=true` and `GKG_AGENT_ANSWER_ENABLED=true` to use
`POST /v1/agent/responses`. The structured answer flag defaults to false.
`GET /v1/agent/status` reports `answer: true` when both flags are on.
The endpoint returns `501` when either flag is off.

```sh
curl -s http://localhost:8080/v1/agent/responses -H 'Content-Type: application/json' \
     -d '{"input":"Which lamp is lighter?","domain":"catalog","store":false,"include":["all"],"max_products":2,"context":{"product_ids":["shop.example:1031","shop.example:1032"]}}'
```

Provide nonblank `input` of up to 8,000 Unicode code points and an existing
`domain` slug. The body limit is 1 MiB. Optional `generation` settings follow
the same rules as for Ask.
Optional `max_products` accepts an integer from 1 to 10. An invalid value
returns HTTP 400 with `invalid_request`. The effective product limit is the
smaller of `max_products` and `GKG_AGENT_ANSWER_MAX_PRODUCTS`
(`agent.answer_max_products`, default 10, valid integers 1–10). Omit
`max_products` to use the server limit.
For follow-ups, send up to 10 store-prefixed IDs in `context.product_ids`
and up to six `user` or `assistant` turns in `context.history`. Each history
turn has `role` and `text`. A product ID may use up to 1 KiB and its store
must be bound to the domain. History text can use up to 1,000 characters
per turn and 4 KiB total. The caller must provide history from the same
domain. Each request reads its own evidence.

The response uses contract `gkg-answer/2`. Treat `output_text` as unverified
model text. `products` contains cards for products the answer cites, including
matches and products the shopper asked about. Fit is unverified. When the
question describes a need rather than naming or pointing to a product, the
agent is prompted to open every hit that may fit, up to the effective product
limit, requesting at most GKG_AGENT_MAX_CALLS_PER_STEP tool calls per turn and
continuing on later turns until it has opened them. It is prompted
to cite each opened product that fits, subject to the shopper's requested
count. The tool budgets can end retrieval earlier.

An answer for which the model opened no product record shows no cards. A record
that the final prompt had to drop for its token budget does not count. Its text
can still name products from a search list, for example to say that none of them
is what the shopper asked for. Products in `context.product_ids` and products
known from the stored conversation keep their cards. When the model opened at
least one record, any other cited product it did not open has a card only if the
text names it, which takes more than half of the different words of its title. The
card limit and the event rules below still apply. Turns answered through a trade term have a
stricter check of their own.
A reply can therefore still include cards even when `output_text` says nothing
meets the request. Read `output_text` for the verdict.

`alternatives` contains cards for products the model marks with
`[[!alt: product_id]]`. The answer prompt omits this marker, so the list is
normally empty. Both lists use the same card shape with released feature
evidence. Each list keeps its first-citation order and the lists share the
effective product limit, with `products` taking priority. A product cited
in both roles appears in `products` only.

For courses and events, `search` hits and `get_product` records in tool evidence
include an `event` field when the date read succeeds. The last word of the
subcategory determines whether a product is a course or event. An empty
subcategory falls back to the category.
The server compares dates in the title and schedule texts with the UTC request
date. A schedule text key has an underscore-separated segment equal to `date`,
`dates`, `datetime`, `day`, `days`, `start`, `end`, `starts`, `ends`, `schedule`,
`scheduled`, `rescheduled`, `postponed`, `session`, `sessions`, `meeting`, `time`,
or `when`. A segment that names another kind of date excludes the key: birth,
revision, update, publication, issue, creation, registration, deadline, launch,
release, expiry, production, delivery, shipping or availability. A key such as
`rescheduled_from` or `postponed_from` is excluded too: it names a day the event
was moved away from.

Today counts as ahead, and dates more than 10 years earlier are ignored.
The `status` sentence says whether the event is over, still to come, partly
over, or has no readable date. The `dates` array lists up to eight of the latest
distinct dates in ascending order, each with its source key and a `past`
boolean. When a numeric date can be read as either past or ahead, the array
uses the original date text and omits `past`. If no date is known to be ahead
and such a date exists, the status reads `As of <day> it is unclear whether
this event is over: one of its dates can be read in two ways.`

Both card lists omit events that are over before applying the shared product
limit. Events with unclear or missing schedule dates remain eligible. If the
date read for cards fails or times out, the answer keeps ordinary cards,
omits event cards, and includes `event_dates_unavailable` in `warnings`.

The shared structured agent adds the event instructions and UTC date after a
tool round returns an `event` field, or from the first answer turn when the
evidence ledger or products on screen reference a course or event. Once
added, the instructions apply through the final turn.

For an event that is over or has no date, `get_product` also reports
`editions_still_to_come`: up to five same-store events with similar titles and
a date ahead, ordered by the first such date. The list is shortened when the
record and its texts would not fit the result budget otherwise. Each entry has a
graph `id`, `title` of up to 200 characters, and `date`. An empty array means the
lookup found none. If the lookup fails or no entry fits, the field is omitted.

`passages` contains up to 10 cited excerpts in first-citation order and can
link to cards in either list. Linked cards expose the corresponding
`passage_ids`. Comparison rows show features shared by at least two cards
in `products`. `comparison` is null when `products` has fewer than two
cards. `as_of` reports the active feature release and domain store watermarks
at product card hydration.

Structured answers group cited parts of a split file under one entry in
`sources`. Each part's page-range link opens that part, and each card shows
the ranges it cites. Name file sources like `acme-catalogue-p001-008` or
`acme-catalogue-p001-008.pdf`. The final name segment must end in lowercase
`-pSTART-END` before an optional extension of one to five ASCII letters or
digits. Use three to six decimal digits per bound and pages from 1 to 100000
in ascending order, with equal bounds allowed. Sources containing `?` or
`#` are excluded. The document's domain, source prefix, base name and
extension must all match to group the parts.

Each card's `texts` array (in either list) contains record attribute texts copied from the
fitted tool results the model received from `get_product`, product `search`
hits, and query-mode `find_products`. The `features` field carries audited
feature evidence. The text entries are distinct by `tool`, `key`, and `text`,
in first-seen order. Duplicates keep the first entry's flags.
`text_truncated` describes the stored text and
`excerpt_cut` describes the returned excerpt. `excerpt_cut` is omitted when
false. `checked` reports whether the store and source key were in the release
active when the originating tool returned the text.
`texts_omitted` counts the distinct model-visible entries for this
product beyond the 24-entry card limit.

The [OpenAPI specification](docs/openapi.yaml) describes all response fields.

Check `status` and `warnings` before presenting the answer. A truncated
reply returns HTTP 200 with `status: "incomplete"` and usable prose.
A run that produces no answer can return HTTP 200 with `status: "failed"`
and an empty `output_text`. A reply with only hydrated alternatives can
have `status: "completed"`.
`dropped` counts citations absent from the tool results or missing from
scoped graph reads. Resolved cards and passages omitted by the caps contribute
to neither count. Unknown citation tokens still count in `dropped.not_returned`.
Graph read failures return `502 hydration_error`. The agent timeout covers validation reads, model
turns and graph reads. An expired deadline returns `504 agent_timeout`.

### Agent Responses

`POST /v1/agent/responses` requires `GKG_AGENT_ENABLED=true` and
`GKG_AGENT_ANSWER_ENABLED=true`. Use the same bearer or edge Basic login as
for structured answers. The backend returns `X-Gkg-Ask-Id` on its replies.
The edge forwards the authenticated login and attests it with
`GKG_EDGE_ASSERTION_KEY`. Set the same secret on the edge and gkg, separate
from `GKG_API_KEY`. `make-box-env.sh` generates and preserves it per box.
The key is required on the edge when conversation state is enabled. A request
with `X-Gkg-Caller` and an absent or invalid assertion gets
`403 {"error":"caller_unattested"}` when it would store, continue, fetch, or
delete a conversation. Such callers can still use stateless POST with
`store: false` and no `previous_response_id`. Direct requests without
`X-Gkg-Caller` use the `direct` principal, which is distinct from an attested
login named `direct`.

The simulated `not_stored` fixture uses this request.

```json
{"input":"Find lamps","domain":"catalog","store":false,"user":"visitor-1"}
```

```json
{
  "contract": "gkg-answer/2",
  "id": "ask_000000000000000000000000",
  "object": "agent.response",
  "created_at": 1765382400,
  "status": "completed",
  "domain": "catalog",
  "conversation_id": "conv_000000000000000000000000",
  "output_text": "Try a lamp.",
  "products": [],
  "warnings": [],
  "stored": false
}
```

`input` is a nonblank string of up to 8,000 Unicode code points. `domain` is a required
existing slug. `context` accepts up to 10 store-prefixed `product_ids` and up
to six `history` turns with `role` (`user` or `assistant`) and `text` (up to
1,000 characters per turn and 4 KiB total). The context is reference data.
`user` is an optional caller-scoped deletion key of 1–128 characters from
`A-Z a-z 0-9 . _ : -`. `generation` accepts the settings from agent status.
`max_products` is 1–10 and can lower the combined product and alternative cap.
`max_tool_calls` can lower the total executed-tool cap
(`GKG_AGENT_MAX_TOOL_CALLS`, default 64). The per-turn cap still applies.

The Responses prompt adds reference rules when caller context or stored
conversation data is present and caller-instruction rules when `instructions`
is nonempty.

`instructions` takes up to 32 KiB of UTF-8. With `instructions_mode: "append"`
(the default), gkg adds caller instructions after its prose defaults. With
`"replace"`, the caller instructions take the place of those defaults, which
are the language of the shopper's question and GitHub-flavoured Markdown
without raw HTML. In either mode, callers can set the language, tone, prose
length and format, supply a domain persona and add business rules such as
omitting prices.

Fixed read-only, scope, tool, evidence and marker rules take precedence in both
modes. The agent searches and opens candidate products when the tool budget
allows and covers the shopper's questions from the evidence within the caller's
disclosure rules. For general recommendations, it selects every fitting product
it opened up to the effective `max_products` unless the shopper asks for a
specific count or the caller's format limits the count. A format with a fixed
product count can reduce the number of cards. In named comparisons, the agent
reports when the budget prevented a product lookup and leaves that product
unmarked. The model places each product marker immediately after the product
name in prose or in a value. The API removes markers from `output_text` and
returns cards for eligible marked products. When a marker in prose matches
nothing, a readable name inside it stays and internal tokens go. A requested
length limit applies only to the prose. The budget-final turn uses the evidence
gathered so far and has no tools.

`products` always contains an array of slim cards with `product_id` and
`title`. When caller-supplied `context.product_ids` resolve to a returned
owner, its card also has `requested_product_ids` in input order with duplicates
removed. Model lookups contribute provenance in `tool_calls`. `warnings`
is always an array. `status` is `completed`, `incomplete` (truncated), or
`failed` (no answer or failed budget-final turn). `output_text` may be empty.
The response ID matches `X-Gkg-Ask-Id` and `created_at` is Unix seconds.

Use `"include":["products.details","passages"]` to select extra fields.
Selected fields with v1 equivalents use the same format as the structured
answer route, including empty arrays and explicit nulls.

| Include | Adds |
| --- | --- |
| `products.details` | `id`, `store`, `domain`, `brand`, `category`, `subcategory`, `product_type`, `link`, `commerce` to each product |
| `products.features` | `features`, `features_omitted` to each product |
| `products.texts` | `texts`, `texts_omitted` to each product |
| `products.passage_ids` | `passage_ids` to each product |
| `alternatives` | Full v1 alternative cards |
| `comparison`, `passages`, `sources` | The corresponding comparison, cited passages, or sources |
| `as_of`, `dropped`, `trace`, `complete` | The corresponding watermarks, dropped counts, trace, or boolean |
| `usage` | `input_tokens`, `output_tokens`, `total_tokens`, `steps` (tool-requesting turns), `tool_calls` (executed), `estimated` |
| `tool_calls` | Executed tools with their arguments and model-facing results, in order |
| `all` | Every include |

With `GKG_AGENT_STATE=off` (default), `store` defaults to `false`.
`store: true` returns `400 store_unavailable` and any `previous_response_id`
returns `400 invalid_request`. Send any needed history as `context.history`.

`GKG_AGENT_STATE=sqlite` stores conversations across restarts. The default
database is `/var/lib/gkg/agent-state/agent.db` (`GKG_AGENT_STATE_PATH`, or
`agent.state_path` in YAML). Use a local filesystem with a writable directory.
Compose mounts the `gkg-agent-state` volume there. Keep that volume across
container replacements.

`GKG_AGENT_STATE_MAX_MB` (default 2048 MiB) triggers eviction of the least
recently used conversations by combined database and WAL size. The threshold
can be exceeded between commits and maintenance. The server checkpoints the
WAL and reclaims free pages. Reads that pin the WAL may delay reclamation.
`GKG_AGENT_STATE_MIN_FREE_MB` (default 1024 MiB) stops admission of new
responses when free disk space drops below that threshold. A response that
cannot be saved due to disk limits returns `stored: false` and a `not_stored`
warning. The metric `gkg_agent_state_physical_bytes` reports database plus WAL
size.

`GKG_AGENT_STATE=memory` stores up to 4,096 live responses and 64 MiB of
decoded records and rendered payloads. Its responses are lost on restart.
A create that exceeds either limit returns `stored: false` and `not_stored`.
Both stateful modes cap the replay cache at 1,024 entries and
`GKG_AGENT_STATE_HOT_MB` MiB (default 64). Idle conversations expire after
`GKG_AGENT_STATE_RETENTION` (Go duration, default `720h`, or 30 days).
A successful GET or continuation, including an unstored continuation, renews
the idle period when the store can update it. Expiry is checked on access
and swept hourly.

In both stateful modes, `store` defaults to `true`. The `stored` field appears only
when false. Pass `previous_response_id` with the same domain to continue a
stored response. Send only the history delta in `context.history`. Multiple
creates with the same parent make separate branches in the same
`conversation_id`. The first turn selects the optional `user` key, which
continuations inherit. A supplied key on a continuation must match.

Responses estimates input tokens before each model call from the rendered
request, including tool definitions and results. The estimate starts at three
bytes per token. For requests of at least 8 KiB, it keeps a per-model median
of up to 16 reported samples, each limited to 3–4.5 bytes per token. The input
ceiling is `GKG_AGENT_COMPACT_TOKENS` (default 256,000).
Set `GKG_AGENT_CONTEXT_WINDOW_TOKENS` to the endpoint's context window when
known. The input ceiling then also accounts for 1,024 tokens of headroom and
`GKG_AGENT_MAX_TOKENS` (8,000 tokens when unset). Responses sends the reserved
output limit on answer and final turns. A window of 0 uses the compaction
ceiling alone. The YAML keys are `agent.compact_tokens` and
`agent.context_window_tokens`.

A small input ceiling leaves less room for retrieval. In the catalogue test
with replace instructions, the first request (prompt, catalogue rows and tool
definitions) is 17,288 bytes, or about 5,763 tokens at the cold estimate. After
opening one product, the request is 18,024 bytes, or about 6,008 tokens.

If a model turn would exceed the ceiling, the agent stops tool execution and
tries a final answer with the conversation and the tool rounds that fit.
When replay prevents even the tools-less final request from fitting, or exceeds
the SQLite replay read budget, the agent summarizes it in up to eight
oldest-first windows. Compaction leaves about 30% of the request deadline for
the answer. The summary uses up to 8,000 output tokens and carries scoped
evidence and the latest ordered cards. A saved continuation stores the
checkpoint on its new branch. Summarizer tokens count toward `usage`, and
agent logs identify each compaction window. A continuation returns
`502 compaction_failed` if replay is needed and the compacted final request
still cannot fit or compaction cannot finish within its limits. A compacted
continuation whose final answer fails or is empty returns `502 agent_error`
and stores nothing (no new record, no checkpoint), so the caller can retry
from the same `previous_response_id`; an uncompacted turn with no answer keeps
returning `200` with `status: failed`.

- `GET /v1/agent/responses/{id}` returns the stored snapshot. Repeat
  `include` in the query, for example `?include=products.details&include=passages`.
  The same includes yield the same body as the create even after graph changes.
- `DELETE /v1/agent/responses/{id}` deletes every branch of the conversation.
  The original caller can repeat the deletion while its marker is retained.
- `DELETE /v1/agent/responses?user=<key>` deletes that caller's conversations
  across domains and prevents earlier in-flight creates for the key from
  saving. Both deletions confirm success with `204`.

ID lookups return `404 response_not_found` for missing, expired or out-of-scope
responses. GET and continuation recheck the stored domain scope. Deletion by
ID stays available to the original caller after a domain or scope change.
A create that encounters a deletion fence returns `409 conversation_deleted`.
Response deletion markers and fences for user deletions that remove a
stored conversation last 30 days. A user deletion with no stored match
fences earlier creates for the same caller and user key for
`GKG_AGENT_TIMEOUT_S` plus five seconds for hydration and commit.
Creates that start after the fence proceed normally. Text already emitted
under `GKG_AGENT_LOG` follows log rotation independently of response storage.

Unknown fields, query parameters, or invalid limits return
`400 invalid_request`, invalid context returns `400 invalid_context`, and
unknown include names return `400 invalid_include`. Other errors follow the
structured answer route (`401`, `413`, `501`, `502`, `504`).

#### Conversation backups and restore

Run `gkg agent-state backup --out /path/to/backup.db` to export the configured
SQLite database. The command creates a private file and refuses to overwrite
an existing path. Keep exports only as long as needed.

Stop gkg before replacing a live database with a backup. Keep old database
sidecars with the old database so they cannot be replayed into the restore.
Before serving traffic again, re-apply known deletions to the restored
database at `GKG_AGENT_STATE_PATH`.

- `gkg agent-state purge --conversation <conversation_id>` removes one
  conversation, including all of its responses.
- `gkg agent-state purge --user <key>` removes that user key across every
  caller and domain. Use the conversation ID for a caller-specific deletion.

Disk snapshots and exports can retain conversations deleted after capture.
See [the deployment runbook](docs/deploy-aws.md#conversation-state-backup-and-restore).

### Check a staged vocabulary

Run this read-only check before approving a vocabulary file for deployment.
It uses the configured graph and catalogue search for a domain with exactly one
bound store.

```bash
gkg vocabulary check --file /path/to/staged-vocabulary.json --domain DOMAIN
gkg vocabulary check --file /path/to/staged-vocabulary.json --domain DOMAIN \
  --replacement-document DOCUMENT_ID --replacement-document ANOTHER_ID
```

The report prints the SHA-256 of the exact staged bytes, the startup preparation
status and any disabled terms, and each reading's passage excerpts, record
verification results, and catalogue hits with their eligibility results. Approve
the reported digest for deployment only after the check succeeds. If you edit the
file, check the new bytes before approving them.

For each stale or missing passage, the check lists candidate chunks from ready
documents with the same source identity in the requested domain. If the original
document was hard-deleted or the source changed, supply one or more
`--replacement-document` IDs to use those ready documents instead. Each
candidate includes its chunk ID, an excerpt of up to 600 characters, and the
SHA-256 of its full stored text. Update the staged references after reviewing the
candidates, then rerun the check. Replace any passage marked `size=too_large`
before approving the digest. The command exits nonzero if a passage exceeds the
runtime size limit, a term is disabled, an explicit replacement is unavailable
in the domain, or a read fails.

The cost line reports query-embedding calls and zero chat calls. USD is not
estimated because the repository has no published query-embedding rate.

### Judge and agent provider configuration

`judge.auth` and `agent.auth` select authentication independently. The default
`static` sends the role's configured API key as a bearer credential when a key
is present. On Compute Engine, `gcp` obtains OAuth access tokens for the VM's
default service account from the metadata server. Give the service account
Vertex access in the configured project. The GCP credential type is
`metadata` in this release.

Both GCP roles use the approved `gcp.route` tuple. For each role using it, clear
its API key and set its base URL to
`https://<host>/v1/projects/<project>/locations/<location>/endpoints/openapi`.
A trailing slash is accepted. Configuration is checked after YAML and
environment overrides, and the GCP clients reject redirects. See the
[Vertex configuration example](docs/quickstart.md#vertex-ai-on-compute-engine).

| YAML settings | Environment overrides | Behavior |
| --- | --- | --- |
| `judge.auth`, `agent.auth` | `GKG_JUDGE_AUTH`, `GKG_AGENT_AUTH` | `static` or `gcp` |
| `gcp.credentials` | `GKG_GCP_CREDENTIALS` | `metadata` |
| `gcp.route.host`, `project`, `location` | `GKG_GCP_ROUTE_HOST`, `GKG_GCP_ROUTE_PROJECT`, `GKG_GCP_ROUTE_LOCATION` | Approved HTTPS route tuple |
| `judge.temperature`, `agent.temperature` | `GKG_JUDGE_TEMPERATURE`, `GKG_AGENT_TEMPERATURE` | Default 0. An explicit ask temperature takes precedence over the agent deployment setting. |
| `judge.max_tokens`, `agent.max_tokens` | `GKG_JUDGE_MAX_TOKENS`, `GKG_AGENT_MAX_TOKENS` | Omitted by default. The agent limit applies to each provider turn. |
| `judge.reasoning_effort` | `GKG_JUDGE_REASONING_EFFORT` | Omitted by default. |
| `agent.reasoning_efforts` | `GKG_AGENT_REASONING_EFFORTS` | YAML list or comma-separated env value. An explicitly empty list disables the capability. |
| `agent.ask_view` | `GKG_AGENT_ASK_VIEW` | Uses the structured run for HTTP text answers. Defaults to `false`. |
| `agent.search_products` | `GKG_AGENT_SEARCH_PRODUCTS` | Caps product hits in mixed search outside answer mode. Defaults to 3, with valid integers 1–20 and at most half the result limit. |

The judge uses `json_object` as its response format. Judge v1 requests use a
separate cache identity for GCP auth or non-default generation settings. The
identity includes the base URL without its query and the generation settings.
Restoring static auth and default settings restores the original v1 cache keys.
V3 rejudge and validity planning require static judge auth and retain their
frozen generation settings.

Online ingest leaves a fact unjudged when verification fails. With GCP judge
auth, `judge_failures_total` labels Vertex HTTP 401/403 and missing service
accounts as `auth_permanent`, metadata timeouts, server failures and malformed
tokens as `auth_transient`, and other judge failures as `provider`.

## 5. API reference and third-party access

**Interactive reference.** `GET /docs/` serves Swagger UI over
[docs/openapi.yaml](docs/openapi.yaml), bundled in the binary (no CDN, no
external requests). Through the edge, open `https://<host>/docs/` with the
usual login: "Try it out" reuses that browser login, so leave the Authorize
dialog empty. Against gkg directly with `GKG_API_KEY` set, use Authorize →
`bearerAuth`. Routes tagged `operator` (guarded Cypher, rebuild, metrics,
readiness) are loopback-only; the edge answers 404 for them.

**One login per caller.** Give every caller (a colleague, a script, another
team's agent) its own edge login, so one can be revoked without touching the
others. Every login currently has the same rights: read, ask, ingest and
delete. There are no read-only logins yet.

```sh
make passwd LOGIN=commerce-agent GENERATE=1   # prints the new password once
make up                                        # copies the password file into the edge
```

On the EC2 box, add `EDGE_HTPASSWD=deploy/aws/box.htpasswd` and follow
[docs/deploy-aws.md](docs/deploy-aws.md) (`make box-secrets`, then deploy).
To revoke a login, delete its line from the password file and repeat the
same steps.

**REST from a server.** Send the login as HTTP Basic; the edge swaps it for
gkg's internal key, which callers never see:

```sh
curl -s -u "commerce-agent:$GKG_PASSWORD" https://<host>/v1/agent/ask \
     -H 'Content-Type: application/json' \
     -d '{"question":"What does the graph know about Ada Lovelace?"}'
curl -s -u "commerce-agent:$GKG_PASSWORD" https://<host>/v1/search \
     -H 'Content-Type: application/json' -d '{"query":"Ada Lovelace","limit":5}'
```

Server-side callers (scripts, cURL, an agent's backend) send no browser
`Origin`, so the edge's cross-site guard does not affect them. A web page
served from another domain cannot call gkg from the browser: the edge sends
no CORS headers and rejects cross-site `POST` and `DELETE`.

**MCP from an agent.** The same login works on `https://<host>/mcp`
(streamable HTTP). [docs/agent-setup.md](docs/agent-setup.md) has client
configurations and a Python example for an agent that calls gkg as a tool.

## 6. Evaluate extraction quality

```sh
gkg eval --golden eval/golden/sample.jsonl --provider mock      # offline smoke
gkg eval --golden eval/golden/sample.jsonl --provider mock --labels general
gkg eval --golden eval/golden/sample.jsonl --provider openai    # real provider
gkg eval --golden eval/golden/sample.jsonl --provider openai \
  --sweep 'entity=0.2:0.8:0.1 relation=0.1:0.6:0.1' --out report
```

The harness prints lenient entity/relation F1, judge-scored precision and
reference-fact coverage; `--out` writes a Markdown + JSON report.
`--labels <preset>` loads `<preset>.yaml` from `labels.presets_dir` (default:
`labels/`). Without `--labels`, evaluation uses the built-in labels. Unknown
or invalid presets fail before extraction. An optional label `text` supplies
natural-language wording to the sidecar; extracted types keep the label `name`.
Each new preset has a synthetic golden set at `eval/golden/<preset>.jsonl`;
`general` uses `eval/golden/sample.jsonl`. For example:

```sh
gkg eval --provider mock --labels mail --golden eval/golden/mail.jsonl --out mail-report
```

The JSON report records `preset` (empty for built-in defaults), plus each
label's `name`, `text` and `threshold`. Mock runs check the harness; their
scores do not measure extraction quality.

If a sidecar relation endpoint matches several returned entities and the model
cannot identify one, the sidecar reports an `ambiguous_relation` diagnostic
with candidate entity indexes for both endpoints. Ingest binds the relation
when each endpoint has one candidate or all of its candidates share the same
span, text and document scope. It selects the highest-scoring candidate on
each side, breaking ties by lowest index. Matching relation candidates keep
the highest score. Other ambiguous relations stay withheld. Golden evaluation
and threshold sweeps apply the same binding before scoring. Ingest counts
both outcomes in `gkg_ambiguous_relations_total` with `outcome="bound"` or
`outcome="withheld"`.

The documentation, code, mail, meeting and demo thresholds are tuned on their
golden sets against the GLiNER sidecar: the highest values on the best F1
plateau of a sweep (`general` and `news` keep the starting values; the
`general` sample set does not discriminate between thresholds). To reproduce or
re-tune a preset after editing it or its golden set:

```sh
gkg eval --provider sidecar --labels documentation \
  --golden eval/golden/documentation.jsonl \
  --sweep 'entity=0.2:0.7:0.05 relation=0.1:0.5:0.05' --out documentation-sweep
```

### Sample external text documents

```sh
gkg eval-sample -from documents.jsonl -domain zorvax -out sample.jsonl
gkg eval -replay sample.jsonl -predictions predictions.jsonl -labels general
```

Supply at least one JSON object, one per line, with nonempty `id`, `text`,
`product_id` and `kind`. You can also supply `source` and `title`. Document IDs
must be unique and have no leading or trailing whitespace. Text must contain
non-whitespace content. The command applies ingest's inline text loading, title
and source resolution, and configured chunk size and overlap. It carries
`product_id` and `kind` as document metadata.
Unknown fields and blank lines are errors. Invalid rows report their line
number and exit 2 without creating the sample.

The sample header records `origin: "from-file"`, `duplicate_links: "none"`,
the input file's SHA-256 and the domain. Replay always extracts file samples
locally, chunk by chunk. The command creates a new file with mode 0600 and
refuses to overwrite an existing file. File sampling needs no Memgraph connection.
`-docs` and `-seed` are for graph sampling. Replay still requires the
configured Memgraph schema and sidecar.

### Sample stored chunks and replay extraction

```sh
gkg eval-sample -domain zorvax -out sample.jsonl -docs 30 -seed 42
gkg eval -replay sample.jsonl -predictions predictions.jsonl -labels general
```

`eval-sample` opens the configured Memgraph for reads and exports done
documents in the requested domain with their titles, sources and verbatim
stored chunks. The document's `labels` field records the preset name used
at ingest. An empty string means built-in labels. Omit `-docs` or use `-docs 0`
to export the whole domain.
Sampling uses the document IDs and seed, which defaults to 0. A chunk's
`duplicate_of` and `dup_doc_id` identify the effective root and its owning
document, even when the root is outside the sample. Both fields are empty
when ingest would extract the chunk itself. A root in another document is
eligible for borrowing only if that document is `done` and in the same
domain. The export flags cyclic chains with `duplicate_root` set to `cycle`
and treats those chunks as roots for extraction. Standard output contains
document and chunk counts.

Replay verifies the sample's header, counts and digest and reads the
configured Memgraph's extraction schema marker without changing the graph.
Replay requires the binary's current extraction schema and exits 1 for an
older or newer schema before contacting the sidecar at
`extractor.sidecar.url`. Replay uses the selected preset or the built-in labels
and policy when `-labels` is omitted.
`-golden`, `-sweep`, `-out` and an explicit provider other than `sidecar`
are usage errors (exit 2).

Predictions include the input and preset hashes, effective hygiene and
confidence floors, ingest's `write_mode` (`hygiene`, `domains` and
`facts_as_candidates`), the sidecar's health-reported model when available,
the extractor version string and the gkg version. `sidecar_image` records
the configured `extractor.sidecar.image` (`GKG_EXTRACTOR_SIDECAR_IMAGE`).
`sidecar_image_digest` records the SHA-256 digest from a pinned image
reference or a bare `sha256:` digest. When the digest is unavailable,
replay records `unknown` and warns on standard error.
The header's `label_mismatches` lists documents whose stored `labels` differ
from the selected preset. Each chunk has one result row with the document's stored
`labels` and a `label_mismatch` flag. Older samples without stored labels
show `null` for `labels`.

Replay checks sidecar health once for a nonempty sample. Pinned replays check
sidecar health even for an empty sample. Replay batches each document's
nonduplicate chunks (every chunk with `-no-borrow`) in sequence order as
ingest does. Each batch must return exactly one result for every requested chunk ID.
Missing, duplicate or unrequested IDs fail the batch, which is retried one
chunk at a time. Predictions for chunks with zero extracted relations are
`empty`. Each relation occurrence
has the original endpoint text and chunk-relative byte offsets, cleaned names
and entity keys, endpoint types, relation, model label text, confidence,
evidence, document title and disposition. `stored_winner` marks the occurrence
selected by ingest's per-chunk storage rules before judging. With
`facts.require_confirmation=true`, the winner would be stored as a candidate.
Golden eval and `eval -replay` omit sticky rejections because their fixtures
and exported samples contain no rejection audits.
With normal borrowing, duplicates borrow occurrences from their root in the
sample, with `source_chunk_id` identifying the chunk the evidence and offsets
come from. Their winner flags are false. A duplicate whose root is outside the
sample is `empty` after a successful health check and has `duplicate_root` set
to `outside_sample`; exclude those rows from the fidelity comparison. With
`-no-borrow`, every duplicate (including one whose root is outside the sample)
is extracted locally: its rows carry their own occurrences and winner flags,
no `source_chunk_id`, and `duplicate_root` stays informational. A cyclic
chain is flagged as `cycle`: `eval-sample` exports it without
`duplicate_of`, and replay extracts it as ingest does, so its occurrences
stay comparable. With normal borrowing, the `empty` count includes `outside_sample` rows; with
`-no-borrow` those rows are extracted locally and counted by their own status. The replay
summary on standard output and the JSONL trailer count the flagged rows in
`duplicate_roots_outside_sample` and `duplicate_root_cycles`.
A kept relation below the assert floor is marked `low_confidence`.
If any chunk still fails after retry, or the sidecar fails its health check,
unpinned replay preserves the completed predictions with per-chunk error rows
and exits 1.

Both JSONL commands create new files with mode 0600. Each trailer's SHA-256
covers all preceding lines, including the header and line endings. The replay
header's input SHA-256 covers the entire sample file, including its trailer.
Named presets are hashed as file bytes. Built-in labels are hashed as
serialized defaults and the effective hygiene policy is recorded separately.

#### Export pinned judge inputs

```sh
gkg eval -replay sample.jsonl -predictions predictions.jsonl -labels general \
  -judge-inputs judge-inputs.jsonl -pins pins.json
```

Split a graph sample by its stored `labels` and replay one preset per file.
`-judge-inputs` requires `-pins`. You can also use `-pins` with predictions alone.
Pinned replay uses the pinned write mode and confidence floors. It checks the
graph schema, stoplist and selected preset. The pin binds the configured
sidecar model label. When the configured image includes a digest, replay checks
it against the pin. The predictions header records the model reported by
`/healthz` as `sidecar_model`, along with the pinned `source`,
`backup_tar_sha256` and `sidecar_image_digest`. A health check error or a missing
reported model exits 2 before writing any replay artifact.

The pins object requires `source`, `backup_tar_sha256`, `schema_version`,
`write_mode` (`hygiene`, `domains`, `facts_as_candidates`), `store_floor`,
`assert_floor`, `stoplist_sha256`, `sidecar` (`model`, `digest`), and an array
of one or more `presets` (each with `name` and `sha256`). `source` and
`sidecar.model` must be non-empty. SHA-256 fields take 64 lowercase hexadecimal
characters. `sidecar.digest` takes an empty string or `sha256:` followed by
those 64 characters. The floors must satisfy
`0 <= store_floor <= assert_floor <= 1`. Use the SHA-256 of the empty byte
stream when there is no stoplist overlay. For built-in labels, use an empty
preset name and the built-in hash from the predictions header.

The judge inputs file contains one JSONL row per stored winner of a
nonduplicate chunk. Each row has `doc_id`, `chunk_id`, `head_key`, `rel`,
`tail_key`, `confidence`, `judge_input_b64` and `input_hash`. The hash is the
lowercase SHA-256 of the decoded v1 judge user message. Pinned replay publishes
private output files after the run succeeds. Exit codes are 0 for success,
1 for runtime errors such as extraction failure, and 2 for usage errors,
pin refusal, or a recorded preset mismatch. A failed run leaves no new outputs.

#### Validated mentions for scoring

```sh
gkg eval -replay sample.jsonl -predictions predictions.jsonl -labels general \
  -mentions mentions.jsonl -no-borrow
```

`-mentions` and `-no-borrow` require `-replay`. Use a distinct path for
each file. Unpinned replay reserves both outputs with mode 0600 before contacting
the sidecar. An existing output is a usage error (exit 2). A fatal replay
error removes both outputs. Per-chunk errors leave both files available
with error rows and exit 1.

`-no-borrow` sends every chunk, including duplicates, to the sidecar and
computes each chunk's winners locally. Prediction occurrences then omit
`source_chunk_id`. The `duplicate_root` field still records root issues.
With normal borrowing, the mentions file has a chunk row for every sample
chunk. A chunk that borrows from a sampled root has status `borrowed` and
records the root ID in `source_chunk_id`. It has no `entity`, `relation`,
or `ambiguous_relation` rows. If its root failed, the chunk has status
`error`. Only `borrowed` chunk rows include `source_chunk_id`.

The file uses the following JSONL rows.

- `header` records `format: "gkg-mentions/v1"`, `no_borrow`, and
  `offsets: "utf8_bytes_chunk"`. The shared 32-character hexadecimal
  `attempt_id` links this file to its predictions. The header also records
  `input_sha256`, `preset`, `preset_sha256`, `hygiene`, `write_mode`,
  `store_floor`, `assert_floor`, `sidecar_model` when available,
  `sidecar_image`, `sidecar_image_digest`, `extractor_version`, and `gkg_version`.
- `chunk` rows follow sample file order and include `chunk_id`, `doc_id`,
  any raw JSON `product_id` and `kind`, `status` (`ok`, `empty`, `borrowed`,
  or `error`), `error`, and counts for `entities`, `relations`, and
  `ambiguous_relations`. A chunk without borrowed evidence or an error
  is `empty` when all three counts are zero.
- `entity` rows follow each chunk row in validated index order. They carry
  `chunk_id`, `index`, `label`, `text`, `start`, `end`, `score` and
  `hygiene`. A `kept` outcome includes `name`, `aliases`, and `key`.
  A `dropped` outcome includes its `rule`.
- `relation` rows follow entities in candidate index order. They include
  `chunk_id`, `index`, `label`, `score`, `head` and `tail` (each with
  `index`, `start`, `end`, and `label`), `disposition` (`kept`,
  `floor:store_floor`, or `hygiene:<rule>`), `low_confidence`, and
  `stored_winner`. The `score` is the raw provider score, and `disposition`
  and `stored_winner` come from the assessed occurrence, which uses the
  strongest matching bound score when binding raises the candidate's score.
- `ambiguous_relation` rows follow relations and have `type` set to
  `"ambiguous_relation"`. They carry `chunk_id`, `index`, `label`, `score`,
  `head_candidates`, and `tail_candidates`. The `index` is the diagnostic's
  zero-based position in the full diagnostics list. The candidate lists
  use the same validated endpoint fields as relation rows.
- `trailer` carries `sha256` and `counts` with `chunks_requested`,
  `chunks_ok`, `chunks_empty`, `chunks_borrowed`, `chunks_error`, `entities`,
  `relations`, `ambiguous_relations`, and `complete`. The file is complete
  when `chunks_error` is zero and `chunks_ok + chunks_empty + chunks_borrowed`
  equals `chunks_requested`. For scoring, use complete mentions files and
  check the attempt ID against each corresponding predictions file.

The header's `labels_sha256` is the lowercase hexadecimal SHA-256 of the
exact bytes of the `labels` JSON value as emitted in the mentions header line.
Verify it by hashing that substring directly and skipping re-serialization.

For reference, Go's `encoding/json.Marshal` encodes
the object with `entities` then `relations`, arrays in preset order
(empty arrays are `[]`), and keys in the order `name`, `text`,
`threshold`, then `scope` for entities. The `text` field is the model
label text, falling back to `name`. The `scope` field is present even when
empty. This encoding uses Go's default number and string encoding,
including escaping `&`, `<`, `>`, U+2028, and U+2029.

### Inspect eval settings

```sh
gkg eval-settings
```

This command reads local configuration and prints one JSON object without
opening Memgraph or calling a provider. Load it with the arm's production
environment, including its production judge mode. `projection` contains the
judge and agent request settings and prompt hashes, plus GCP, embedder and read
limits. The judge model and base URL use the same defaults and URL
normalization as the judge client. `hash` is the lowercase SHA-256 of the
projection's compact JSON with sorted keys and HTML escaping disabled.
`asserted` records the loaded production values for judge mode and sampling,
fact visibility, ingest floors and whether the agent is enabled. Eval commands
run without judge workers, so `overrides.judge.mode` is always `off`.
The rest of `overrides` records the configured graph URI and server settings.
The separate `engine` object shows `digest`, `build`, `prompts_sha256`,
`tools_sha256` and `provider_model`. The provider model is `unknown` here
because this command makes no provider request. The build is the revision
supplied when compiling the binary, with the binary's Go VCS revision as a
fallback. If neither is available, the build is `unknown`. The hash covers
only `projection`. The server API key and endpoint
credentials use literal `<set>` or `<unset>` markers. The agent block records
`search_products` (the mixed-search cap outside answer mode) and the SHA-256 of
the effective system prompt, which includes the described-product rule when
`GKG_PRODUCT_TEXT_SEARCH=on`. Hashes captured with an earlier release therefore
differ even at default settings; recapture baselines with the release used for
the comparison.

Exit codes are 0 for success, 1 for a configuration or output error, and 2
for incorrect usage. `gkg eval-settings -h` prints usage to stdout and exits 0.

### Validate a preset

```sh
gkg preset check labels/general.yaml
gkg preset check labels/general.yaml -stoplist /path/to/stop-words.txt
```

The check and replay use the same strict schema for extraction labels and name
hygiene. Pass `-stoplist FILE` to apply the same stoplist overlay as ingest's
`ingest.stoplist_file`. The check and replay reject unknown keys, ambiguous
sidecar aliases, relation names that sanitize to the same type, and invalid
hygiene values. Thresholds must be finite and in (0, 1], with up to 30 entity
and 15 relation labels and at most 60 characters in each label sent to the
model. Ingest continues to accept unknown keys and logs a warning for each.

### Judge backfill and audit

`judge.store_inputs` defaults to `false`. Enable it on deployments with
`GKG_JUDGE_STORE_INPUTS=true` so an older binary can ignore the setting after
a rollback. It works with the four judge modes below and is incompatible with
`facts.require_confirmation`.

| `judge.mode` | Online verification | `store_inputs: false` | `store_inputs: true` |
| --- | --- | --- | --- |
| `off` | None | No typed-edge backfill | Stores requests for all new typed edges |
| `low-confidence` | Facts below `judge.verify_floor` | No typed-edge backfill | Keeps requests for skipped edges and failed judgments |
| `sample` | Deterministic sample at `judge.sample_pct` | No typed-edge backfill | Keeps requests for skipped edges and failed judgments |
| `all` | All facts | No typed-edge backfill | Keeps requests for failed judgments |

Only typed edges written with input storage enabled are backfillable. An
explicit admin rebuild re-extracts chunks and replaces their facts and rejection
audits. The backfill selects edges with an empty verdict and a stored request
on a `done` document. Confirmation and unclear verdicts remove the stored
request from the edge. Refutation removes the edge and writes a rejection audit.

Online judging and both backfill modes record `judge_model` on confirmed and
unclear typed edges, unclear candidates, and rejection audits from refuted
verdicts. Promoted candidates carry the model on the resulting edge. Cache hits
use the cached verdict's model. Historical verdicts with unknown provenance
lack `judge_model`. When the sealed rejudge run recorded a model,
`repair-validity -apply` writes it on stamped, demoted, and rewritten edges and
on rejection audits; otherwise an existing `judge_model` is left as it was.

Run the typed-edge backfill inside the running service container so it uses the
same judge model and cache as ingest.

```sh
docker compose --env-file .env -f deploy/docker-compose.yml exec -T gkg gkg judge backfill --edges --budget-calls 120
```

`--limit` caps the number of edges selected. `--domain` filters their documents
and requires extraction schema v4. The judge URL must be a valid HTTP(S) URL.
An empty API key is allowed for endpoints without authentication. Each provider
attempt, including retries, counts toward the budget. Cache hits use no
attempts. A rerun can apply a previously obtained verdict without another call
when its cache write succeeded and the same request and model are still in the
cache. Provider-wide failures stop the run with `stopped_provider=true` and
leave the edge pending. The command exits `2` on `auth_permanent` and `3` on
other provider stops, including `auth_transient`. Provider stops include HTTP
401, 403, 404, 405, 415, 429, and 5xx, and network errors and timeouts. Row-specific failures such as HTTP 400,
an undecodable response, or an unknown verdict leave the edge pending for a
later run and allow this run to continue.

Edge backfill and rejudge exclude each other. `--force` can take over a
`judge-backfill` lease. A live `repair-validity` or `judge-rejudge` lease still
blocks edge backfill. These exclusive lease acquisitions and renewals, also in
`gkg judge rejudge` and `repair-validity -apply` runs that never use edge
backfill, increment a counter on one `(:GkgMeta {id:'judge_lease_fence'})` node
to serialize them. Its `seq` is not a version and may be ignored. Treat edge
backfill as a graph writer during a quiescent validity repair. Stop the timer,
let the active backfill finish, and verify no backfill process or live lease
remains before `repair-validity -classify`.
Keep it disabled through the post-apply decision. Pending opted-in edges remain
in the rejudge and validity catalogs (`judge IN ['confirmed','']`). Rejudge
before-images include `judge_input` in the saved edge properties. After the
window, validity-deferred edges with stored requests are eligible for backfill.

Judge pending fact candidates with the configured judge provider:

```sh
gkg judge backfill --limit 100 --budget-calls 120
gkg judge backfill --domain quillon --budget-calls 120
```

Candidates are processed by id; only `judge=''` counts as unjudged, including
candidates left on a `done` document after interrupted verification. An unclear
verdict stays a candidate. `--limit 0` (the default) means no candidate limit.
`--budget-calls` is required and must be greater than zero; missing, zero or
negative budgets exit 2 with usage. The budget counts provider attempts,
including retries; cache hits use no calls.
Rerunning recovers verdicts whose cache write succeeded before application,
for the same request and model.
Provider-wide failures leave the affected candidate pending. Candidate backfill
exits `2` on `auth_permanent`, `3` on other provider stops including
`auth_transient`, and `1` on other run errors. Per-candidate errors are logged
and counted as `failed`, and judging continues. An unchanged candidate
whose endpoint disappeared is deleted and counted as `orphaned`. The
`vanished` count includes candidates whose identity or input changed during
judging and candidates removed because a sticky rejection blocked promotion.
A lease lasts 120 seconds and renews every 30 seconds. `--force` takes over a
live lease; it does not select already judged candidates. Cache misses call the
configured provider and can incur charges.

Sample confirmed typed facts by domain for manual labelling, then score the JSONL offline:

```sh
gkg judge audit --sample 200 --seed 1 --out audit.jsonl
# Set each row's label to ok, wrong, noise or skip.
gkg judge audit --score audit.jsonl
```

Each row includes its identity, domain, head, relation, tail and evidence sentence.
The population contains only typed edges with `judge='confirmed'`; deployments
without confirmation yield an empty or partial population. The snapshot reads
edge identities first, then loads evidence only for sampled rows.
The sample uses proportional domain allocation with largest remainders and is
repeatable for the same snapshot and seed. Scoring reports `ok/(ok+wrong+noise)`
and a Wilson 95% interval; skipped and unlabelled rows do not enter the denominator.
If no rows are scored, the command prints `no scored rows` and exits 2.
Audit files contain graph-derived text; store them with the source data.

### Run the G1-T2 paired judge eval

Run the same frozen JSONL once per arm. Use a separate verdict file for each
arm and the existing provider ledger. This command is eval-only and spends
money through the ledger. It calls the configured v1 judge directly.

```sh
gkg judge eval run --in frozen.jsonl --out verdicts-DS.jsonl \
  --arm DS --manifest "$MANIFEST_SHA" --ledger ledger-DS.jsonl \
  --ledger-genesis "$LEDGER_GENESIS_SHA" --run-id judge-DS --allotment 2.5
```

- `--arm DS|GM` selects a judge configured with static auth or GCP auth,
  respectively. The configured model must match the ledger header.
- `--family J|S` defaults to `J` for judge runs. Use `S` for smoke, probe or
  warm-up runs.
- `--manifest` identifies the frozen set. Resume with the same manifest, arm
  and model to skip items already final in `--out`. Resume drops a final
  line missing its newline, reports the discarded byte count to stderr and
  retries that item. A malformed line that ends in a newline exits 2.
- `--run-id` and `--allotment` select the run's budget in USD.

The eval kit's `run.sh init-ledger` writes one header JSON line per provider
ledger. This example uses illustrative prices and an output ceiling.

```json
{"ledger":"gkg-g1t2","provider":"DS","model":"model-id","cap_usd":20,"price_in_per_mtok":1,"price_out_per_mtok":2,"output_ceiling_tokens":8192,"ceiling_source":"provider documentation","created":"2026-11-22T00:00:00Z"}
```

`provider` is `DS` or `GM`, and `created` is an RFC 3339 UTC timestamp.
Pass the lowercase hex SHA-256 of line 1, including its terminating `\n`,
as `--ledger-genesis`.

Each verdict's `attempts`, `statuses`, `usage` and `calls` cover the invocation
that writes it, and the ledger remains the authoritative record of spend across
invocations.

Invalid items have `error_class` set to `invalid_verdict` or a provider error
class such as `provider_error_4xx`. The command prints the item ID and redacted
error to stderr. Provider stops also print a diagnostic and leave the item
without a final verdict row.

Exit codes are `0` when all items are final, `2` for permanent errors or
refused inputs, flags or ledger files, `3` for a provider stop, and `4` for
a ledger budget stop. An item stopped by the ledger has no verdict row.

### Evaluate judge v2

Run each labelled set separately, using one output directory per set. For the
corrected gkg evaluation file, relabel the six markup-only `noise` rows as
`ok` and record that correction with the audited labels. This gives 175 ok and
25 wrong or noise rows for gkg. Use the bc holdout separately (149 ok and 51
wrong or noise). Run the evaluation before applying `repair-labels`, while the
labelled edges still exist.

```sh
mkdir -p eval-gkg
gkg judge rejudge -plan -ids labelled.jsonl -out eval-gkg/manifest.jsonl
gkg judge rejudge -judge -manifest eval-gkg/manifest.jsonl \
  -budget-attempts 240 -out eval-gkg/verdicts.jsonl
```

Planning makes zero provider calls. It selects typed edges with a confirmed or
empty judge status. `-domain` scopes the selection. Use `-ids` to restrict it to
the audit file, or `-limit N` to cap an unlabelled plan. Planning fails when any
requested id is missing or unverifiable. Reconciliation accepts either the
entity name or the chunk surface for each endpoint and checks the relation
and head sentence. Planning lists and excludes mismatches, and fails if zero
rows remain. Blank and `skip` labels are excluded from scoring.
Inspect the cache-adjusted call estimate and per-relation table-header counts
before approving spend. The plan refuses to overwrite a manifest.

Use the same non-empty manifest and verdict file to resume. The verdict log is
read before the cache. Each verdict must carry the matching frozen request key.
The sibling `attempts.json` ledger stores the cumulative cap and debits
attempts before calls, including retries.
The summary shows the stored cap and this invocation's effective budget.
Set `-raise-cap` explicitly when authorizing a larger cap. Keep all three private
files together for the run. The judge stops on cache errors, preserving a paid
verdict in the verdict log if the cache write fails.

When every manifest row has a verdict and the judge finishes without error,
it atomically records `completed: true` and `verdicts_sha256` in `attempts.json`.
Budget stops and runs that return a cache error leave the ledger unsealed.
A sealed resume verifies the SHA-256 of the exact verdict file bytes and reports
the saved results with `sealed=true` in the summary, without calling the provider
or changing the run files. Other invocations report `sealed=false`. A digest
mismatch fails the resume before any spend.

Each preset has its own profile fingerprint, based on its full relation
definitions, the model, the prompt and the request schema. The same frozen
request keeps its fingerprint and cache key when other presets are added to a
manifest. Regenerate mixed-preset manifests created with a shared fingerprint.
Each manifest row also records the prompt profile version (currently 3). The
judge rejects rows planned with another version, so plan again after an
upgrade that changes the prompt.
The judge prints one `preset=… fingerprint=…` line per preset, with `preset=""`
for the built-in definitions. For labelled runs these lines precede the gate.
At least 95% of the scored audit rows must reconcile, every planned row must
have a verdict, at least 98% of ok rows must be confirmed, and at least 95%
of confirmed rows must be ok. If
reconciliation is below 95%, the judge reports the failed gate before spending
any attempts. The table includes the Wilson 95% interval, distinct facts and
domain splits. It shows reconciled and judged totals separately and lists lost
ok and kept bad ids with reasons. Apply is not part of this command yet.

| Exit code | Meaning |
| --- | --- |
| `0` | Success. |
| `1` | Operational error such as an invalid manifest, graph failure, or a plan with zero rows when `-ids` is absent. |
| `2` | Invalid arguments or audit input, including an invalid label, an empty or duplicate ID, a requested ID with no eligible or verifiable edge, or a `-ids` selection that leaves zero rows to plan. GCP judge auth for v3 rejudge and permanent authentication stops also map to this code. |
| `3` | The labelled gate failed or the run stopped on another provider-wide failure. |
| `4` | The run ended before all planned rows had verdicts and had no scored gate. This includes runs whose labels are all `skip` or blank. |

### Catalog validity repair planning

Use a preset with a `validity:` block. The default preset is `catalog`.
Classification and planning read Memgraph. Finalization works offline. The
two `judge rejudge -judge` invocations are separate budgeted runs.

```sh
mkdir -p bulk-run rewrite-run
gkg repair-validity -classify -out inventory
gkg judge rejudge -plan -ids inventory/planned-ids.txt -out bulk-run/manifest.jsonl
gkg judge rejudge -judge -manifest bulk-run/manifest.jsonl \
  -budget-attempts "$BULK_BUDGET" -out bulk-run/verdicts.jsonl
gkg repair-validity -plan -manifest bulk-run/manifest.jsonl \
  -verdicts bulk-run/verdicts.jsonl -out draft
gkg judge rejudge -judge -manifest draft/rewrites.jsonl \
  -budget-attempts "$REWRITE_BUDGET" -out rewrite-run/verdicts.jsonl
gkg repair-validity -finalize -plan draft -rewrite-verdicts rewrite-run/verdicts.jsonl
```

Pass the same `-preset NAME` to classify and plan when selecting another
preset. `planned-ids.txt` contains ID-only JSONL for the rejudge selection.
Ambiguous logical keys and unverifiable edges are recorded in the inventory.
A missing document is attributed to the chunk's recorded owner when available.
Orphans with no attributable owner are reported for any selected preset.
Planning rescans the inventory and checks the planned IDs, prior judges and
frozen requests against the sealed bulk run. Each verdict file needs its
completed sibling `attempts.json`.

For a draft with zero candidates, skip the rewrite run and use
`gkg repair-validity -finalize -plan draft -no-rewrites`. Read the projected
counts in `plan.json` and the final counts and digest in `final-plan.json`.
`affected.jsonl` lists sources with missing or ambiguous targets and sources
involved in collisions. Each row includes the source `doc_id` and `chunk_id`
and each destination's projected state.
`affected-summary.json` counts sources without a confirmed destination.
Add `-defer-unconfirmed` to either finalize command to mark affected sources
without a projected confirmed destination as `deferred`. The final plan records
the deferral mode, and the affected reports show which sources were deferred
and how many in each group.
With `-defer-unconfirmed`, the `destination_states` and
`has_confirmed_destination` fields in `affected.jsonl` show the projection
before deferral, including how a deferred occupant would appear with the flag omitted.
Artifacts have mode `0600`. Use separate inventory, run and draft directories.
An existing output file or an input mismatch exits `2` before publishing any
outputs. Success exits `0` and operational errors exit `1`.

The inventory, draft and final digests are SHA-256 over the following ordered
tuples. Each component is prefixed with its byte length as an unsigned 64-bit
big-endian integer. Use lowercase hex text for digest components and exact file
bytes for JSONL components, including their final newlines.

- Inventory uses the preset name (the contents of `preset.txt` without the
  final newline), `inventory.jsonl` and `planned-ids.txt`.
- Draft uses the SHA-256 of `source-manifest.jsonl`, the SHA-256 of
  `source-verdicts.jsonl`, `inputs.jsonl`, `rewrites.jsonl`, the rules ID in
  `plan.json` and the SHA-256 of `lexicon.json`. The first input row carries the
  inventory digest.
- Final uses the draft digest, the SHA-256 of `rewrite-verdicts.jsonl` (or the
  literal text `no-rewrites`) and `final.jsonl`.

### Apply an approved catalog validity plan

After the gate and owner approval, stop serve and every other graph writer.
Take and verify a pre-apply snapshot with `make box-snapshot` using the procedure in
[the deployment guide](docs/deploy-aws.md). Keep writers stopped through the
projected-count check, spot check and post-apply audit.

```sh
gkg repair-validity -apply -plan draft -approved-digest "$APPROVED_DIGEST" \
  -quiescent -report validity-lineage.jsonl
```

Apply requires a finalized directory, the approved digest, the sealed preset
rules and lexicon, and a graph with no live judge lease or previous validity run.
Every Document must have a terminal status. A missing status blocks apply.
Apply checks the live inventory and collision inputs before taking the lease
and rebuilds the evidence and requests in each row's transaction. Preflight also
requires rebuilt request bytes for every planned source and judged rewrite
candidate to match the sealed bulk and rewrites manifests. Ambiguous and
unverifiable rows are counted and left untouched.
Apply leaves deferred edges and their properties untouched and records
`deferred` in the lineage report.

Choose a fresh `-report` path. Apply checks that the path is absent during
preflight and creates the `0600` JSONL file after acquiring the lease, before
applying any rows. The report records each source's disposition and reason,
followed by projected and actual outcomes and typed-edge visibility counts.
A stopped or completed apply consumes the report path. Use a new path when
rerunning after a restore.

Restore the pre-apply Memgraph data-directory snapshot to preserve internal
edge IDs, which the sealed occupant `edge_id` values depend on. A logical
dump and import changes those IDs and requires re-planning from `-classify`.

| Exit code | Meaning |
| --- | --- |
| `0` | Apply completed and projected totals equal actual totals. |
| `1` | Operational error, for example failure while writing the report. Check the graph and report before resuming writers. |
| `2` | Usage or precondition failure. The graph and report path are unchanged. |
| `4` | Apply stopped and wrote a stop report. Earlier rows remain committed. A new marker after preflight stops the first row with `validity_run appeared after preflight`. Keep writers stopped and restore the pre-apply snapshot before starting a new apply. |

### Graph quality report

```sh
gkg quality --json
gkg quality --domain acme --seed domains.json
gkg quality --json --seed - < domains.json
gkg quality --hygiene-sample 50 --sample-seed 1 --out hygiene-sample.json
gkg quality --domain acme --duplicates-out duplicates.jsonl
```

`quality` reads done documents and their derived data in batches of 5,000,
without Bootstrap, graph writes, or provider calls. JSON uses `metrics: 3`;
undefined metrics are `null` (`n/a` in text). Candidate counts are `null`
before extraction schema v4. `--seed` uses the longest matching prefix of the
full document source, overriding its stored domain when matched. A domain
filter applies to documents before metrics are computed.

All populations below are selected done documents and their derived data.
Typed facts are stored entity-to-entity edges with valid document and chunk
provenance; a triple is a distinct directed (head, relation, tail).
Duplicate groups normalize names with NFKD, remove company suffixes using the
hygiene rule, then lowercase and keep letters and digits.
Groups form within domains and, for document-scoped keys, within documents.

`--duplicates-out` creates a new private JSONL file (mode `0600`) and refuses
an existing path. It works independently of the hygiene sample. `--seed`
assigns effective document domains by source prefix, and `--domain` selects
done documents by their effective domain. Global entity keys supported by
those documents are grouped by the domain in the stored `@<domain>:` key
prefix and by name fold. Each group of at least two keys produces one row.
Keys without a valid domain prefix use an empty row domain.

Tier `A` requires a shared valid key domain, one shared non-empty entity type,
at least four letters in the fold, and matching symbol counts (`+ # @ / &`)
and digit runs after NFKD normalization. Names with a dotted version number
such as `1.10`, `v` or `V` immediately followed by a digit, or letters
followed by digits with optional spacing (such as `X100`, `X 100`, or
`Area 51`) fail the version or model guard. Tier `other` records the first
failing guard in `reason`. An absent or mismatched key domain is
`key_domain_mismatch`.

`suggested_canonical` is the key with the most stored mention edges, with ties
going to the smallest key. Each member includes its supporting document count
among selected documents, its stored mentions, confirmed and other typed
edges, candidates and rejected facts, and up to two evidence sentences from
selected documents, capped at 200 bytes each. Edge counts cover all stored
incident data for each member. A link between two members contributes to both
counts. The stdout summary gives tier counts and the maximum and nearest-rank
p95 rewire sizes. With `--json`, the single-line report carries the same tier
counts and sizes in `duplicate_census` (`groups` and `members`, each `{A,
other}`, plus `max_group_size` and `p95_group_size`). Both sizes summarize
per-group rewire volume, calculated as the sum of mentions, typed edges,
candidates and rejected facts.

| Report key | Definition and denominator |
| --- | --- |
| `metrics` | Metric definition version, currently 3 (3 judges hygiene noise with each document's own label preset, so `noise_rule_share` and hygiene samples are not comparable with version 2; 2 shares the hygiene company-suffix rule, so version 1 reports are not comparable on duplicate groups); no denominator. |
| `documents` | Selected done documents; count. |
| `chunks` | Distinct chunks of selected documents; count. |
| `entities` | Entities mentioned in selected chunks or incident to selected typed facts; count. |
| `mentions` | Distinct entity–chunk pairs in selected chunks; count. |
| `isolated_share` | Entities with no incident typed fact / `entities`. |
| `singleton_share` | Entities mentioned in exactly one distinct chunk / `entities`. |
| `single_document_share` | Entities supported by mentions or typed facts in exactly one selected document / `entities`. |
| `mention_gini` | Gini of distinct chunk counts per entity, including zeros: sum of absolute pairwise differences / (2 × `entities` × `mentions`). |
| `top1pct_mention_share` | Mentions of the top ceil(1% × `entities`) entities / `mentions`. |
| `cross_domain_entities` | Count of entities supported in multiple resolved domains; divide by `entities` for a share. Null under `--domain` or when no selected document has a resolved domain; unresolved documents are excluded from this metric. |
| `domain_coverage` | Selected documents with a resolved stored or seed domain / `documents`; null when there are no documents. |
| `fact_components` | Undirected connected components among endpoints of typed facts, including self-loops; count. |
| `giant_share_of_fact_nodes` | Entities in the largest fact component / distinct typed-fact endpoints. |
| `giant_share_of_entities` | Entities in the largest fact component / `entities`. |
| `facts` | Object containing the following stored fact counts; no denominator. |
| `facts.typed` | Stored typed fact edges, including repeated triples; count. |
| `facts.candidates_unjudged` | FactCandidate nodes with no judge verdict in selected documents; count, null before v4. |
| `facts.candidates_unclear` | FactCandidate nodes with judge verdict `unclear` in selected documents; count, null before v4. |
| `facts.rejected` | RejectedFact nodes in selected documents; count. |
| `low_confidence_share` | Typed edges whose stored `low_confidence` flag is true / `facts.typed`, independent of numeric confidence. |
| `confidence_lt_0_4_share` | Typed edges whose numeric confidence is strictly below 0.4 (missing confidence treated as 0) / `facts.typed`. |
| `support` | Object describing support per distinct triple; no denominator. |
| `support.triples` | Distinct directed (head, relation, tail) triples; count. |
| `support.one_chunk_share` | Triples supported by exactly one distinct chunk / `support.triples`. |
| `support.multi_document_share` | Triples supported by at least two distinct documents / `support.triples`. |
| `relation_types` | Distinct relation types among typed facts; count. |
| `relation_entropy_bits` | Shannon entropy −Σ p log₂ p in bits, with p = stored edges of a type / `facts.typed`. |
| `max_entropy_bits` | log₂(`relation_types`), the maximum relation entropy; null with no types. |
| `multi_type_pairs` | Unordered entity pairs {head, tail} with more than one relation type over distinct triples; count, including self-pairs. |
| `inverse_pairs` | Distinct triples (h,r,t) with a reverse (t,r,h), counted once with h < t; count. |
| `self_loops` | Distinct triples (h,r,h); count, regardless of repeated supporting edges. |
| `duplicate_groups` | Folded-name groups containing at least two distinct entities within their domain/document scope; count. |
| `duplicate_entities` | Distinct entities belonging to any duplicate group, counted once across groups; count. |
| `cross_type_groups` | Duplicate groups containing more than one entity type; count. |
| `noise_rule_share` | Entities whose name every supporting document's hygiene preset drops / `entities`. |
| `co_mention` | Object describing unordered entity pairs sharing a chunk; no denominator. |
| `co_mention.nodes` | Entities incident to at least one co-mention pair; count. |
| `co_mention.edges` | Distinct unordered co-mention pairs, weighted by distinct shared chunks; count. |
| `co_mention.weight1_share` | Co-mention pairs sharing exactly one distinct chunk / `co_mention.edges`. |
| `co_mention.giant_share` | Nodes in the largest undirected co-mention component / `co_mention.nodes`. |
| `hygiene_policy` | Text identifying the hygiene policy used for noise and samples; no denominator. |
| `fold` | Advisory fold rebuild record, or `null` if there is no record. The entire object is graph-wide, even with `--domain`. |
| `fold.version` | Fold key algorithm version stored in the rebuild record. |
| `fold.exceptions_digest` | Digest identifying the stored exception list. |
| `fold.exceptions_count` | Number of stored exception keys. |
| `fold.scope_count` | Number of distinct key scopes with fold hints in the last completed rebuild, including the bare-key scope when present. |
| `fold.status` | `running`, `complete`, or `unknown` for older records without a status. |
| `fold.rebuilt_at` | UTC completion timestamp, or an empty string when no timestamp is recorded. |
| `fold.rows_written` | Number of entity rows changed by the completed rebuild. Zero when no count is recorded. |
| `fold.rows_skipped` | Number of entity rows skipped by the completed rebuild for a missing or empty key or ID. Zero when no count is recorded. |
| `fold.rows_stale` | Number of rows maintained by the rebuild whose stored hints differ from the expected hints. Present with `--fold-check` when the stored and current fold versions match. |
| `fold.matching` | `off (scopes missing; run gkg fold rebuild)` when the record has no lookup scopes. With `--fold-check`, a different stored fold version reports `off (version mismatch)`. Omitted otherwise. |

Co-mention pairs are uncapped; memory grows with Σ(entities per chunk)².

Noise and hygiene samples use each selected done document's label preset plus the
configured `ingest.stoplist_file` overlay, passing each entity's `type` as its
label. An empty preset name uses the built-in policy. If a selected document's
preset fails to load, `quality` exits with an error. A run that selects no
documents loads no presets. An entity counts as noise when every preset of its
supporting documents within the selection rejects it.
For a dropped name, the sample reports the rule from the first supporting preset
in sorted name order.

Sampling is deterministic for the seed and writes up to N dropped and N renamed
names with their original name, normalized name, and rule (`normalize` for
renamed names). The sample file records available counts and uses mode 0600.
Names go only to `--out`. Stdout contains aggregates.

## 7. Operations

- Health: `GET /healthz`, `GET /readyz`; metrics: `GET /metrics`
  (auth-exempt).
- `gkg_request_duration_seconds{surface,op,outcome}` measures mounted
  `/v1/*` handlers and registered MCP and agent tools. For `rest`, `op`
  is the mounted route pattern and timing starts when the request reaches
  the handler after authentication. The HTTP status determines `outcome`,
  with `ok` below 400, `client_error` for 4xx, and `error` for 5xx.
  Streaming handlers record on return. For `mcp` and `agent_tool`, `op` is
  the registered tool name and the same outcomes indicate success, invalid
  arguments, and tool failure.
- `gkg_store_write_lock_wait_seconds` measures the time to acquire the
  store's write lock before a serialized transaction.
- `limits.read_timeout_ms` (`GKG_LIMITS_READ_TIMEOUT_MS`) sets the time budget
  for each REST read and MCP or agent read tool, except `cypher` and `ask`.
  The default is 15000 ms and applies when the value is zero or negative. Cypher uses
  `limits.cypher_timeout_ms` (`GKG_LIMITS_CYPHER_TIMEOUT_MS`, default 10000 ms).
  MCP `ask` uses `GKG_AGENT_TIMEOUT_S`, with the normal tool budgets inside the loop.
  A standalone search caps its question embedding at 500 ms and half of the
  remaining read budget. The agent shares one bounded question embedding
  across eligible vector legs. Optional vector failures keep lexical hits
  and usable results from completed reads. Memgraph receives a transaction
  budget for each query. A REST request that reaches its read deadline returns
  HTTP 504 with code `query_timeout`. MCP and agent tools return a tool error.
- Set `server.pprof_addr` or `GKG_SERVER_PPROF_ADDR` to a loopback
  host and port to expose `/debug/pprof/` there. An empty address disables
  profiling. Only the loopback listener serves profiles.
- `make up` starts the default sidecar extractor and docling converter;
  `make up LIGHT=1` uses mock extraction with conversion off. `make down`
  preserves graph data; `make smoke` checks the running stack.
- Optional knobs (defaults documented in `.env.example`): bearer auth,
  embeddings (OpenAI-compatible or the asymmetric `furls` service), the
  online fact judge, and the read-only ask agent (`GKG_AGENT_*`).
- Troubleshooting and known limits:
  [docs/known-limitations.md](docs/known-limitations.md) and the
  quickstart's troubleshooting section.

### Agent request logs

Ask (`POST /v1/agent/ask`) in JSON or SSE mode and Responses
(`POST /v1/agent/responses`) return `X-Gkg-Ask-Id` when the request reaches
the agent handler, including errors. The Responses endpoint
also returns the header on bearer rejections and uses the same ID in the
success payload's `id` field. For SSE, the ID is available in the response
headers before the first event. The server's `http` access record includes
the same `ask_id` and, for Responses, the attested `caller` or `direct`.
MCP `ask` generates an ID for its agent logs.

The agent emits structured INFO records with `ask_id`, `route` (`ask`,
`responses`, or `mcp_ask`), and `duration_ms`.

| `msg` | Additional fields |
|---|---|
| `agent tool call` | `step` and `call` start at 1. `tool`, `arguments` (the full argument JSON text), `outcome` (`ok`, `client_error`, or `error`), `error` when applicable, `refused` (empty or `step_cap`, `response_cap`, `context_budget`, `tool_not_allowed`), `result_bytes` before transcript capping, and `transcript_truncated` when the original result exceeded the transcript cap. In `full` mode, `result` is redacted before applying the transcript's byte cap to the log copy. When the structured run substitutes a budget notice for an oversized result, the log records that notice. |
| `agent ask` | `domain`, `model`, full `question`, full `answer` (raw final model text before rendering or marker cleaning), `steps` (tool-requesting turns), `tool_calls` (including refusals), `refused_step_cap`, `refused_response_cap`, `refused_context_budget`, `refused_tool_not_allowed`, `step_budget_reached`, `context_budget_reached`, and `outcome` (`answered`, `no_answer`, `truncated`, `final_turn_failed`, `completed`, `error`, `timeout`, `canceled`, or `client_write_error` when a response write or SSE flush fails). HTTP fields are `kind` (`create`, `get`, or `delete`), `http_status` (the committed status, including 200 for errors sent after SSE starts), `failure_class` (the classified failure code or empty), and `delivery` (`json` or `sse`). For MCP, the string fields in this HTTP group are empty and `http_status` is 0. `supplied_history_turns` and `replayed_turns` count caller-supplied and replayed turns, respectively. `history_sha256` hashes the decoded caller-supplied history, when present. `context_product_ids` lists accepted context product IDs. `cards` and `alternatives` list projected product IDs. `dropped_markers` counts dropped markers and `warnings` lists projection warnings. `usage` contains `prompt`, `completion`, and `total` token counts and an `estimated` flag. Answer engine fields are `engine` (the digest), `build`, `prompts_sha256`, `tools_sha256`, and `provider_model`. The `counts` object summarizes the tool calls and final projection. |

The same `counts` fields appear in logs and eval rows.

| Field | What it counts |
|---|---|
| `first_search`, `searches` | Kind of the first executed search and total searches executed. The kind is `product`, `mixed` (the default or `auto`), `chunk`, `entity`, or `none`. |
| `listed_products`, `listed_passages`, `listed_other`, `listed_unopenable` | Complete hits in the first search result after fitting, including how many lack an opening tool in the active mode. A final turn that is trimmed to its token budget can still drop that result. |
| `product_searches_without_title_match`, `product_search_errors` | Successful product title lookups with zero title matches, and failed product title lookups, respectively. Matches from the product meaning search do not affect either count. |
| `opened_products`, `opened_passages` | Distinct IDs returned by the model's successful product and passage opens whose result was not clipped. Records the server reads for a trade term are not counted. |
| `withheld_unopened_cards` | Products the answer marked that were taken out because the final prompt did not hold their product record, they were neither on screen nor known from the conversation, and either the prompt held no other product record or the text does not name them. A record that the model opened but the final prompt had to drop does not count. They are not counted in `dropped_markers`. |
| `withheld_event_cards` | Products the answer marked that were taken out before the card limit applies, because their event is over or the date read failed. |
| `cards`, `alternatives`, `sources`, `dropped_markers` | Counts from the final answer projection. Responses counts include optional fields even when the caller omits them from `include`. Text answers have no `cards`, `alternatives` or `sources`. |
| `unknown_tools`, `tool_errors`, `refused_tools` | Unregistered tool names, failed executions, and refused calls. An unknown tool can also be counted as a failure or refusal. Calls discarded before they run, by the token preflight or a compaction turn, are not counted. |

`provider_model` is the model reported by the provider on completed turns, `mixed` when reported
models differ across turns, or `unknown` when none was reported in the allowed
format. Accepted names are at most 80 characters from `A-Za-z0-9._:/-`.

`response_cap` marks calls refused after the Responses request reaches its
total tool-call limit. They count in the logs and are omitted from the
response's `tool_calls` field, which contains executed calls.

`GKG_AGENT_LOG=calls` is the default and emits both records. Set it to
`full` to include result text, or `off` to keep only the ask ID and HTTP
correlation. Logged text passes through the server's credential redactor:
configured keys and passwords are masked; a username that comes with a
password is not.
Both logging modes that emit agent records include shopper text.

Docker's `json-file` driver defaults to `GKG_LOG_MAX_SIZE=10m` and
`GKG_LOG_MAX_FILE=3` per container. The box environment generator defaults
to `50m` and `10`, including when the source settings are empty.

The sizing fixture measures the JSON agent lines and models the extra
`json-file` framing. The table shows one run. Timestamp and duration
fields can vary slightly in size. The windows assume a nominal 500 MB per
container, all of it available to these agent records, and steady traffic
at the observed GCP rate of about 280 asks per 3.5 days (80/day) or 10×
that rate (800/day).

| Fixture | Mode | Agent bytes/ask | Modeled Docker bytes/ask | At 80/day | At 800/day |
|---|---|---:|---:|---:|---:|
| 10 calls, 2 KiB results | `calls` | 4,227 | 5,713 | ~1,094 days | ~109 days |
| 10 calls, 2 KiB results | `full` | 24,926 | 26,652 | ~235 days | ~23 days |
| 30 turns × 16 calls, 32 KiB results | `calls` | 176,759 | 242,165 | ~26 days | ~2.6 days |
| 30 turns × 16 calls, 32 KiB results | `full` | 15,915,962 | 15,992,888 | ~9.4 hours | ~56 minutes |

Other container logs and container replacement shorten the window. The
large fixture stresses the logger with a result for every call. Normal
requests have execution and transcript budgets, and full arguments are
logged even for refused calls. Argument sizes and JSON escaping can
increase the bytes per ask beyond these fixtures. To reproduce the sizing,
run `memcap 4G -- go test ./internal/obs -run '^TestAgentAskLogFixtureSizes$' -count=1 -v`.

#### Persistent ask logs on systemd hosts

On a host running a revision with mode-file support and Docker Compose
2.24.4 or newer, set up persistent journald once. The two arguments set
the host journal disk limit and the number of messages allowed in a
30-second burst. Publish the mode after the setup command succeeds.

```sh
sudo sh /opt/gkg/deploy/aws/box/journald.sh 2G 20000 &&
  printf 'journald\n' | sudo tee /opt/gkg/logging.mode >/dev/null &&
  sudo make -C /opt/gkg up
```

On AWS, a redeploy also applies the new mode. Compose recreates `gkg` and sends
its logs to the host journal with `CONTAINER_TAG=gkg`. If journal setup is
incomplete, startup continues and warns that logs go to the volatile journal
until you run `deploy/aws/box/journald.sh` successfully.

The mode file accepts the single word `journald` or `json-file`.
An absent file selects Docker's file rotation. To return to file rotation,
write `json-file` to the mode file. Apply a mode change with `make up` or a
redeploy. `make restart` retains the existing container's logging driver.

The host drop-in configures persistent storage with a 30-day ceiling.
Disk pressure can shorten the retention window. Rerun the setup command
with new arguments to change the host limits. It prints the oldest retained `gkg`
timestamp when entries exist. The journal retains the text included by the
selected agent log mode, and deleting a conversation leaves those entries in
the journal until retention removes them.

#### J2 Look up an ask

On the box, set `since` and `until` to a window accepted by `journalctl`, and
set `ask_id` to the `X-Gkg-Ask-Id` header value. Set `ask_id` to an empty
string to list summaries in the window. Run with journal read access and
`jq` installed, using Bash.

```sh
set -o pipefail
sudo journalctl CONTAINER_TAG=gkg --since "$since" --until "$until" --no-pager -o cat |
  jq -R --arg ask_id "$ask_id" '
    fromjson? // empty | objects
    | select(.msg == "agent ask" and ($ask_id == "" or .ask_id == $ask_id))'
```

#### J3 Count outcomes, warnings, and zero-card answers

Run in Bash on each box with the same `since` and `until` window. The day comes from
each summary's logged timestamp. Counts use create summaries, and zero-card
answers include answered and truncated outcomes with an empty card list.

```sh
set -o pipefail
sudo journalctl CONTAINER_TAG=gkg --since "$since" --until "$until" --no-pager -o cat |
  jq -Rn '
    def counts: group_by(.) | map({key: .[0], value: length}) | from_entries;
    [inputs | fromjson? // empty | objects | select(.msg == "agent ask" and .kind == "create")
      | {day: .time[:10], outcome, warnings: (.warnings // []),
         zero_cards: ((.outcome == "answered" or .outcome == "truncated") and (.cards // []) == [])}]
    | group_by(.day)
    | map({day: .[0].day,
           outcomes: (map(.outcome) | counts),
           warnings: (map(.warnings[]) | counts),
           zero_card_answers: (map(select(.zero_cards)) | length)})'
```

### Domain-scoped reads

`GET /v1/domains` returns `[{id, name, documents, products, products_bound}]` for the UI pickers;
`documents` counts done documents, and empty domains remain listed. Search and
Ask offer independent domain pickers, defaulting to all domains. Search hits,
document list/detail responses, entity views, related entity references in facts,
co-mentions, and traversal nodes carry `domain`. The API accepts `domain` on
`POST /v1/search` and `POST /v1/agent/ask` (JSON or SSE), and as a
query parameter on `GET /v1/documents`. Slugs use `[a-z0-9-]{1,40}`; empty
means all domains. MCP `ask`, `search`, `get_entity`, `get_chunks`, `traverse`,
`list_documents` and `status` also accept `domain`.

Answer tools enforce the ask domain regardless of model arguments. Entity
lookups and traversal starts outside that domain return a not-found error.
`get_chunks` reports out-of-scope ids in `missing`. `find_products` inherits
the ask domain and rejects a different domain argument. `get_product` returns
the unknown-product error for out-of-scope products. `list_features` keeps
features with a key in a store bound to the ask domain and computes release
and numeric-search status from those keys. The feature registry and store
bindings are read in separate snapshots. The prompt instructs the model to
apply the domain in Cypher queries. At schema v4, name resolution
uses `EntityKey` folding (including possessives and edge punctuation) for
document-scoped entities. Older schemas use case-folded display-name
matching. When the exact name lookup
returns no matches, MCP and agent `get_entity` can use verified advisory fold
hints. A fold hit carries `match: "fold"`. Unscoped ambiguous names return
`candidates`, one per domain. Text filters run before ranking and the
text engine's hit cap. Scoped vector search over-fetches 5× then post-filters,
so it can return fewer than the requested number of hits.

Entity and traversal selectors try a live ID, then a live key, then a recorded
merge redirect. REST, MCP and agent tool responses include `requested` with the
retired selector and `resolved_via: "merged"` when a redirect reaches a live
entity in scope. A redirect whose survivor is missing or outside the request
scope returns not found.

### Dense passage search

Chunk and mixed search can fuse BM25 and cosine rankings over stored passage
embeddings. Entity-only and product-only lookups keep their dedicated search
paths. Outside answer mode, mixed search with dense hits puts an exact entity
name first, then alternates passages and entities by rank within each kind.
The agent reserves the best fused passage when it has room for evidence
alongside product hits. A one-hit agent search gives priority to an exact
entity name. When dense retrieval finds a passage and there is no exact
entity match, the passage takes the slot. In answer mode, mixed search lists
products and passages, with a passage in a one-hit search.

Set `GKG_CHUNK_VECTORS` on the gkg process, or `chunk_vectors.mode` in YAML.

| Mode | Worker | Dense reads |
| --- | --- | --- |
| `off` (default) | Idle | Disabled |
| `backfill` | Embeds approved chunks | Disabled for regular searches |
| `on` | Embeds approved chunks | Enabled after validation |
| `paused` | Idle | Enabled for the last ready generation |

`GKG_CHUNK_VECTORS_DOMAINS` lists approved exact slugs, separated by commas.
An empty list disables chunk embedding and dense passage retrieval. Add each
approved child explicitly. Search still resolves the requested domain and its
immediate children, and applies the effective date window before dense ranks.
The worker checks the owning domain at selection, dispatch and commit.
Run one `gkg serve` process per database. It alone runs the chunk-vector
worker and provisions chunk-vector metadata. Standalone `gkg mcp` and eval
can read a ready generation using their configured domain list. Give REST,
MCP and eval the same list for consistent results. Restart serve to apply
a domain approval change. Stop the old instance before starting its
replacement. The Compose deployment runs one gkg service per database.

Use the configured shared embedder and provide a measured initial index
capacity with `GKG_CHUNK_VECTORS_CAPACITY`. Set
`GKG_CHUNK_VECTORS_MEMORY_LIMIT_MIB` to the Memgraph container's memory limit.
The provisional admission model checks total tracked store memory plus a
reserve before index creation, gkg startup with an existing index, and each
batch and commit. It uses 75% of the supplied limit and defaults to 4 KiB plus
eight bytes per dimension per estimated entry. Set
`GKG_CHUNK_VECTORS_BYTES_PER_VECTOR` to a calibrated reserve in bytes.
Lifecycle measurements for
index creation, resize, restart and drop are required before rollout.
The gkg startup check runs after Memgraph has recovered its own indexes.

1. Start in `backfill` with the approved domains and watch
   `gkg_chunk_vector_coverage` for eligible, embedded, pending and parked
   counts. Check failures, estimated embedded tokens and admission refusals
   at `/metrics`. While the ingest queue has jobs, backfill processes at
   most one input per five seconds. Empty polls slow down to once per minute.
   Backfill advances through `backfilling`, `validating` and `ready` after
   reaching 99% coverage. Transient errors and ambiguous batch rejections
   back off across restarts. An unchanged input parks after three specific
   rejections. An ambiguous singleton must be rejected in three separate
   worker steps with backoff between them. Changing the title or text makes
   the input pending again.
2. Run the eval against a frozen, ready snapshot before switching to `on`.
   Use `paused` to stop embedding while serving the ready index. Use
   `backfill` or `off` to turn off dense reads.
3. For a prefix change, stop gkg writers, record the current `chunk_vectors`
   marker on `:GkgMeta`, and set its `target_generation` to the new binary's
   prefix-generation hash and its `phase` to `clearing`. Clear
   `retry_at` and `transient_failures` in the same maintenance update.
   Restart with the new binary in `backfill`. It clears old vectors in batches
   and resumes the persisted phase on restart. The index is reused when its
   configuration matches. Any drop or recreation needs a separate measured
   maintenance window. The generation is SHA-256 over the versioned prefix
   rule, a NUL delimiter and the embedding-space identifier. Changing the
   shared model or dimension requires a migration of all embedding indexes.

The worker sends the document title, one newline and the chunk text to the
embeddings service, truncated at a UTF-8 boundary. Furls document-side text
may stay in its content-hash cache indefinitely, including after a chunk is
rewritten, moved or deleted. See the retention and admission limits in
[known limitations](docs/known-limitations.md#dense-chunk-vectors-optional).

### Evaluate retrieval on a frozen graph

Author a schema-2 JSON object with a `questions` array. Use the full stored
document source and a case-sensitive substring of the gold chunk in each
anchor. Label each row with its question language and one or more slices from
`paraphrase`, `cross-language`, `exact-term`, `multi-hop`, `narrow-scope`,
and `date-window`.

```json
{
  "schema": 2,
  "questions": [{
    "id": "manual-17",
    "question": "Quali erano i requisiti nel 2025?",
    "language": "it",
    "slices": ["cross-language", "date-window"],
    "domain": "manuals",
    "since": "2025-01-01",
    "until": "2025-12-31",
    "gold": [{"source": "manuals/guide-p001-010.pdf", "quote": "Requirements for 2025"}]
  }]
}
```

`since` and `until` are optional ISO dates or RFC 3339 timestamps. A date-only
`until` includes the whole UTC day. Gold resolution and chunk search both use
the effective document date. Questions can also set `kinds` (`chunk` and
`auto` by default) and `keywords` for a second query variant. Schema-1 files
still support the `single`, `multi`, `global` and `null` strata and source
suffix matching.

Restore the graph with its search indexes and assign the restore a snapshot
ID. Keep the restore frozen for validation and all arms. The CLI records the
supplied ID. Validate once and reuse the resulting manifest for every arm.

```sh
gkg eval-retrieval validate --questions gold.json --snapshot corpus-2026-12-10 \
  --out valid-rows.json
gkg eval-retrieval --questions gold.json --manifest valid-rows.json \
  --snapshot corpus-2026-12-10 --arm baseline --leg chunk_dense=false --k 5,10,20 --out baseline.json
gkg eval-retrieval --questions gold.json --manifest valid-rows.json \
  --snapshot corpus-2026-12-10 --arm candidate --leg chunk_dense=true --k 5,10,20 --out candidate.json
gkg eval-retrieval compare --manifest valid-rows.json --baseline baseline.json \
  --treatment candidate.json --min-families 8 --seed 13 --out comparison.json
```

Validation reports unresolved and ambiguous anchors and writes the snapshot
ID, gold digest, scope, and each valid row's ID, question, domain, and resolved
chunk IDs and sources. Each run scores only those IDs. A manifest is required
for schema 2 and named retrieval arms. Runs include the question's domain and its immediate
children, like the agent. Use `--exact-scope` on validation and both runs to
restrict them to the root. `--domain` overrides every row's domain when
supplied consistently at validation and run time.

Each requested K uses the REST and MCP ranking with that limit. For a
fixed-depth experiment, pass
`--candidate-depth N` with N at least as large as the largest K. The run then
searches once at N and scores each K from that list. Reports include anchor
recall, ranks and the hit counts for index reads that ran at each K. The
legs are `entity_text`, `entity_vector`, `chunk_bm25` and `chunk_dense`.
An attempted leg with zero hits has a count of zero. Multi-hop `evidence_recall` is one
when every gold anchor is retrieved by K and zero otherwise.

Arm names label the reports. Set `--leg chunk_dense=true` to enable dense
reads for the eval against a ready snapshot while regular reads stay in
`backfill`. The eval opens the index read-only, checks the embedding space and
applies the same scope, date and admission rules. Set
`--leg chunk_dense=false` for the lexical passage baseline. Set
`--leg chunk_same_text=false` to list passages with the same text separately.

Comparison reports treatment-minus-baseline recall deltas and paired
percentile 95% confidence intervals by slice, kind, query variant and K.
It requires the same manifest, scope mode, cutoffs and candidate depth. The
bootstrap resamples document families using the repository's page-range part
naming convention. For example, `guide.pdf` and `guide-p001-010.pdf` belong
to one family. `--part-suffix REGEXP` replaces that rule with a pattern
for the terminal source suffix to strip. A question with gold in several
families keeps those families in the same resampling cluster. The report
includes the size of each slice and its number of independent clusters.
Set `--min-families` before scoring the holdout (default 8, minimum 2).
Below that count or when both interval endpoints coincide, the comparison
reports `lo` and `hi` as `null` and `gate_evaluable` as `false`. Use
`--resamples` and `--seed` to control the bootstrap. When validating the
holdout, pass `--disjoint-from development-valid-rows.json` to reject any
shared anchored family before writing the holdout manifest. If you use
`--part-suffix`, pass the same pattern to validation and comparison.

### Run frozen asks with `gkg eval-agent`

Run against the configured, restored graph and the enabled ask agent. The
command opens Memgraph for reads and meters provider calls on the existing
arm ledger. The eval kit runs one invocation per A block, with its own run ID,
allotment and answer file.

```sh
gkg eval-agent --questions A.jsonl --only id1,id2 --out answers-DS-W-H1.jsonl \
  --arm DS --manifest "$MANIFEST_SHA" --ledger ledger-DS.jsonl \
  --ledger-genesis "$LEDGER_GENESIS_SHA" --run-id agent-DS-W-H1 --allotment 2.5
```

Use `DS` for static auth and `GM` for GCP auth. The ledger header must match
the arm and configured agent model. Its genesis is the SHA-256 of the header
line including the newline. `--family A` is the default. Use `--family S`
for smoke, probe or warm-up runs.

Use `--today YYYY-MM-DD` to fix the UTC date used for event evidence and
instructions for the whole evaluation, including conversation turns on either
route. Without it, each request uses its start date. With `--route ask` it needs
`GKG_AGENT_ASK_VIEW=true`. The settings hash binds the date policy so a run can
resume across midnight.

Each question must set a boolean `sse`. A value of `true` exercises
`POST /v1/agent/ask` with `Accept: text/event-stream`.
With `GKG_AGENT_ASK_VIEW=true`, the text route uses the shared agent run and
binds its view, prompts and tool limit in the output settings hash. A reply
without an answer is recorded with `error_class` `no_answer` or
`final_turn_failed`, and a failed read of the domain's shops fails the row.
The question can also set a `domain` and override `reasoning_effort` with a value
the configured agent supports. Use
`--only id1,id2` to select questions. Omit it to select every question.
The command checks JSON, unique nonempty IDs and boolean `sse` fields for every
row and validates only the selected asks against the configured agent.
A completed invocation closes its ledger run once every selected ID has an
attempt row. Resume with the same `--run-id`, `--out` and `--only` selection.
Every row, including each turn of a chain, carries an `engine` object and
the same `counts` object as the request log. The row's `engine.digest`
corresponds to `engine` on the log line. The other engine field names match.
The runner syncs every completed attempt before handling cancellation, a
ledger stop or a permanent provider failure. Recorded failures count as
attempts and are skipped on resume. Exit `0` means all selected attempts are
recorded. Exit `2` means a refusal or a permanent failure. Exit `4` means the
ledger stopped the run. A stop before the next request leaves that ID pending.

For paid runs, pass `--stop-file PATH` to stop at the first provider rate limit
from the model or query embeddings, including limits reported inside JSON or
streamed replies. Exit `5` means the run hit a rate limit or the stop file
already exists. The marker records the affected question, provider call type
and any `Retry-After` value. After reviewing the marker and waiting for the
provider to recover, remove it and rerun with the original arguments. Finished
rows are kept and the interrupted question or turn is retried. Set a model
output token limit at or below the LLM ledger's `output_ceiling_tokens`.
An explicitly empty `--stop-file` exits with code 2. A stop path that names
the output, the LLM ledger or the embedding ledger also exits with code 2,
including when an existing path is a link to it.

Pass `--embed-ledger PATH`, `--embed-cap USD` and `--embed-price USD` together
to meter query embeddings. Start with an existing empty file with mode
`0600`, then reuse it across runs that share the cap. The price is in USD per
million estimated tokens, using one token per UTF-8 byte as the upper bound.
Each query reserves its cost before sending and records the result afterward.
Earlier reservations, including unsettled ones, count against the cumulative
cap. Exceeding the cap exits `4`. A missing or damaged embedding ledger exits
`2`, as does a stop file whose folder does not exist. Either safeguard adds
`embed_calls` and `embed_errors` to answer rows and loads the product link
index before the first question, as `gkg serve` does.

```sh
gkg eval-agent --questions A.jsonl --out answers-paid.jsonl \
  --arm DS --manifest "$MANIFEST_SHA" --ledger ledger-DS.jsonl \
  --ledger-genesis "$LEDGER_GENESIS_SHA" --run-id fixture-paid --allotment 2.5 \
  --stop-file eval-stop.json --embed-ledger query-embeddings.jsonl \
  --embed-cap 0.25 --embed-price 0.10
```

`--route responses` runs the production structured handler
(`POST /v1/agent/responses`) in process. It requires both
`GKG_AGENT_ENABLED` and `GKG_AGENT_ANSWER_ENABLED` and a `--snapshot` ID.
The handler uses the domain and its immediate children by default. Pass
`--exact-scope` to restrict the response to the root. The default ask route
uses exact scope. Use `input` for the frozen question and put overrides in
`generation`. The evaluator removes the row `id` and forwards the remaining
request fields for handler validation.
For example, `{"id":"manual-17","input":"Which lamp fits?","domain":"catalog","include":["usage"]}`
is a Responses eval row.

A conversation row can include a `routes` array with one `ask` or
`responses` entry for each item in `turns`. This requires
`--route responses` and `GKG_AGENT_ASK_VIEW=true`. With no `routes`,
the invocation route applies to every turn.

```json
{"id":"fixture","domain":"sample","turns":["What fits?","Any options?","Summarize."],"routes":["ask","responses","ask"]}
```

Text turns send the bounded history to `POST /v1/agent/ask`. The text
answer becomes the next assistant entry, and any product IDs in the
frozen context are sent on each turn. Output records identify the route
used for each turn. Resume checks the saved route and history against
the frozen conversation, including its route sequence in the settings hash.

For an answer A/B, use the same provider arm and settings across the two
retrieval arms. Select the ledger provider with `--provider-arm DS|GM` and
label the treatment with `--arm NAME`. Use a separate output and run ID for
each arm. `--valid-rows valid-rows.json` requires one answer request for every
valid ID in the retrieval manifest. Each request's question and domain must
match the frozen row, including any domain override applied during validation.
To run a smaller set, use the same `--valid-subset subset.json` in both arms
with a frozen JSON array of unique IDs, such as `["manual-17"]`. Supply the
same snapshot and scope mode used for validation. Revalidate manifests that
predate frozen question and domain metadata. `--manifest SHA` is the frozen
evaluation manifest ID used by the provider ledger.

```sh
gkg eval-agent --route responses --questions answer-questions.jsonl \
  --snapshot corpus-2026-12-10 --valid-rows valid-rows.json \
  --arm baseline --provider-arm DS --out answers-baseline.jsonl \
  --manifest "$MANIFEST_SHA" --ledger ledger-DS.jsonl \
  --ledger-genesis "$LEDGER_GENESIS_SHA" --run-id answer-baseline --allotment 2.5
```

Each answer row includes the HTTP status, parsed JSON response, pre-cleaning
reply, visible tool evidence, search leg hit counts per search call, provider
call usage and elapsed milliseconds. Failed responses carry an error class,
including `final_turn_failed`, `no_answer`, and `truncated` for incomplete
HTTP 200 responses.
For an invalid JSON body, `response` is null and `response_text` retains any
body that was received. The provider ledger still accounts for usage.

Answer resume checks the snapshot, arm, model, route, ledger manifest,
settings hash and engine digest. The settings hash covers the selected
request bodies, model and prompt configuration, scope, valid-row manifest
and leg overrides. Plain ask runs can omit `--snapshot`. A row with a
missing or different engine digest requires a fresh output file and run ID.

### Compare two versions

Use the same frozen questions, graph snapshot and read settings for both
versions. Engine digest version 4 covers the effective text prompt, the
Responses prompt variants rendered with fixed placeholders, both emitted
tool schemas, the redacted agent, product text search and embedder settings,
and the switches for the text view, tool calls, read timeout, fact visibility,
passage vectors and staged vocabulary files. The version number rises when the
server's own answer rules change, such as which cards it shows. The build
commit, reported provider model and selected questions are outside the engine
digest.

Set `GKG_AGENT_MAX_STEPS=1` for a one-step probe. It allows one tool round
followed by a tools-free final turn. The first request is the same as in a
normal run. Compare `first_search` and the `listed_*` counts, regardless of
whether the probe row has an answer.

Run the old version again on the same day as a control. A provider can
change the model behind the same name. Report differences smaller than the
spread between two runs of one version as “no change shown”.

### Run a frozen answer gate on the box

Stage a v1 manifest and its pinned files under `/var/lib/gkg-gate/<domain>/`.
Use an operator-private directory. Stage the target Compose env file and
the candidate commit in the box checkout. Both images need `gkg eval-agent`
with Responses and `--history-profile`. Each manifest set can select
`"history_profile": "webui"` or `"history_profile": "commerce"`. The
default is `commerce`. Use a scorer built from main.

Pause scheduled and manual writes for the whole run, including any
interruption. Fence document ingestion, reprocessing, repairs and deletes,
and product imports, pushes, wipes and release activation. Let active jobs
drain before starting. Take the box operations lock to exclude deploys.
The runner probes the live loopback service at start, when resuming
evaluations, and at the end of a live run.
It records document counts and store release watermarks. The document
endpoint caps each listing at 1,000, so the write fence remains necessary.

Have the owner approve the run cap, target env and a non-secret budget file
containing `base` and `candidate` objects. Each object supplies
`model`, `price_in_per_mtok`, `price_out_per_mtok`, `max_prompt_tokens`,
`output_ceiling_tokens`, `ceiling_source` and `embedding_usd`. Prices are
USD per million tokens, and `embedding_usd` is the estimate to reserve for
query embeddings for one invocation. Supply the actual model's prices and
ceilings. Each arm gets half the cap. An unclosed allotment counts as
committed when deciding whether a new invocation can start.

```sh
flock /run/gkg-ops.lock /opt/gkg/deploy/aws/box/gate-run.sh \
  --candidate "$CANDIDATE_SHA" --candidate-env "$TARGET_ENV" \
  --manifest "$MANIFEST" --budget "$BUDGET" --cap "$APPROVED_CAP" \
  --scorer "$SCORER"
```

By default the runner chooses a fresh run ID and prints it before probing.
For an approved cap above
$4.00, choose a new ID with `--run-id` and have the owner stage
`/var/lib/gkg-gate/overrides/cap-<run-id>.txt` before launch. The runner
builds `gkg-gate:<sha>` and launches base then candidate on the live
Compose network for each set and repeat. If the deployment uses the light
file or an extra Compose file, supply the same `LIGHT` and `COMPOSE_EXTRA`
values. The runner selects the journald file using the box logging mode.

Optionally pass `--vocabulary "$VOCABULARY"`. The runner stages the file by
SHA-256 and mounts it read-only at `<vocabulary-dir>/<domain>.json` in the
candidate container. An unset `GKG_VOCABULARY_DIR` uses the gkg default
`/etc/gkg/data/vocabulary`. An explicitly empty value refuses a run with
staged vocabulary. A non-empty value sets the mount directory. The
candidate keeps the directory value from the rendered Compose environment.
Check the SHA-256 of the installed file against the PASS report before
restarting a deployment that uses it.

Private run artifacts live under `/var/lib/gkg-gate/runs/<run-id>/`. After
an interruption, keep the write fence and repeat the command with the
same inputs and `--resume <run-id>` in place of any `--run-id`. A
relaunch uses the same invocation ID, keeps the complete output prefix
and records discarded trailing bytes. Setup can rebuild the candidate
image before the first launch. If the run stopped or finalized before
publication, `--resume` can publish its report without launching another
invocation. A saved terminal stop can publish `INCOMPLETE` from recorded
evidence alone. The runner checks both arms' read-only config source trees
when resuming evaluations and before launches. Each saved exit status binds the
byte length and SHA-256 of the arm ledger prefix and retains its allotment.
Receipts carry the same prefix. A saved exit from an older runner can use
its receipt as evidence if the receipt pins the ledger prefix. A missing
checkpoint and a missing or unpinned receipt require a fresh authorized
run. An attempt that exits without its own ledger allotment, for example
when eval-agent fails before opening the ledger, ends the run as
`INCOMPLETE` (`attempt_ledger_missing`) without a retry. A changed config
tree, missing successful ledger close, rolled-back prefix, ledger stop,
ambiguous interruption or exhausted retry budget also ends the run as
`INCOMPLETE`.
After the run ends, read both reports under
`/var/lib/gkg-gate/reports/<run-id>/`. Use the offline commands below for
labelling and re-scoring. The deploy procedure requires a `PASS` report
for the candidate SHA and rendered target configuration.

From the candidate checkout at the deploy path, run this Bash command
with the same target env, Compose project, logging mode and optional Make
settings as `make up` or `make up-cached`. Compare the first field with
`meta.candidate.rendered_config_sha256` in `report.json`.

```bash
set -o pipefail
make --no-print-directory -f Makefile -f - gate-compose-config \
  "ENV_FILE=$TARGET_ENV" "PROJECT=$COMPOSE_PROJECT" "LIGHT=${LIGHT:-0}" \
  "COMPOSE_EXTRA=${COMPOSE_EXTRA:-}" "LOGGING_MODE_FILE=${LOGGING_MODE_FILE:-/opt/gkg/logging.mode}" \
  <<'MAKE' | jq -ceS '.services.gkg | objects' | sha256sum
gate-compose-config:
	@$(COMPOSE) config --format json
MAKE
```

The digest covers the sorted JSON for the rendered `gkg` service.
`bindings.config_bind_sha256` in `run.json` and `config_bind_sha256` in
each receipt identify the read-only config trees used for that arm.

### Score a frozen answer gate offline

```sh
gkg eval-gate score --manifest manifest.json --run run-dir --out first-report-dir
gkg eval-gate labels export --manifest manifest.json --run run-dir > judge-inputs.jsonl
gkg eval-gate labels import --manifest manifest.json --run run-dir resolved-votes.jsonl
gkg eval-gate score --manifest manifest.json --run run-dir --out labeled-report-dir
gkg eval-gate import --panel archived-panel.json --out calibration-report
```

Each `score` invocation requires a new or empty `--out` directory. The
scorer atomically publishes `report.md` followed by `report.json`. The
deploy procedure requires exit 0 from that invocation and reads only
`report.json` in that invocation's `--out` directory. Deploy requires its
status to be `PASS`.
`INCOMPLETE` covers invalid or missing run evidence. `NEEDS-LABELS` means
the operator can supply verdicts and score the same run again.

A v1 manifest declares a domain, kind (`regression` or `promotion`), a
`normal` control set and any other fixed sets. Each set has a unique name,
a question JSONL file with unique `id` values and `include: ["all"]` for
Responses, and a repeat count that defaults to 3. A promotion manifest
requires an absolute gold row or rubric for a question in the frozen
matrix. Each question and completed response carries the manifest's
`domain`. Paths are relative to the manifest. `files` binds the SHA-256 of
every question, gold and rubric file.
Set `thresholds.t1`, `thresholds.t2` and `thresholds.floor`. Set `labels`
to a separate JSONL path outside `files`. A missing labels file starts an
empty revision. A gold row can set `min_distinct_eligible` and freeze
`eligible_product_ids`. Only distinct IDs in the published products
array count. Citation groups match response markers resolved to passages
published on that turn. Use passage chunk IDs in each group. Record-only
citation groups require migration to Spec C.

The run directory holds `run.json`, `receipts/<invocation_id>.json` and
`outputs/<invocation_id>.jsonl`. For the gate, the runner passes each set
file's SHA-256 (its digest in the manifest `files`) to `gkg eval-agent
--manifest`, not the retrieval manifest ID, and uses the run ID as the
snapshot ID: every output row's `manifest` must equal that set digest and
its `snapshot_id` the receipt's `run_id`. In version 1, `run.json` records the base
and candidate SHAs, cap, finalization and start/resume/end probes.
Each probe includes the in-flight document count and complete watermarks
with `watermarks.domain` matching the manifest. Use explicit nulls for
unavailable `active_release_id`, `release_id`,
`pushed_at` and `materialized_activation_seq`. Write `variant_count: 0`
when the store listing omits a zero count. When the run pins vocabulary
under `vocabulary[domain]`, every candidate receipt carries that
`vocabulary_sha256`. Repeat numbers start at 1. Each arm, set and repeat
needs receipts numbered consecutively from 1 through one terminal
successful attempt within the inclusive start and end probe timestamps.
A failed attempt with written rows or an output artifact requires
`output_sha256`. The output must match that hash, and each completed
response must match the manifest domain. A ledger stop (exit 4) on any
attempt makes the run `INCOMPLETE`.
Settled spend from all attempts, including failures, must stay within half
of `cap_usd` for each arm and within `cap_usd` for the whole run. The report
lists failed attempts separately and binds settings hashes per arm and set.
The receipt-set digest includes each receipt's exact `settled_usd` number
as recorded.

Judge input is private JSONL with opaque item IDs. Judges provide a verdict
for each item. Resolve disagreements before import and record one JSONL
row per item with `id`, `verdict`, `by` and `at`. Use
`right|wrong|unsure` for products and `pass|fail|unsure` for rubrics.
Import with `--manifest` and `--run` to resolve these IDs and merge the
labels into the manifest's label revision. For resolved card and rubric
keys already in label format, `labels import FILE` validates and emits
canonical JSONL. Add `--manifest M` to merge that format into the revision.
Keep the manifest, run, blind exports and label revisions private.

A calibration panel is version 1 JSON with `provenance` (`source`,
`base_sha`, `candidate_sha`), the same `thresholds`, and `base` and
`candidate` arrays. Each entry supplies `set`, `repeat` and pre-decoded
`rows`. Each row includes `id`, `arm`, boolean `error` and its decoded
`response`. Supply `labels`, `gold` and `rubrics` as arrays of the
corresponding JSONL records. The report freezes the panel hash and
row/repeat mapping and lists rule outcomes under `CALIBRATION`.

### Replay frozen product and entity rankings offline

Run `gkg eval-retrieval names FILE.jsonl`. Each row records a pair of rankings
at the same serving cutoff. Use separate slices for query variants and cutoffs.
For example,

```json
{"snapshot":"catalog-v1","id":"q1","kind":"product","slice":"typo-auto3","name":"Lumina","gold":["p1"],"baseline":["p2"],"candidate":["p1","p2"],"cited":["p1"],"latency_us":{"lookup":124}}
```

Include development rows with `split: "dev"`, supplying their names and gold IDs.
The scorer rejects overlap with evaluation rows in either order. Use `entity`
for entity IDs and an empty gold array for fully judged negatives. Keep
partially labelled logs separate. The CLI reports Hit@1/3/10, MRR and binary
nDCG@10 over positives, counts of displaced and recovered IDs, new results on
previously empty negatives, citations outside gold and per-stage latency
percentiles in microseconds. Cutoffs beyond the supplied list measure only
returned results. Keep private ranking files outside Git.

## Product feature observations

```sh
gkg features check R.json
gkg products emit -registry R.json records.jsonl > record-obs.jsonl
gkg products emit -registry R.json -release CANDIDATES.json -out released.jsonl records.jsonl
```

`features check` validates the JSON registry against `gkg-features/v1`.
On success, it prints the SHA-256 of the registry file bytes and the counts
of stores, features and mapped keys. It exits 0 for a valid registry, 1 for
a read or validation error, and 2 for incorrect usage.

`products emit` converts A1 product-envelope JSONL to canonical
`gkg-record-obs/v1` JSONL using the records file and the registry. Product
lines omit the Part A audit fields `partition` and `page_present`.

`-release` accepts a candidates file with `registry_sha256` and `keys`
containing `store`, `feature` and `source_key` triples. Conflicts are
calculated across all mapped aliases before the projection. Every product
still gets a product record, including products with zero emitted
observations. Use `-out PATH` for an atomically published file with mode
`0600`. Both commands run offline.

### Product registries and releases

Run the graph-backed commands against the configured Memgraph after
`gkg migrate -schema-only` or a successful `gkg serve` startup.

```sh
gkg features import R.json
gkg products release create -registry REV -candidates release-candidates.json \
  -store-domain example.test=example -approved-by owner \
  -pin R.json=R.json -pin score.json=score.json -pin report.json=report.json \
  -pin freeze.json=freeze.json -pin rf_kit.py=rf_kit.py \
  -pin E2=e2-raw.jsonl -pin record-obs.jsonl=record-obs.jsonl
gkg products release list
gkg products release activate ID
```

Import prints the registry revision, the first 16 hex characters of the
SHA-256 of the registry file. Re-importing those bytes prints `unchanged`.
A reused feature ID must retain its definition, kind, cardinality, canonical
unit, aliases and separators for shared mapped store keys across all
historical revisions. Display names can change.
New revisions serialize on a shared Memgraph node so concurrent imports
cannot approve incompatible meanings for the same feature ID.

Release create requires a `-pin` for each of `R.json`, `rf_kit.py`, `score.json`,
`report.json`, `freeze.json`, `E2` and `record-obs.jsonl`. Missing pins cause
exit 2 and the usage message names them. The candidates must name the imported
registry digest and contain only mapped triples. A successful create prints
the release ID and manifest digest.

Use a repeatable `-store-domain` to bind exactly the stores in the released
triples to existing domains. An extra binding causes exit 5 without writing
a release or any bindings. Each binding is immutable and every domain operation
touching the domain must be completed. Omit `-id` to derive a stable ID from
the inputs. Repeating the same create returns the original manifest.

`score.json` and `report.json` pins must reference the registry and candidates
digests. The report must have `release_allowed: true` and
`owner_decision_required: false`. The `freeze.json` pin must reference the
registry digest and matching `rf_kit.py` and `E2` pins. Additional pin names
record the SHA-256 of the named file.

`release list` prints JSON with each release's ID, state, registry revision,
approver, approval time and stores. Activating a created or retired release
retires the previous active release and immediately removes edges outside the
new triples or registry revision. It updates the affected stores' edge
counts in the same transaction.

### Product snapshots

```sh
gkg products import -store example.test -release ID -snapshot-seq 1 records.jsonl -report import.json
gkg products release activate NEXT -materialize example.test=2:records.jsonl
gkg products pages-report -store example.test
gkg products delete-store example.test
gkg products unbind example.test
```

`products import` takes a complete A1 JSONL snapshot for one bound store and
the active release. Memgraph's `--query-execution-timeout-sec` must be 0
(unlimited) or at least 300 seconds. The pinned Memgraph 3.15.0 image defaults
to 600 seconds. The CLI checks the input before writing and replaces all
products, variants, feature edges, the text projection and the snapshot watermark in
one transaction. A rejected row refuses the whole snapshot. Limits are
10,000 product rows, 60,000 released edges, 64 KiB per row, 512 attributes per
row and 64 MiB of replacement properties. Each released observation may have
up to 64 items, with up to 1 KiB in its raw value and in each item. Unmapped
and unreleased attributes count toward the row and attribute limits.
The `title`, `brand`, `category`, `subcategory`, `product_type` and `link`
fields allow up to 4 KiB each. The `product_id` allows up to 1 KiB.
Property bytes include names and stored values, including folded values.
The text projection has two separate per-store budgets of 200,000 text edges
and 64 MiB for distinct texts plus the source keys on their edges. Both
budgets include attribute and variant texts.

An A1 record may include `variants`, an ordered array of up to 256 objects.
Each object has exactly the five string fields shown below. The `id` starts
with the record's store and a colon followed by a non-empty suffix. All five
fields are capped at 1 KiB each. The four descriptive fields can be empty.

```json
{"id":"example.test:42-small","title":"Implant kit, small","option":"Small","sku":"KIT-S","link":""}
```

Variant IDs must be unique within the snapshot. A variant may share its own
product's ID. A variant ID that matches another product's ID rejects the
snapshot. The store limit is 50,000 variants, and their properties count
toward the 64 MiB replacement budget. Omit `variants` or pass `[]` for a
product with no variants. A replacement snapshot can move a variant between
products or remove it.
The graph stores each member as a `ProductVariant` node with a `HAS_VARIANT`
edge from its owner. Store and domain product counts count the owners.

Use a positive sequence strictly above the last admitted sequence and any
wipe sequence. A byte-identical file for the same release prints `unchanged`
when that materialization is still intact. Missing variants, extra variants,
and incorrect ownership trigger a full replacement. Every successful import advances
`seen_seq`. Standard imports also stamp the current activation and clear the
last push or delete marker.
A drop of more than 10% in the product count requires `-allow-shrink`.

Use `-texts-only` to backfill or repair texts for the live snapshot. The import
transaction checks that the file digest, release, and product and released
edge counts match, that variant IDs and ownership edges match exactly, and
that the live snapshot is newer than the wipe sequence.
A mismatch rejects the import. A successful run advances `seen_seq` and
updates the text projection if needed, preserving products, feature edges
and all other store metadata.

The private JSON report records the requested and previous counts, digest,
override, rejection details, unmapped keys, conflicts and parse status counts
by feature. Rejection and unmapped-key details are each capped at 1,000.
`variant_count` (variants owned by the store's products) is present when the
snapshot has variants.
It also records `text_count` (distinct texts), `text_edge_count` (links from
products to texts), `text_bytes`, `texts_skipped` (empty or bare numeric or
measurement values), `texts_skipped_key` (keys over 256 bytes) and
`texts_truncated` (texts cut to the 2,048-byte limit).
The `text_action` is `written` for a replacement snapshot, `materialized` for
a text backfill or repair on an unchanged snapshot, or `unchanged` when the
text version and ledger already match. The stdout summary includes
`text_action` and `text_count`.

Snapshot import and `-texts-only` materialize each variant's searchable text
as `variant: <sku> | <option> | <title>`, skipping empty components. Putting
the SKU first preserves it within the text byte limit. Stores with existing
version 1 attribute texts remain searchable. Use `-texts-only` on an
unchanged snapshot to add missing variant texts without replacing products.

Exit codes are 0 for success, 1 for runtime failure, 2 for incorrect usage
and 5 for data rejection, including stale or incomplete snapshots.
Imports serialize on the active release pointer, including imports for different
stores. If a concurrent import loses with a write conflict (exit 1), rerun it.

`release activate ID -materialize STORE=SEQ:FILE` accepts repeatable
`-materialize` arguments. Activation commits first. Each file then imports
in order with its own transaction and prints its result. The first failure
stops processing and determines the command's exit code. Activation and
earlier successful imports stay committed. Use standalone `products import`
for a JSON report or to approve a shrink.

`products delete-store` is an owner-only operation. Run it with graph write
credentials only when wiping a store is intended. It removes all products,
their variants and edges, and the store's searchable texts (`ProductText`
nodes). It retains the binding, sets `wiped_seq` to `seen_seq` and resets the
product, variant and edge counts and the text ledger (`text_count`,
`text_edge_count`, `text_bytes`) to zero. It clears `text_version`,
`snapshot_digest`, `release_id`
and `imported_at` while retaining `snapshot_seq` and `seen_seq`. The next
import must use a sequence higher than `wiped_seq`.
The wipe also clears the materialization stamp and last event marker.
`products unbind` removes a store's domain binding once it has zero products
and clears any remaining variant nodes for the store.
It advances the bound domain's guard counter and accepts any domain operation
state, including `incomplete`. A new `products release create` can bind that
store again. The store keeps its sequence floor across unbind and rebind.

### Push or remove one product

```sh
gkg products push updates.jsonl
gkg products remove -product example.test:42 -seq 4
```

A push file contains one `{"seq": N, "record": {...}}` JSON object per line.
Use the complete A1 record from the normalizer, including the store and its
full `product_id`. The ID must start with the store and a colon followed by
a non-empty suffix. The push envelope allows 128 KiB and the embedded
record uses the same row and projection limits as a snapshot import.
A push replaces the product properties, released observations and projected
texts for that ID and deletes texts no product uses any more.
A remove deletes that product, its variants, its edges and its now-unused texts. A push
never marks a store's text projection complete (`text_version`); only an import
does. Remove any legacy `store:` IDs
by omitting them from a full import.

Include a `variants` array to replace the entire list in the supplied order.
Send `"variants": []` to remove every variant. You can omit `variants` when the
product owns none. If you include the key, its value must be an array of at
most 256 variants.

The event returns `variant_conflict` and leaves the graph and store sequence
unchanged in any of these cases.

- The record's product ID is a live variant of another product.
- A variant ID is the ID of another product. A product can use its own ID for one of its variants.
- A variant ID is owned by another product.
- The record omits `variants` and the target product owns variants.

To move a variant, first push the old owner's complete list without that
variant or remove the old owner. Then push the new owner's complete list with
the variant. To move a self-variant whose ID is also the old owner's product
ID, remove the old product before pushing the new owner. A snapshot import can
move a variant in one transaction. Omit the old product from the snapshot when
moving its self-variant. If the ID no longer identifies a product or variant,
manuals that refer to it stay unresolved until a product claims it again.

Use one increasing positive int64 sequence for all imports, pushes and
removals in each store. Each line commits in its own transaction in file order.
Processing stops at the first error. Earlier successes stay committed.
Pushes and imports share a write fence across stores, so concurrent writes
to different stores can also contend.
After any release activation, re-import **every store** at a higher sequence
before pushing or removing products. The activation sequence is global. A
wiped store also needs a new import before pushing or removing products.
Each push recounts the store's products, owned variants, edges and property
bytes inside its transaction. The per-store caps are 10,000 products, 50,000
owned variants, 60,000 feature edges, and 64 MiB of properties. The push
also updates the text ledger subject to the 200,000 text-edge and 64 MiB text
budgets. An applied push invalidates the snapshot digest. Reapply the same
snapshot as a full import at a higher sequence to restore its data.

| Exit | Status | Meaning |
| --- | --- | --- |
| 0 | `created`, `updated`, `deleted`, `absent` | The event applied and advanced the store's sequence, including removal of an already absent product. |
| 0 | `duplicate` | The sequence, operation and product ID match the latest event. The original write stays in place. |
| 5 | `stale`, `seq_conflict` | The sequence is at or below the wipe floor, below the watermark, or already belongs to a different event. The error includes `seen_seq`. |
| 5 | `release_changed`, `release_not_materialized`, `store_not_bound`, `store_cap` | Check the active release and binding, materialize the store, or reduce its size as indicated. `store_cap` also covers the text budgets (200,000 text edges, 64 MiB of text per store). |
| 5 | `retry` | A concurrent writer held a fence. Resend the same event at the same sequence after that write finishes. Reconcile any subsequent sequence refusal using `seen_seq`. |
| 5 | `reimport_required` | A product is missing its projected byte count. Re-import the store at a sequence above its `seen_seq`. |
| 5 | `variant_conflict` | The product or variant IDs conflict, or the record omits variants for an owner. The error identifies the cause. |
| 1 | `invalid_record` | Older releases used this status for a record with a nonempty variants array. |
| 1 | `unknown_outcome` | The write timed out or its commit could not be confirmed. |
| 1 | Other errors | Input validation, including an invalid `seq` in a push JSONL line, or file or graph errors. |
| 2 | Usage error | Check the required arguments and use a positive int64 for `products remove -seq`. |

CLI exit 5 corresponds to HTTP 409 for the same event.

Each successful event prints a JSON result with `status`, `product_id`, `id`
and `seen_seq`. The REST section below describes retry and reconciliation
for both interfaces.

#### Push or remove through the REST edge

The existing Basic users are writers with the same trust as `/v1/ingest`.
Use the same edge login for both requests. Set `EDGE_URL` to the HTTPS edge
base URL and `EDGE_USER` to your Basic username. Curl prompts for the password.
The example `update.json` has one `{"seq":3,"record":{...}}` object containing
the complete A1 record for `example.test:42`.

```sh
curl --user "$EDGE_USER" --request PUT --json @update.json "$EDGE_URL/v1/products"
curl --user "$EDGE_USER" --request DELETE \
  "$EDGE_URL/v1/products?product_id=example.test%3A42&seq=4"
```

PUT accepts a single JSON object with exactly the `seq` and `record`
members. The edge and API cap the PUT body at 128 KiB (131,072 bytes),
including chunked uploads. DELETE takes exactly one `product_id` and one
`seq` in the query string. Percent-encode `product_id`, using `%3A` for
`:` and `%2B` for a literal `+`. An unencoded `+` decodes to a space.
The per-store sequence and materialization requirements are the same as for
the CLI.

| HTTP | Status or error | Meaning |
| --- | --- | --- |
| 200 | `created`, `updated`, `deleted`, `absent` | The event applied and advanced the watermark, including removal of an already absent product. |
| 200 | `duplicate` | The sequence, operation and product ID match the latest event. |
| 400 | `invalid_request` | Correct the request, record, source ID or sequence. |
| 400 | `invalid_record` | Older releases used this status for a record with a nonempty variants array. |
| 401 / 403 | Edge authentication / origin guard | Supply Basic credentials and send from the same origin or from a command-line client. |
| 404 | `store_error` | The store reported a missing resource. |
| 409 | `stale`, `seq_conflict` | The sequence is below the watermark, at or below the wipe floor, or belongs to a different event. The response includes `seen_seq`. |
| 409 | `release_changed`, `release_not_materialized`, `store_not_bound`, `store_cap` | Check the active release and binding, materialize the store, or reduce its size as indicated. |
| 409 | `retry` | A concurrent writer held a fence. Resend the same event at the same sequence after that write finishes. Reconcile any subsequent sequence refusal using `seen_seq`. |
| 409 | `reimport_required` | A product is missing its projected byte count. Re-import the store above its `seen_seq`. |
| 409 | `variant_conflict` | The product or variant IDs conflict, or the record omits variants for an owner. The error identifies the cause. |
| 413 | `body_too_large` | The body exceeds the cap. The edge can return its own 413 response. |
| 500 | `store_error` | The store reported an unexpected failure. |
| 503 | `unknown_outcome` | The write timed out or its commit could not be confirmed. |
| 504 | `store_error` | The store operation exceeded its deadline. |

A REST success returns `status`, `product_id`, `id` and `seen_seq`. For
`unknown_outcome`, resend the same event with the same sequence, operation
and product ID. If the event already applied and is still the latest event
in a materialized store, the retry returns `duplicate`. If it never applied
and its sequence is still available, the retry applies normally. If a newer
event superseded it, the retry returns `stale`. Reconcile by reading the
current product with `GET /v1/products/{id}`,
`GET /v1/products?store=STORE&product_id=PRODUCT_ID`, or MCP `get_product`.
After a release activation, `release_not_materialized` (HTTP 409, CLI exit 5)
takes precedence over `duplicate`. Re-import at a higher sequence and
reconcile by reading the current product. `GET /v1/products/stores` shows
`seen_seq`, `materialized_activation_seq`, `pushed_at`, and `variant_count`
(variants owned by the store's products) when present. To correct an
applied push, send the corrected record or a full snapshot at a higher sequence.

### Product rollout runbook (P8)

Set `GKG_PRODUCTS_RUNBOOK_DIR` to the frozen Part A catalogue mirror and run
[`scripts/products-runbook.sh`](scripts/products-runbook.sh) from the checkout.
Docker must be running with the Memgraph image pinned in
`deploy/docker-compose.yml` already pulled because the script uses `--pull=never`.
The script starts a scratch database on loopback (`PORT` defaults to `17756`)
and removes it on exit.

The runbook checks the frozen oracle, snapshot replay and replacement,
release remapping and narrowing, and maintenance output on a mixed graph.
It prints the measurement JSON with one-store and three-store import timings
and memory measurements. Set `GKG_PRODUCTS_RUNBOOK_OUT` to a directory to
retain `measurements.json`.

After a variant SKU update, verify that a known passage still appears in
product detail with `with_mentions=true`. The global 200,000-value mention
index limit includes variant SKUs across all stores. A response with
`mentions_error: index_too_large` indicates that the index exceeded that limit.

### Read products and features

```sh
curl -s 'http://localhost:8080/v1/products?product_id=example.test%3A42'
curl -s 'http://localhost:8080/v1/products?store=example.test&product_id=42'
curl -s 'http://localhost:8080/v1/products/stores'
curl -s 'http://localhost:8080/v1/features'
curl -s 'http://localhost:8080/v1/products/search' -H 'Content-Type: application/json' \
  -d '{"domain":"catalog","feature":"length","min":"10","max":"20"}'
```

Use `GET /v1/products/{id}` when you have a graph product ID from search.
Use `GET /v1/products?product_id=example.test%3A42` when you have a source ID
with its store prefix. This returns HTTP 200 for an existing product and HTTP
404 for a missing product. A bare `product_id` requires `store`, which supplies
the prefix.

All three ID forms also accept a variant ID. REST and MCP resolve it to the
owner, with `selected_variant` set to the variant's store-prefixed source ID.
Product detail includes `variants` in the order of the last applied import or push. Each entry has
`product_id`, `title`, `option`, `sku`, and `link`. An exact product ID takes
precedence over a variant with the same ID. Agent `get_product` may trim
variant details and omit `selected_variant` to retain the first page. It
reports the number trimmed as `variants_truncated` when the count fits.
An answer can accept variant IDs in `context.product_ids` and returns the
owner's product card when the lookup supplies evidence for the answer.

Both lookups return product metadata and a `features` array with raw
observations and their feature revisions. Feature edges appear only when
their release ID matches the active release. After activation, a product
can have an empty feature array until its store is imported for that release.

Both REST lookups and MCP and agent `get_product` return `pages` with up to
three live `done` documents. Explicit refs to the product or its variants
associate documents from any domain, including for products with no valid link. Exact URL matches and
page-key matches use the store's bound domain. Explicit refs come first,
followed by exact URLs and then page keys. The page-key tier runs while fewer
than three page identities are selected. Each tier sorts by newest `updated_at`,
then ascending document ID. A source kind and canonical source identify one
page per product across tiers.

Each page contains `id`, `title`, the stored `source`, `updated_at`, and
`via` listing evidence from evaluated tiers in order (`ref`, `url`, `page`).
When refs fill all three page slots, the URL tier is skipped and `via` can
omit URL evidence for those ref pages.
`chunk_count` is the total chunks in the selected document. `chunk_ids`
lists up to the first three, ordered by sequence and then ID.
`pages_missing: true` means coverage is complete and the array is empty.
If the page-key tier is unavailable, `pages_partial` reports
`index_too_large` or `index_unavailable` and `pages_missing` is false.
The product record, refs and exact URLs share one snapshot. Derived page-key
matches can reflect a later snapshot.

Set `domain` on either REST lookup or on `get_product` to limit pages to that
domain. An empty `domain` includes all eligible pages. An agent request's
domain scopes both the product lookup and its pages.

For URL matching, the product link must match the document's `source` or
`final_url` after canonicalization. Any source kind can match. For absolute URLs with a host,
canonicalization lowercases the scheme and host, removes the fragment, and
strips trailing `/` characters from the path. It preserves the rest of the
URL, including user info, path case and query order. HTTP and HTTPS,
`www` and apex hosts, Unicode IDNs and punycode, percent-encoding case in
paths and queries, dot segments and explicit default ports are compared as-is.
These variants identify different pages. Redirect targets can still match
through `final_url`.

A page key matches the normalized final path segment of an HTTP(S) product
link to the final segment of an opaque document source such as
`bc-it/implant-kit`. The key needs at least eight runes, a letter, and
a hyphen or underscore. Common web extensions are stripped. A key shared by
multiple products in the same bound domain supplies no page-key associations.
For URL-shaped sources, the inferred match uses exact URL equality.

Explicit refs use stable anchor IDs and survive re-imports and pushes. The
URL and page-key tiers use the owner's link and scan candidates in the
store's bound domain.

Use the read-only pages report to check coverage for imported product
snapshots before rollout. It counts products with zero, one, or multiple
matching pages in `zero`, `one`, and `multiple` per bound store, with up to 20
`missing_product_ids` in ascending graph ID order. `refs` counts ref pages
from any domain. `url` and `page` count exact URL and page-key matches in the
store's bound domain. `total` counts the union per product. A page with
multiple kinds of evidence contributes once to each matching tier and once
to `total`. Report counts include all matches beyond the three-page read
limit. The optional `-store` limits the report to one store. If either inferred
link index exceeds its budget, JSON shows `"page": null` and
`"page_status": "index_too_large"` for each store. Text output shows
`page=unavailable`. The totals, coverage buckets and missing IDs then use
explicit refs and exact URL matches only.

```sh
gkg products pages-report
gkg products pages-report -store example.test -json
```

For rollout pages that rely on URL matching, place them in their target
domain and let them reach `done` before creating the release.

REST `GET /v1/documents`, `GET /v1/documents/{id}`,
`GET /v1/documents/{id}/status`, and `GET /v1/documents/{id}/content`, as well as
MCP `list_documents` and `status`, expose `products`, the canonical list of
store-prefixed product IDs recorded for the document version. The field is
omitted when the list is empty.

The store list reports `active_release_id` separately from each store's
materialized `release_id`. A wiped store has `wiped: true`, zero products
and edges, null `release_id` and `imported_at`, and retained sequence
watermarks. The feature list describes every feature in the active
registry. Each key reports its store, source key, `numeric_search` flag
and release status.

Search takes a feature ID and either `value` or at least one of `min`
and `max`. Value matching applies the kind's fold to the whole scalar or
unsplit value and matches any item in a split value. Conflicting edges can
match independently. For numeric search, use non-negative decimal strings
in the canonical unit, with up to six fractional digits. Bounds are
inclusive and match exact observations from numeric-enabled keys. If the
feature has released keys in scope and none support numeric search, the
search returns HTTP 400 with `error: not_numeric`. An unknown feature ID
returns empty hits in either search mode. A numeric search without `domain`
includes `numeric_excluded_stores` when any stores with released keys for
the feature lack a numeric-enabled released key. The list is sorted by store.

Search returns one hit per product with up to five matching evidence edges,
defaulting to 20 hits with a maximum of 50. The JSON page fits within 1 MiB.
`evidence_truncated: true` marks a hit whose evidence was cut. Pass the
returned `cursor` with the same domain, feature, value or bounds, and page
size to continue. A change to any of these parameters, a release activation,
or a watermark change in the searched scope invalidates the cursor. Start
again without it after HTTP 400 with `error: stale_cursor`.

MCP clients can call `get_product` with `id` or a store-prefixed `product_id`.
A bare `product_id` requires `store`. Call `find_products` with the search
fields above and `list_features` with empty arguments. Large `find_products`
pages are available in `structuredContent`.

Semantic search in `query` mode can return the owner from a variant's SKU,
option or title. Evidence from a variant text alone uses `key: "variant"` and
`checked: false`. When the same text also comes from the owner's `variant`
attribute, search reports the attribute evidence and sets `checked: true`
if the attribute key is released.
Product detail shows these values under `variants` and keeps
`with_texts` limited to attribute texts. Exact `catalogue_code` feature-value
search uses released attribute observations.

#### Catalogue passages for a product

Set `with_mentions=true` on either product GET route or in the MCP
`get_product` arguments. `mentions_limit` defaults to 5 and accepts integers
from 1 through 20. Invalid values return HTTP 400 or an MCP argument error,
including when enrichment is off. A missing product retains its HTTP 404
or MCP tool error. When `with_mentions` is omitted or false, the response is
the ordinary product detail.

```sh
curl -s 'http://localhost:8080/v1/products?store=example.test&product_id=example.test%3A42&domain=dental&with_mentions=true&mentions_limit=10'
```

The optional `domain` filters both associated pages and catalogue passages.
An empty domain includes all domains. Passage evidence comes from done
documents. The matcher uses the full stored chunk and globally unambiguous
`catalogue_code`, `product_reference`, and `variant_sku` keys from all bound
stores. It reads product detail, the key index, and chunk text in successive snapshots. A
committed change between those reads can show earlier product features
alongside passage matches for the same product ID using newer keys.

A successful enrichment returns `mentions` (possibly `[]`), `mentions_total`
(the number of matching chunks among checked candidates), `mentions_keys`
(the number of keys emitted across the search batches), and `mentions_partial`.
Entries contain `doc_id`, `chunk_id`, `seq`, `doc_title`, `doc_source`, `domain`,
`excerpt`, and `matched`, with `document_date` and `document_date_source` for
the owning document. Chunks sort by document source, document ID, then
chunk sequence. The excerpt is UTF-8, fits within 300 bytes, and contains the
start of the first match for this product. `matched` contains up to eight
distinct `{feature, value}` entries sorted by feature and folded value.

Enrichment runs one query for up to 64 keys when the owner has no indexed
variant SKU. With indexed variant SKUs, enrichment uses bounded queries of
up to 64 keys and merges duplicate chunks by their best score. It checks up
to 200 candidate chunks within a 2 MiB text budget. `mentions_partial`
reports candidate saturation, a byte limit, or a limit on queryable evidence.
Searches can miss a
separator inside a stored letter run (`151L-Z` for `151LZ` or `A-B12345` for `AB12345`), whitespace
inside a stored run (`TC 2SL` for `TC2SL`), NFKC-only forms such as fullwidth
characters, case-mapping differences such as `ß` and `İ`, and tokens of
40 bytes or more, even when `mentions_partial` is false. Use
`gkg products mentions-scan` for an exact offline scan.

An enrichment failure retains HTTP 200 or a successful MCP product result
with `mentions_error` as the only mention field. The codes are
`index_too_large` when the global index exceeds 200,000 raw identifier values,
`index_unavailable` on an index load failure or timeout, and
`search_unavailable` on a candidate search or match failure or timeout.
With no active release or an unbound product store the result normally
contains empty mentions. The global 200,000-value gate also applies to
products in unbound stores.

#### Find products sharing a released feature value

Use the MCP or agent `cypher` tool with the seed's graph product ID as
`$id`. Set `$domain` to a domain slug or the empty string for all domains.
The query checks exact folded values and list items on both products.

```cypher
MATCH (m:GkgMeta {id:'product_release'})
MATCH (p:Product {id:$id})-[e1:HAS_FEATURE]->(f:FeatureRev)<-[e2:HAS_FEATURE]-(q:Product)
WHERE e1.release_id = m.value AND e2.release_id = m.value AND q <> p
AND (e1.value_fold IS NOT NULL AND (e2.value_fold = e1.value_fold OR e1.value_fold IN coalesce(e2.items_fold, []))
     OR any(v IN coalesce(e1.items_fold, []) WHERE v = e2.value_fold OR v IN coalesce(e2.items_fold, [])))
AND ($domain = '' OR q.domain = $domain)
RETURN q.id, q.title, collect(DISTINCT f.id) AS shared ORDER BY size(shared) DESC LIMIT 20
```

#### Catalogue mention scan

```sh
gkg products mentions-scan -doc DOC_ID -doc ANOTHER_ID -out pairs.jsonl
gkg products mentions-scan -domain dental -source-prefix catalogues/ -out pairs.jsonl -summary scan.json
```

The scan reads chunks of done documents along with active `catalogue_code`,
`product_reference`, and `variant_sku` identifiers from every bound product
store. Variant SKUs belong to the owning product. If an owner's SKU also
appears as its own `catalogue_code`, the pair carries both sources. A domain
selector takes a domain slug and can narrow documents with a literal source
prefix. When the selection contains no documents, the command writes an empty
pairs file and prints a warning to stderr. A requested summary still records
the catalogue metadata and has an empty `documents` array. The scan is read-only.

The matcher checks whole windows of one to three tokens joined by spaces
or tabs on a single line. Tokens contain letters, combining marks, digits
and `.-_/+#`. It compares keys after NFKC normalization, uppercasing, and
removal of whitespace and those six punctuation characters. Eligible keys
contain only letters, combining marks and digits, and have at least five
runes with a letter and a digit, or at least seven digits. A key with any
other character, such as `:` or `(`, can never match and counts as
ineligible. Keys shared by multiple products across bound stores are
excluded.

The private JSONL file contains one row per product and chunk with product
and document metadata, matched keys and feature values, original byte
spans and text, token counts, a separator flag, and an excerpt. The optional
private JSON summary records the matcher revision, active release, store
watermarks, document and chunk hashes, match and eligibility counts, excluded
ambiguous keys, and differences between stored folds and matcher keys.
Each bound store is listed with its materialized `release_id` and `wiped_seq`,
including stores materialized on earlier releases. `identifier_products`
counts distinct products in the store with an active identifier observation.
`eligible_products` counts distinct products in the store with an eligible
key before ambiguity exclusion. `identifier_values`, `ineligible_values`, and
`divergence.count` each count distinct `(product id, feature, folded value)`
triples.

#### Catalogue mention parity

`mentions-parity` runs the same enriched product read as REST and MCP for
every product with a globally unambiguous key, including products with
zero frozen matches. Supply the two frozen scan files and their trusted
SHA-256 digests.

```sh
gkg products mentions-parity -summary scan.json -pairs pairs.jsonl \
  -summary-sha256 SUMMARY_SHA256 -pairs-sha256 PAIRS_SHA256 \
  -out parity.json -timeout 30m
```

Use a frozen dataset with zero in-flight documents and no concurrent
pushes. The command refuses mismatched digests. A frozen metadata mismatch
produces a FAIL report before the first product read. The command checks
the bound stores, document chunks and live identifier digest again after
reading. Changed state, a stored chunk hash that differs from the hash of
its text, or a timeout makes the gate fail. The command reports matching pair
and entry recall for the frozen documents, losses by partial status,
extras, entry strata including `variant_sku`, error and partial rates, and
cold and warm timings. The live identifier digest includes variant SKUs.
PASS requires zero enrichment errors and zero extras, at least 99% recall
for pairs and entries and for each entry stratum with at least 20 entries,
a partial rate of at most 10%, and end-to-end p95 at most 500 ms. Exit
codes are 0 for PASS, 1 for FAIL or refusal, and 2 for invalid CLI usage.
The report goes to stdout and `-out` additionally writes a private file.
The default timeout is 30 minutes.

## Domain administration

Schema v4 domain mutations run inside `gkg serve` through loopback-only admin
routes. They require the configured `GKG_API_KEY` bearer when set and are blocked
at the edge. Read commands connect directly to the configured graph:

```sh
gkg domain list
gkg domain show acme
gkg domain evaluate
# Run mutations inside the running gkg container, on the box using the same
# Compose project as the deployed stack:
docker compose exec gkg gkg domain rename acme "Acme-Max"
docker compose exec gkg gkg domain move document-id zorbo --op-id acme-move
docker compose exec gkg gkg domain merge acme zorbo --op-id acme-merge
docker compose exec gkg gkg domain undo --op-id acme-move
```

Run Compose from the deployment directory, or pass its existing project name
with `docker compose -p <project> exec …`. The CLI defaults to
`http://127.0.0.1:<port in server.addr>` inside the container (`:8080` in Compose).
`--server` overrides that URL. Host requests through the published loopback port
arrive from the Docker gateway and are refused with HTTP 403 `loopback_only`.
An unreachable serve returns exit 1.

Moves may create a valid new domain slug. Merges require existing domains and
remove the emptied source. Before any change, the operation checks every pending
member: `done` documents have extraction reset and queued again, while judge
verdict caches survive; `superseded` versions get only their domain properties
updated and stay terminal. Failed or in-flight documents cause HTTP 409
`not_done` listing their IDs, with nothing changed. Rename changes the display
name and ledger without resetting extraction or requeueing documents. It also
works on domains with product store bindings.

A product store binding blocks moving documents into or out of the domain,
merging, deleting the empty domain, and undoing a move involving it.
The binding counts even when the store has zero products. The admin API returns
HTTP 409 `domain_has_products` and the CLI exits 1. If an in-progress move,
merge or undo detects a binding, it records `incomplete` and keeps any committed
progress. After removing the empty store binding with
`gkg products unbind STORE`, retry the original request with the same operation ID.
Supply `--op-id` when starting a move or merge so you have the ID if it fails.

An operation interrupted after a committed move can partially progress: retry
the same request and `--op-id` to continue without resetting documents already
recorded in the ledger. A merge reports `incomplete` with `remaining` document
IDs if concurrent ingestion keeps its source nonempty; retry the merge with the
same `--op-id` to include those members. `completed` means every live reset was
queued and the merge source was removed. Undo requires live members to be `done`
again; superseded members are skipped and listed in `skipped`. It restores live
members' prior partitions through re-extraction under a new operation ID.

`list` includes completed document counts and the nearest other domain, averaging
the existing top-three similarity score over the source domain's profiles.
`show` includes its decision ledger. `evaluate` reports document-weighted
leave-one-out top-choice accuracy, auto-attach share and unseen-domain false-attach
share using stored profiles and configured domain thresholds; it calls no provider.

### Subdomains

Create a top-level domain, then create a child under it or link an existing
domain. Run these admin commands through the same loopback connection as
`domain rename`.

```sh
gkg domain create -domain norme-italiane -name "Norme italiane"
gkg domain create -domain codice-civile -name "Codice civile" -parent norme-italiane
gkg domain create -domain codice-penale -name "Codice penale"
gkg domain parent -domain codice-penale -parent norme-italiane
gkg domain parent -domain codice-penale -clear
```

`create` defaults the display name to the slug. A parent can have up to 100
children. A domain has at most one parent, and children cannot have children.
Create, link and clear write an operation ID and a decision ledger entry.
`GET /v1/domains` and `gkg domain show <slug>` expose `parent` and sorted
`children` where applicable. Document and product counts belong to each
listed domain.

New links require both domains to be free of product store bindings and
unfinished domain operations. A linked domain blocks move, merge and undo
with HTTP 409 `domain_linked`. Clear the links involving the affected domains,
run the operation, then relink domains that still exist. Rename, ingest,
refresh and document deletion work with links in place. Ingest still selects
one domain per document, so pass the child slug when targeting a child.

Reads: pass a parent slug to REST search or document listing, or to the MCP
`search`, `list_documents` or `status` tool, to include the parent and its
immediate subdomains. A child slug selects just that child. Results keep the
domain of the entity, chunk or document, and an omitted slug selects all
domains.

MCP `get_entity`, `traverse` and `get_chunks` also accept parent and child
slugs. Entity names are looked up separately in each member domain. For
entity views and traversal, the slug filters the starting entity, while
related entities and evidence follow their existing links. Chunk reads
include requested chunks and eligible neighbours within the selected domains.

Agent ask, streaming ask, structured answers, and MCP `ask` accept a parent
slug to read and cite passages from its subdomains. Product tools use the
exact request root by default. `find_products` and `get_product` can select
one member explicitly, and `list_features` uses the root.

### Schema migration

Use `gkg preflight` to check a deployment without writing to the graph or spool:
exit 0 means current or empty, 3 means a missing or invalid seed or an
unreadable `GKG_INGEST_STOPLIST_FILE`, and 10 means a v4 migration is ready. Existing documents require a schema-1 source-prefix seed
at `GKG_DOMAIN_SEED_FILE`; `detect-all` is available for development.
`gkg migrate --schema-only` assigns domains, clears derived data and requeues
documents without extracting them. `gkg serve` completes the re-extraction;
plain `gkg migrate` completes it synchronously. Unknown migrate flags fail with
exit 2. After a rebuild, run `gkg judge backfill --budget-calls N` with an
owner-approved budget to recover unjudged candidates.

### Rebuild the advisory entity fold index

Run `gkg fold rebuild` against a graph with the current extraction schema.
On the first run, pass `-exceptions FILE` or `-clear-exceptions`. Use
`-exceptions FILE` to replace the stored list and `-clear-exceptions` to empty
it. Later runs with neither flag reuse the stored list. The file takes one
exact entity key per line. Use qualified keys such as `@demo:zorbulo` on
graphs with domains. The command warns about exception keys absent from the graph.

With Compose, copy the file into the `gkg-data` volume and use its container path.

```sh
docker compose exec -T gkg mkdir -p /var/lib/gkg/fold
docker compose exec -T gkg sh -c 'umask 077; cat > /var/lib/gkg/fold/exceptions.txt' < exceptions.txt
docker compose exec gkg gkg fold rebuild -exceptions /var/lib/gkg/fold/exceptions.txt
```

The rebuild can run while the service is ingesting. It reports committed row
changes and the number of rows skipped for missing keys or IDs. Rerun after an
interruption or after running an older binary that can leave stale fold hints.
`gkg quality` shows the latest exception digest and rebuild status. The status
stays `running` after an interruption. A completed rebuild sets `complete` and
records its timestamp, counters and the key scopes used by fold name lookup.
Run a rebuild to populate scopes for older records. Records without a status
show `unknown`. Add `--fold-check` for a read-only count of missing or stale hints
among the rows the rebuild maintains. Rows skipped by the rebuild appear in
`rows_skipped`. The stale count requires matching fold versions. A version
mismatch reports that fold matching is off.

### Plan entity merges by fold

```sh
gkg merge-folds -plan -out merge-plan.jsonl
gkg merge-folds -plan -out demo-merge-plan.jsonl -domain demo -timeout 10m
```

Run this after a complete `gkg fold rebuild` with the current fold version.
The planner uses the rebuild's eligibility rule. An entity needs a non-empty
key and ID to be included in `entity_count`, the stale hint check or any group.
Other rows are counted in `skipped_rows`. The planner folds persisted names
using the stored exceptions. Document-scoped and vetoed entity keys are
excluded from groups. With `-domain SLUG`, the planner scans the key range
for the `@SLUG:` prefix. Only rows in that scope contribute to its counts.

The planner reads one graph snapshot in a single read transaction and holds
the whole plan in memory. It is intended for the current boxes with about
30,000 entities. Audit ID lookups can scan the graph when there is no
`RejectedFact(id)` index. `-timeout` limits the graph connection and planning
reads and defaults to `10m`.

The command creates a new private JSONL file with mode `0600` and refuses an
existing path. The header records the fold version, exception digest, entity
count, skipped rows and generation time. Each group identifies the canonical
key by stored mention count, with ties going to the smallest key. Members
include their distinct supporting documents, incoming and outgoing typed
edges by judge status, candidates, rejected facts and embedding presence.
Rewire counts each stored mention, typed edge, candidate or audit touching a
loser once per group. Candidate and audit ID checks report same-tuple
collapses and list different-tuple conflicts in `blocking`. The trailer's
`sha256` hashes the exact bytes of the header and group lines, including their
newlines.

Stdout reports group and member counts, type mismatches, blocking groups,
maximum and nearest-rank p95 rewire counts, stale hints and `skipped_rows`.
Exit `0` means the report was produced, including any blocking findings.
Exit `1` means an operational error. Exit `2` means invalid arguments or a
missing, outdated or incomplete fold record.

### Repair stored entity names

Run `gkg repair-names -dry-run` to preview the number of stored entity names
with removable edge markup. Run `gkg repair-names` to repair them in the
configured graph without re-extraction. The commands report `scanned=N` and
either `would_change=M` or `changed=M`. The repair updates the display name
and its lookup key only when the name still matches the one it read.
If repair fails partway through, the error includes the partial counts on
stderr. Rerunning the repair is safe and idempotent because it skips names
that are already clean.

### Repair stored document titles

Run `gkg repair-titles` to preview titles for documents with an empty or
missing title. The command checks the leading 8 KiB of stored chunks in
sequence for Markdown front matter and an early H1, then tries the stored
source's filename or URL slug. Run `gkg repair-titles -apply` to write the
derived titles and their origins in batches. The command leaves existing
titles alone and can be rerun after an interruption.

Use `-domain SLUG` to limit the scan to one domain. Add `-out FILE` to write
the proposed changes as JSONL records with `id`, `title`, and `title_source`.
The path must be new and the file is created with mode `0600`. With
`-apply -out FILE`, the command writes and closes the report, then scans for
empty titles again and applies the titles derived in that second pass.
Stdout prints the total scanned, counts by origin, and the unchanged count.
The repair updates title metadata without running extraction or judging.

### Repair stored section labels

Run `gkg repair-labels -dry-run` to count section-label mentions and their
dependent facts using stored chunk text and byte offsets. Run
`gkg repair-labels` to remove them. The repair uses each document's hygiene
preset allowlist and commits one chunk at a time. You can rerun it after an
interruption. It requires no extraction or judge calls.
Ingest and `repair-labels` check for code fences only within the current chunk,
so a short heading-shaped comment can be dropped if it starts a new chunk
inside a fenced block.

Run the sweep with ingestion idle, then run `gkg repair-labels -dry-run`
again for the same scope and expect `spans=0`. A server running an older
binary can recreate the labels if it re-extracts a repaired document.
The sweep skips documents with a status other than `done` and warns when it
skips a document because its hygiene preset could not be loaded. Check
`skipped_docs` alongside `spans` to see whether any documents with chunks
were skipped.

Use `-domain slug` to scan only documents in that domain. Add
`-report path` to write a private JSONL file with each matching span's entity,
rule and source line, capped at 200 bytes. The final record contains
`skipped_docs`, the number of distinct documents skipped. The path must be new. With
`-report`, apply writes the report before making graph changes.

The summary reports scanned chunks, matched spans by rule, confirmed and
other fact edges, candidates, rejected facts and entities removed. The dry-run
entity count and the report's `entity_removed` flag indicate that every
mention of the entity across the graph is selected for removal. Apply counts
entities actually collected after all their relationships are gone.
