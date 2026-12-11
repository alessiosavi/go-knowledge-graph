# gkg quickstart

Document → knowledge graph → agent queries in five minutes. `gkg` ingests
text, files (Markdown/txt/PDF) and URLs into Memgraph with full provenance,
and answers agent queries over MCP and REST.

## 1. Configuration

```sh
git clone https://github.com/alessiosavi/go-knowledge-graph && cd go-knowledge-graph
cp .env.example .env
# edit .env:
#   MEMGRAPH_PASSWORD=<generate one, e.g. openssl rand -hex 24>
#   provider keys for agent/embeddings, if enabled
```

Every knob is documented in `.env.example`; environment variables are the
`GKG_<SECTION>_<KEY>` form of `config.yaml` and override it.

## 2. Start the stack

```sh
make up
curl -s localhost:8080/healthz        # {"status":"ok"}
curl -s localhost:8080/readyz         # {"status":"ready"}
```

Requires Docker Compose ≥ 2.24.4; servers need Docker Engine ≥ 28.
The [AWS box workflow](deploy-aws.md) installs checksum-pinned Docker Engine
29.9.3, Compose 5.7.0 and buildx 0.38.2 on AL2023.
`make up` starts Memgraph, gkg, GLiNEREL and docling. Open
`http://127.0.0.1:8080/ui/` (or the configured `GKG_PORT`). All four host
ports bind to `127.0.0.1`; change `MEMGRAPH_PORT`, `GKG_PORT`, `SIDECAR_PORT`
or `DOCLING_PORT` in `.env` for port conflicts. `ENV_FILE=.env.other` selects
a different env file; `PROJECT=another-project` selects an isolated stack
and also needs an `ENV_FILE` with different `*_PORT` values to avoid port
conflicts with the existing stack.

Memgraph keeps its data in the `gkg_memgraph-data` volume. `make down`
preserves it; `make destroy CONFIRM=yes` permanently deletes it. `make smoke`
checks the running project's readiness, ingestion, search and deletion.

**Upgrade from an older `.env`:** existing `GKG_EXTRACTOR_MODE=openai` and
`GKG_CONVERTER_MODE=off` values override the new defaults, so gkg will not
use the sidecar/docling even though they start. Set them to `sidecar` and
`docling`, or delete the two lines to use the defaults.

**Host-run binaries:** the default sidecar and converter URLs use localhost
ports 8090 and 5001. Keep the stack up, configure URLs explicitly if its
host ports change, or set the extractor/converter modes explicitly for a
standalone setup. An unavailable model service fails ingestion without a
silent fallback. Leave the two URL overrides unset when sharing `.env`
between Compose and a host-run binary.

**Memory limits:** `deploy/docker-compose.yml` holds each service's
`mem_limit` and Memgraph's `--memory-limit` (MiB): 1.3 GiB / 768 MiB / 4.75 GiB /
6.5 GiB / 704 MiB for Memgraph/gkg/sidecar/docling/edge (14 GiB in total), sized from
measured peaks under concurrent ingestion, conversion (incl. a 101-page PDF)
and asks.
Raise a service's limit there if needed, retain host headroom, keep Memgraph's
internal budget below its container limit, then run `make up` to apply it.
`DOCLING_ENG_WORKERS` (default 2) and `DOCLING_NUM_THREADS` (default 4) tune
conversion concurrency.

### The edge (HTTPS, password, WAF)

`make up` also starts the **edge**: nginx with ModSecurity and the OWASP Core
Rule Set (paranoia level 1, blocking), the only service published beyond
loopback (`EDGE_BIND`, default `127.0.0.1`; the EC2 box sets `0.0.0.0`).

- **Password:** `make passwd LOGIN=<name>` reads a password from a prompt (or
  stdin) and stores its bcrypt hash in `deploy/edge/htpasswd` (untracked);
  `GENERATE=1` creates and prints a random one. `make up` refuses to start
  without it. Changing a password needs only `make passwd` + `make up`.
- **What is exposed:** the UI (`/ui/`, `/` redirects there), the REST routes
  the UI uses, the API reference (`/docs/`, Swagger UI and its spec) and
  `/mcp`. `/v1/cypher`, `/metrics`, `/readyz` and every other
  path or method are a 404 behind the password (use the `cypher` MCP tool or
  the loopback ports on the host). `/healthz` answers without a password.
  Paths carrying a percent-encoded `/`, `.` or `\` are refused with 400.
- **Upstream:** the edge replaces the client's `Authorization` with
  `GKG_API_KEY` (now required), so users never see gkg's key.
- **Limits:** files up to 20 MiB (form overhead included); JSON bodies
  (pasted text, MCP calls) up to 4 MiB at the edge — upload larger documents
  as files. Cross-site form posts are refused (CSRF guard). Per-IP rate limit
  20 requests/s with bursts of 80.
- **WAF:** `make waf-mode MODE=DetectionOnly` logs without blocking (use it
  first on a new deployment with real documents), `MODE=On` blocks (the
  default). Exclusions live in
  `deploy/edge/modsec/REQUEST-900-EXCLUSION-RULES-BEFORE-CRS.conf`, each scoped
  to one route and named fields.
- **Certificates:** locally a self-signed placeholder (browsers warn). On a
  public box with DNS pointing at it and port 80 open, `make cert`
  (`STAGING=1` for Let's Encrypt staging) issues for `EDGE_SERVER_NAME`;
  `make renew` (run twice a day by the box's timer) renews, installs only a
  changed certificate, reloads nginx, verifies the served certificate and
  exits non-zero below 14 days to expiry.
- **Acceptance:** `make edge-check` runs routing, auth, CSRF, limits,
  streaming, MCP, the attack battery (DetectionOnly then On), log hygiene and
  renewal against an isolated stack (also the CI `edge` job).

**Upgrade:** an existing `.env` needs `GKG_API_KEY` and a `make passwd` before
`make up`; set `EDGE_HTTP_PORT`/`EDGE_HTTPS_PORT` if 80/443 are taken.

## 3. Ingest and query

```sh
# a local markdown file
curl -s -F 'file=@notes.md' localhost:8080/v1/ingest
# → {"document_id":"9f2c…","noop":false}

# a URL
curl -s -H 'Content-Type: application/json' \
     -d '{"url":"https://en.wikipedia.org/wiki/Knowledge_graph"}' \
     localhost:8080/v1/ingest

# poll one document
curl -s localhost:8080/v1/documents/<id>/status

# search entities and chunks
curl -s -H 'Content-Type: application/json' \
     -d '{"query":"knowledge graph","kind":"auto"}' localhost:8080/v1/search

# one entity with evidenced facts
curl -s 'localhost:8080/v1/entities/<id-or-key>'

# guarded read-only Cypher
curl -s -H 'Content-Type: application/json' \
     -d '{"query":"MATCH (d:Document) RETURN d.id, d.status"}' localhost:8080/v1/cypher
```

The same data is browsable in the built-in viewer: open
`http://localhost:8080/ui/` for search, entity cards with evidence,
documents, ingest and a one-hop neighborhood graph — no extra service.

Entity and traversal reads show typed facts that meet the assert floor or that
the judge confirmed. Add `?include_low_confidence=true` to the entity URL or
`"include_low_confidence": true` to `POST /v1/traverse` to show all typed facts.
The viewer's **Include low-confidence facts** checkbox applies to both the entity
card and neighborhood. Use `confirmed_only` on either endpoint to show only
judge-confirmed typed facts at any confidence. It takes precedence over
`include_low_confidence` and `include_unverified` at every hop.

With confirmation enabled, unjudged and unclear facts stay as candidates, outside
the typed graph edges. The `hidden` response object counts unjudged and unclear
`FactCandidate` records and `RejectedFact` audits touching the viewed entity
(the start entity for traversal). Each distinct `(head_key, rel, tail_key)`
counts once per state, even when extracted from multiple chunks. The counts are
independent of read filters and exclude typed edges suppressed by `confirmed_only`
or the default low-confidence filter. The response omits `hidden` when all
three counts are zero.
The viewer renders these counts below the entity details.

To inspect candidates deliberately, set `facts.allow_unverified_reads: true`
(environment: `GKG_FACTS_ALLOW_UNVERIFIED_READS=true`), then request
`?include_unverified=true` on an entity URL or `"include_unverified":true` in the
traversal JSON. This adds candidates regardless of confidence, with
`unverified:true` and `judge:""` (unjudged) or `judge:"unclear"`. Rejected audits
remain hidden. By default the setting is false: the request is ignored and
`unverified_ignored:true` explains why. MCP's `get_entity` and `traverse` accept
the same flags and enforce the same setting; agent tools keep candidates hidden.

The same submissions work from the CLI without HTTP:

```sh
docker compose --env-file .env -f deploy/docker-compose.yml exec gkg \
  gkg ingest /dev/stdin <<'EOF'
Ada Lovelace wrote the first algorithm.
EOF
```

Label presets in `labels/` are mounted at `/labels` in compose:

- `general`: broad default for mixed content.
- `documentation`: integration guides, runbooks, READMEs and design documents.
- `code`: source code, pull requests and diffs.
- `mail`: administrative and marketing mail, including invoices and orders.
- `meeting`: meeting notes and transcripts, with decisions, actions and risks.
- `demo`: demo scripts, recordings and product feedback.
- `news`: people, organizations, places and events in news articles.

Select one per submission in the UI's Labels field or send `labels` in JSON
or multipart form data:

```sh
curl -s -F 'file=@runbook.md' -F 'labels=documentation' localhost:8080/v1/ingest
curl -s -H 'Content-Type: application/json' \
  -d '{"text":"...","labels":"mail"}' localhost:8080/v1/ingest
```

Leaving Labels empty uses `general`; the picker also accepts custom preset
names from `labels.presets_dir` (`GKG_LABELS_PRESETS_DIR`). Stored types use
each label's snake name; its optional `text` provides wording for the sidecar.
Mail amounts and dates, and meeting dates, are scoped to each document.
Presets affect future extractions. Each use-case preset's thresholds are tuned
on its synthetic golden set in `eval/golden/<preset>.jsonl` (`general` keeps
the starting values and uses `sample.jsonl`); see USAGE.md for re-tuning.

Re-ingesting unchanged content is a no-op (`"noop":true`); changed content
creates a new version and supersedes the old one.

gkg cleans extracted text before hashing and chunking, including long dot
leaders and word order around certain PDF bullet glyphs. Resubmit the
original input under the same source identity to refresh older chunks.
A queued URL from before text cleaning may fail with
`source content changed` if its spool entry is missing. See the
[ingest guide](../USAGE.md#1-ingest-knowledge) for resubmission details.

### Rebuild existing documents (loopback only)

Schema v4 assigns domains and retains name profiles before clearing derived
extraction data and requeueing documents from stored chunks. Existing documents
require `GKG_DOMAIN_SEED_FILE=<path>` pointing to a schema-1 source-prefix seed
that covers every live document; for local development, use
`GKG_DOMAIN_SEED_FILE=detect-all` for deterministic detection instead.
`gkg preflight` checks the marker and seed without writing or opening the spool
(exit 0 for current/empty, 3 for a missing or invalid seed or an unreadable
stoplist overlay, 10 for a ready migration).
`gkg migrate --schema-only` migrates without invoking the extractor; `serve`
re-extracts the queued documents after startup. After re-extraction, run
`gkg judge backfill --budget-calls N` with an owner-approved budget to judge
candidates left unjudged by an interrupted verification pass.

`POST /v1/admin/rebuild` removes extraction results and re-queues completed
(`done`) documents. It re-extracts and re-judges from **stored chunk text**,
without fetching, converting or re-chunking the source. Judge verdicts are
cached by the exact request (fact, confidence, evidence sentence, document
title, judge model and prompt version) and survive the rebuild, so an
unchanged fact is not judged twice; a new judge model or prompt version
asks again. Hits need a deterministic extractor such as the default
`sidecar`: an extractor whose confidence scores vary from run to run
(`openai`) changes the request and pays the judge again. Documents and chunk
text are preserved; old facts, mentions and rejected-fact audits are removed,
and orphan entities are collected. Busy documents are skipped and reported.

On a shared box, get the **owner's go at that time**, after their ingest is
finished and the queue is empty. Deploy the extraction fixes and matching
presets together before running one rebuild. This destructive operator route
is absent from the edge allowlist; call the host's loopback port using the
internal `GKG_API_KEY` bearer (not the edge login):

```sh
curl --fail-with-body -sS http://localhost:8080/v1/admin/rebuild \
  -H "Authorization: Bearer $GKG_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{}'
# → {"queued":2,"busy":[]}
```

Omit `document_id` (or use an empty string) for every done document; add
`"document_id":"<id>"` to rebuild only one. Omit `labels` to keep each
existing preset, or choose an installed preset. An unknown or invalid preset (the requested one, or a
target's stored preset when `labels` is omitted) returns 400 before any
document changes; an unknown document returns 404; a selected
document that is not done returns 409. A 202 reports the queued count and
busy IDs (documents being processed at that moment); poll document status
until `done` or `failed` and retry the busy IDs when idle. In a bulk run,
documents that stop being done meanwhile (re-ingested, superseded, deleted)
are skipped and not listed. Bulk resets commit per document: a later store error can leave
earlier documents reset and queued; inspect statuses before retrying.

## 4. Connect an agent (MCP)

The service is an MCP server over stdio (`gkg mcp`) and streamable HTTP
(`http://localhost:8080/mcp`). Configuration examples for OpenCode and
Claude Desktop are in [agent-setup.md](agent-setup.md); the tool set is
`ingest`, `status`, `search`, `get_entity`, `get_chunks`, `traverse`, `list_documents`,
`cypher`, `get_product`, `find_products`, and `list_features`. When
`GKG_AGENT_ENABLED=true`, MCP also exposes `ask` for
natural-language questions. Set `include_evidence: true` to add tool evidence
within the 32 KiB MCP result budget. REST ask responses include the full tool
results, except the product tools: `get_product`, `find_products` and
`list_features` return results trimmed to the agent's 32 KB budget, which
report what they omitted.

## 5. Local, fully-offline extraction

The GLiNEREL sidecar starts with `make up`; `sidecar` is the default
extractor mode. Weights are baked into the image (runtime
`HF_HUB_OFFLINE=1`, no network).

Select the checkpoint at **image build time** with `GLINEREL_MODEL` in
`.env` (`314m` default, `72m` smaller/faster; both resolve to the
`VAGOsolutions/SauerkrautLM-GLiNEREL-*` repositories). After changing it:

```sh
make build S=sidecar && make up
```

To run without either model service on CI or a laptop:

```sh
make up LIGHT=1
```

Light mode uses mock extraction and disables conversion; neither model
service is built or pulled. Set `GKG_LIGHT_EXTRACTOR_MODE=openai` and the
OpenAI-compatible extractor settings to use an LLM instead. Include
`LIGHT=1` with subsequent stack commands for that setup.

Any other Hugging Face repository id is passed through verbatim, pinned to
a commit: set `GLINEREL_MODEL_REVISION` to its full 40-hex commit SHA (the
two built-in checkpoints carry their own pins; without a SHA the build stops
with an error naming the variable). The
checkpoint must be loadable by the bundled `glinerel-fast` runtime (the
GLiNEREL config contract). The gliner2.5 family (Apache-2.0) is the planned
fully-free local alternative but **cannot be loaded by the pinned runtime
yet** — that swap is a v0.1 item. For a free extraction path in v0, run any
model behind an OpenAI-compatible endpoint and use
`GKG_EXTRACTOR_MODE=openai` against it.

Non-Latin scripts and mixed-language documents (e.g. Italian) go through
the same pipeline; both enrichment quantities are covered by the manual
acceptance check (`scripts/acceptance.sh` prints it as a SKIP).

## 6. Optional: embeddings and the judge

Two embedding providers feed the entity-vector search leg:

```sh
# OpenAI-compatible /embeddings (default provider)
GKG_EMBEDDER_ENABLED=true
GKG_EMBEDDER_API_KEY=<key>

# asymmetric embeddings service (document and query Function URLs, 768d)
GKG_EMBEDDER_ENABLED=true
GKG_EMBEDDER_PROVIDER=furls
# the endpoints and the shared secret live in .env (never committed):
#   EMBED_QUERY_FURL=<embed_query Function URL>
#   EMBED_PRODUCT_FURL=<embed_product Function URL>
#   EMBED_API_KEY=<shared secret>
#   EMBED_BATCH_SIZE=16   (optional: entries per request; chunks run in
#                          parallel and merge in order; service max 128)
```

The `furls` provider embeds documents at ingest (`embed_product`) and queries
at search (`embed_query`) — the service applies its own asymmetric prompt
packing, and the shared secret travels in the `x-api-key` header. Startup
fails fast when an endpoint or the secret is missing, or when
`GKG_EMBEDDER_MODEL` is set to anything but the service's allowlisted model
(`gemini-embedding-2`; leave it empty to default).

**Switching embedding spaces** (e.g. OpenAI → furls) needs a manual reset:
the store can only hold one space per index, and both spaces here are 768d,
so the switch is invisible to Memgraph. Clear the old vectors and rebuild:

```cypher
MATCH (e:Entity) WHERE e.embedding IS NOT NULL REMOVE e.embedding;
DROP VECTOR INDEX entity_vec;
```

then re-ingest; unchanged documents need an explicit forced re-submission
(`"force":true` on the REST submission or the MCP `ingest` tool). At startup
gkg records the active space and logs a prominent warning when it differs
from the stored one — if you see that warning, run the migration above
first.

```sh
# online fact verification (real key; off by default)
GKG_JUDGE_MODE=low-confidence      # off | low-confidence | sample | all
GKG_JUDGE_API_KEY=<key>
```

With embeddings on, entity search fuses the text index with vector hits;
without them search is text-only. The judge verifies facts after extraction
against their evidence sentence and removes refuted ones with an audit
trail.

### Vertex AI on Compute Engine

The example uses the global route and the Compute Engine VM's attached default
service account. Replace `YOUR_PROJECT_ID` in all three places with the approved
project. Keep the judge and agent API keys empty. The judge uses temperature 0,
a 512-token cap, and the default reasoning effort. Agent settings for Gemini
use the provider's default reasoning effort unless the ask selects one.

```yaml
gcp:
  credentials: metadata
  route:
    host: aiplatform.googleapis.com
    project: YOUR_PROJECT_ID
    location: global
judge:
  auth: gcp
  base_url: https://aiplatform.googleapis.com/v1/projects/YOUR_PROJECT_ID/locations/global/endpoints/openapi
  api_key: ""
  model: google/gemini-3.5-flash-lite
  mode: low-confidence
  temperature: 0
  max_tokens: 512
agent:
  enabled: false
  auth: gcp
  base_url: https://aiplatform.googleapis.com/v1/projects/YOUR_PROJECT_ID/locations/global/endpoints/openapi
  api_key: ""
  model: google/gemini-3.5-flash-lite
  max_tokens: 2048
  reasoning_efforts: [minimal, low, high]
```

The example leaves the agent disabled; set `enabled: true` to serve asks.
Tool turns pass Gemini thought signatures (`extra_content`) through unchanged.
See [provider configuration](../USAGE.md#judge-and-agent-provider-configuration)
for environment overrides and failure classes.

### Gemini API key (any host)

The agent can also reach Gemini through Google's OpenAI-compatible endpoint
with an API key. This route needs no Google identity on the host, so it works
on AWS and other machines with the default static auth. Restrict the key to the
Generative Language API, keep it with the other provider keys in the box
secrets, and take it from a project with billing enabled (paid tier).

```dotenv
GKG_AGENT_ENABLED=true
GKG_AGENT_BASE_URL=https://generativelanguage.googleapis.com/v1beta/openai
GKG_AGENT_API_KEY=<key>
GKG_AGENT_MODEL=gemini-3.5-flash-lite
GKG_AGENT_MAX_TOKENS=2048
GKG_AGENT_REASONING_EFFORTS=minimal,low,high
```

The judge keeps its own `GKG_JUDGE_*` settings, so the agent and the judge
can use different providers. `gkg eval-agent --arm GM` still requires
`agent.auth: gcp`, so paired agent evaluations use the Vertex route.

Set `GKG_AGENT_MAX_CALLS_PER_STEP` (`agent.max_calls_per_step`, default 16,
valid integers 1–32) to cap calls per tool-requesting model turn. For
`POST /v1/agent/responses`, `GKG_AGENT_ANSWER_MAX_PRODUCTS`
(`agent.answer_max_products`, default 10, valid integers 1–10) caps product
cards. The request's optional `max_products` can lower that limit. The web
UI's **Answer settings** also accepts a system prompt and a per-request tool
call limit. See [Ask the graph](../USAGE.md#4-ask-the-graph-in-ui-agent).

`POST /v1/agent/answer` is deprecated since 2026-12-11. Use
`POST /v1/agent/responses`. E4 will remove `/v1/agent/answer` after seven
consecutive days without a recorded call on any gkg box.

### Deferred judging of typed edges

Set `GKG_JUDGE_STORE_INPUTS=true` on the service to enable deferred judging
of typed edges. It defaults to false and is incompatible with
`GKG_FACTS_REQUIRE_CONFIRMATION=true`.

| `GKG_JUDGE_MODE` | Online selection | `STORE_INPUTS=false` | `STORE_INPUTS=true` |
| --- | --- | --- | --- |
| `off` | None | No typed-edge backfill | All new typed edges can be backfilled |
| `low-confidence` | Below the verify floor | No typed-edge backfill | Skipped edges and failures can be backfilled |
| `sample` | Deterministic sample | No typed-edge backfill | Skipped edges and failures can be backfilled |
| `all` | All facts | No typed-edge backfill | Failed judgments can be backfilled |

Only typed edges written with the setting enabled have a request to replay.
An explicit rebuild can regenerate older edges by re-extracting their chunks
and replacing existing facts and rejection audits. Edge backfill requires the
document to be `done`.

The judge honours `Retry-After` and uses jittered backoff when the header is
missing or invalid. It allows up to six retries and caps total retry waits at
three minutes per fact. Each attempt can take up to the 120-second HTTP
timeout. Budgets count provider attempts including retries. Cache hits use no
attempts. If a verdict reached the cache before an interruption, the same
request and model can reuse it on the next run.

HTTP 401, 403, 404, 405, 415, 429, and 5xx, along with network errors and
timeouts, stop the run with `stopped_provider=true` when attempts for the
request are exhausted. The edge stays pending. Exit `2` means a permanent
authentication failure and exit `3` means another provider stop. The run logs
row-specific errors such as HTTP 400, an undecodable response, or an unknown
verdict and continues.

Run backfill in the service container to share the online judge configuration
and verdict cache.

```sh
docker compose --env-file .env -f deploy/docker-compose.yml exec -T gkg gkg judge backfill --edges --budget-calls 120
```

For nightly runs, place these example units in `/etc/systemd/system/` and
replace the working directory, environment file and budget with your deployment
values.

```ini
# gkg-edge-backfill.service
[Unit]
Description=Judge pending gkg typed edges

[Service]
Type=oneshot
WorkingDirectory=/opt/gkg
ExecStart=/usr/bin/docker compose --env-file .env -f deploy/docker-compose.yml exec -T gkg gkg judge backfill --edges --budget-calls 120
```

```ini
# gkg-edge-backfill.timer
[Unit]
Description=Run gkg edge backfill nightly

[Timer]
OnCalendar=*-*-* 02:00:00
Persistent=true

[Install]
WantedBy=timers.target
```

Enable it with `sudo systemctl enable --now gkg-edge-backfill.timer`. For a
quiescent validity repair, stop the timer with
`sudo systemctl stop gkg-edge-backfill.timer`. Let any active service run
finish and check `systemctl status gkg-edge-backfill.service`. Check for manual
backfill processes with `docker compose --env-file .env -f deploy/docker-compose.yml top gkg`
from the deployment project. Verify no live `judge-backfill` lease remains before
`repair-validity -classify`. Keep the timer stopped until the post-apply
decision. Edge backfill excludes active rejudge and validity-apply leases.
Pending opted-in edges remain in both catalogs, and validity-deferred edges
with stored input can be backfilled after the repair window. Rejudge
before-images include the stored requests.

`GKG_FACTS_REQUIRE_CONFIRMATION=true` (`facts.require_confirmation`, default
`false`) requires `GKG_JUDGE_MODE=all`; other judge modes fail config loading
with `facts.require_confirmation needs judge.mode=all`. Once schema v4 writes
are enabled, extracted facts remain `FactCandidate` nodes until the judge
confirms them. Confirmation creates the typed edge atomically; unclear or
failed judgments leave a candidate, and refutations create a `RejectedFact`
audit. Entity facts and traversal therefore expose only confirmed edges in
this mode; co-mentions still come from mentions. Before schema v4, extraction
keeps writing typed edges directly, as with the default setting.

Use `gkg judge backfill --limit 100 --budget-calls 120` without `--edges` to
judge pending candidates, including those left on `done` documents by
interrupted verification. `--budget-calls` must be greater than zero. Missing
or invalid budgets exit 2 with usage.
Cache hits consume no provider attempts; retries count against the budget.
`--domain <slug>` restricts candidates and `--force` takes over the backfill lease.
For a manually labelled precision audit, run
`gkg judge audit --sample 200 --seed 1 --out audit.jsonl`, label the rows
`ok|wrong|noise|skip`, then `gkg judge audit --score audit.jsonl` offline.
Only typed edges with `judge='confirmed'` enter the audit population, so a
deployment without confirmation yields an empty or partial population.
Scoring with no scored rows prints `no scored rows` and exits 2.
See the [usage guide](../USAGE.md#judge-backfill-and-audit) for recovery and sampling details.

`GKG_FACTS_ALLOW_UNVERIFIED_READS` (`facts.allow_unverified_reads`, default
`false`) gates explicit candidate reads: when true, REST and MCP honour
`include_unverified=true` and return candidates marked as unverified; when
false the parameter is ignored and the response sets `unverified_ignored`.
The agent never requests candidates.

### Product attribute meaning search

Product imports maintain stored attribute texts. To enable query-mode
`find_products`, configure the FURLs Gemini Embedding 2 provider at 768
dimensions, set `GKG_PRODUCT_TEXT_SEARCH=on`, and redeploy so the serving
process receives the new environment. The `gkg serve` worker checks or creates
the `text_vec` index and backfills missing vectors as ingest load allows.
`GKG_PRODUCT_TEXT_EMBED=pause` pauses the worker. Query mode defaults to a
1,500 ms budget including embedding (`GKG_PRODUCT_TEXT_SEARCH_TIMEOUT`) and a
0.72 cosine similarity floor (`GKG_PRODUCT_TEXT_FLOOR`).
In the ask agent's `search` with `kind=auto`, the meaning search budget
defaults to 300 ms (`GKG_PRODUCT_TEXT_AUTO_TIMEOUT`), starts after the regular
and title searches, and includes any remaining embedding wait.
Set `agent.search_products` or `GKG_AGENT_SEARCH_PRODUCTS` to cap product hits
in mixed results (default 3, valid integers 1–20). Product hits can fill at
most half the requested result limit. With `GKG_PRODUCT_TEXT_SEARCH=on`, both
agent prompt modes also ask for a `kind=product` search with `limit=10` and the
shopper's whole description in their language, alongside keyword searches.

For an existing store, take a backup and materialize texts from the unchanged
authoritative snapshot. Run the import in the serving environment with a
snapshot sequence above both `snapshot_seq` and `seen_seq`.

```bash
gkg products import -store "$store" -release "$release" -snapshot-seq "$seq" \
  -texts-only "$records"
```

If `-texts-only` refuses, get a fresh authoritative export before continuing.
Check the import report's `text_action` and `text_count`, then wait for the
`gkg_product_text_pending` metric to reach zero. Smoke test a query in each
supported catalogue language and a feature-mode call. To roll back query mode
and the worker, set `GKG_PRODUCT_TEXT_SEARCH=off` and redeploy.

```bash
curl -fsS "$BASE/v1/products/search" -H 'Content-Type: application/json' \
  -d '{"query":"ceramic implant abutment","limit":10}'
```

MCP and the ask agent accept the same `query` argument on `find_products`.
Meaning hits are candidates. Use `get_product` with `with_texts: true` and the
matched `text_keys` to read the stored text. In REST, pass `with_texts=true`
and repeat `text_keys` for each requested key. Use feature mode for exact
values and numeric bounds. See the [meaning search limits](known-limitations.md#product-attribute-meaning-search).

## 7. High-quality document ingestion (docling)

[docling-serve](https://github.com/docling-project/docling-serve) starts
with `make up` and `docling` is the default converter mode. Its CPU image
includes model weights and converts scanned PDFs and DOCX/PPTX/XLSX
to clean markdown for the ingestion pipeline. Use `LIGHT=1` to run without
it.

Images are converted by default (`GKG_CONVERTER_IMAGES=true`). Every request
uses Tesseract OCR (`GKG_CONVERTER_OCR_ENGINE=tesseract`) in English
(`GKG_CONVERTER_OCR_LANG=eng`); the docling image ships English OCR data only,
so Italian accents can be misread. Keep the language explicit: the tesseract
preset's own default list includes models the image lacks, and docling then
fails every OCR conversion. The engine and languages are configurable for a
docling image that ships other engines or language data.

Images larger than 12.5 megapixels are refused from their headers before they
reach docling. Downscale them, or raise `GKG_CONVERTER_MAX_IMAGE_MP` only on a
larger-memory machine after measuring peak usage with concurrent conversions.
PNG, JPEG, GIF, BMP, WEBP and TIFF dimensions are checked; unsupported or
corrupt image headers are refused. HEIC/AVIF must be exported as PNG or JPEG.
Transparent PNGs are flattened onto white, one at a time, before conversion.
Figures in all converted documents use image placeholders instead of embedded
base64 payloads. Set `GKG_CONVERTER_IMAGES=false` to refuse all image uploads
while continuing to convert PDF and Office documents.

With `GKG_CONVERTER_MODE=docling`, PDF and Office inputs are
converted by the sidecar instead of the best-effort pure-Go PDF path. The
sidecar publishes loopback `127.0.0.1:5001`, so host-run builds use
the default `GKG_CONVERTER_URL` (`http://localhost:5001`) (compose defaults to
`http://docling:5001`). Set `DOCLING_API_KEY` in `.env` to require the
`X-Api-Key` header on the sidecar. A conversion failure fails the document
with the converter's reason — there is no silent fallback.
Conversion runs inside the ingest request. Once conversion succeeds, REST
returns HTTP 202 for a new submission queued for processing.

- `GKG_CONVERTER_TIMEOUT_S` (`converter.timeout_s` in YAML) limits gkg's HTTP
  request to docling. Unset or 0 uses 300 seconds.
- `GKG_CONVERTER_SYNC_WAIT_S` (`converter.sync_wait_s`) tells gkg how long
  docling waits synchronously. Unset or 0 uses `max(10, HTTP timeout - 20)`
  seconds. With conversion enabled, the wait must be at least 6 seconds and
  below the HTTP timeout.
  Compose gives `DOCLING_MAX_SYNC_WAIT` precedence and uses the same value
  for gkg and docling. When setting `GKG_ENV_FILE` directly, pass the same
  file to `docker compose --env-file` to apply its sync wait to both services.
  For separately managed docling, match its `DOCLING_SERVE_MAX_SYNC_WAIT`.
- `GKG_CONVERTER_DOCUMENT_TIMEOUT_S` (`converter.document_timeout_s`) sets the
  per-document processing budget. Unset or 0 uses
  `max(1, sync wait - max(30, sync wait / 10))` seconds with integer division.
  With conversion enabled, the effective budget must be at least 1 second
  and at least 5 seconds below the sync wait. In Compose, set it in gkg's
  service env file (`GKG_ENV_FILE`, default `.env`). The default HTTP timeout,
  sync wait and document budget are 300, 280 and 250 seconds respectively.

Split slow scans and catalogues when ingest returns `400 conversion_timeout`.
An upstream 504 or a deadline in gkg's converter client returns
`504 converter_timeout` and omits `Retry-After`. The converter may still be
processing the file. Retry once it is idle or split the file.

OCR uses the `ocr_preset` field
(`GKG_CONVERTER_OCR_ENGINE`, default `tesseract`) and one `ocr_lang` field per
language (`GKG_CONVERTER_OCR_LANG`, default `eng`); conversion errors are
reported with docling's error messages.

## 8. Evaluation

```sh
docker compose --env-file .env -f deploy/docker-compose.yml run --rm --no-deps \
  -v "$PWD/eval:/eval" gkg eval --golden /eval/golden/sample.jsonl --provider mock
```

(The container's entrypoint is already `gkg`: `run` appends the command to
it, while `exec` takes a full command — hence `exec gkg gkg ingest …` vs
`run … gkg eval …`.)
`--no-deps` keeps model services stopped: golden and sweep evaluation never
open the graph. `gkg eval -replay` reads the graph's extraction schema
marker and calls the sidecar, so it needs Memgraph and the sidecar running
(use `exec` on the running stack instead of `run --no-deps`).

Real extraction numbers need a configured provider/key (or the sidecar);
`--sweep 'entity=0.2:0.8:0.1 relation=0.1:0.6:0.1'` (one quoted argument)
searches confidence floors, and `--out report` writes `report.md` +
`report.json` — mount a writable directory for that, e.g.
`-v "$PWD:/work" -w /work`.

## 9. Health, metrics, acceptance

- `GET /healthz` (liveness), `GET /readyz` (Memgraph connectivity),
  `GET /metrics` (Prometheus) — all exempt from the optional API key
  (`GKG_API_KEY`).
- End-to-end acceptance: `scripts/acceptance.sh` (compose mode by default;
  `ACCEPTANCE_MODE=local GKG_MEMGRAPH_URI=…` for an existing Memgraph, which
  is the CI mode). Compose acceptance uses an isolated light stack and
  ports 17687/18080/18090/15001 by default; `ACCEPTANCE_FULL=1` includes
  model services, and `ACCEPTANCE_MEMGRAPH_PORT`, `ACCEPTANCE_GKG_PORT`,
  `ACCEPTANCE_SIDECAR_PORT`, `ACCEPTANCE_DOCLING_PORT` override those ports.

## Troubleshooting

- **Auth failures / `Unauthenticated`**: the `MEMGRAPH_USER` /
  `MEMGRAPH_PASSWORD` in `.env` must match between the memgraph and gkg
  services (compose wires both).
- **Port 7687 already used** (e.g. another Neo4j/Memgraph): set
  `MEMGRAPH_PORT=17687` in `.env`; the port is only for host access.
- **PDFs without text in light mode**: the pure-Go path has no OCR; see
  [known-limitations.md](known-limitations.md).

## License notes

Code is BUSL-1.1 (see LICENSE). The default sidecar model (GLiNEREL) and Memgraph carry
their own licenses — see the table in the [README](../README.md#license).

### Read one domain

Use the search/ask domain pickers in `/ui/` (default: all), or pass a `domain`
slug in the JSON body of `/v1/search` or `/v1/agent/ask`. Ask returns JSON
by default. Use `POST /v1/agent/ask` with `Accept: text/event-stream` for live
progress. The legacy `POST /v1/agent/ask/stream` route has been deprecated since
2026-12-11 (gkg E1) and will be removed after seven consecutive days without
recorded calls on every gkg box.
`GET /v1/domains` lists `{id, name, documents, products, products_bound}` with done-document and product counts.
`GET /v1/documents?domain=zorbo` filters documents before the page limit.
Search hits, document list/detail responses, entity views, related entity
references in facts, co-mentions, and traversal nodes carry `domain`.
The built-in ask agent also scopes product lookup, product search and feature
discovery. Product search inherits the ask domain and rejects a conflicting
argument. Out-of-domain product lookups return the unknown-product error.
Feature discovery uses keys from stores bound to the ask domain.
MCP read tools accept the same optional scope; see [agent setup](agent-setup.md#domain-scope).
`gkg eval-retrieval --questions questions.json --domain zorbo` scopes search,
gold and null checks; per-question `domain` is used without the flag.
