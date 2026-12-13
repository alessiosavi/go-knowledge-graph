# Evidence retrieval and release measurements

## User journeys

The core transaction is a scoped question followed by a supported answer or
a clarification. A reader can ask about a phrase, a product, a specification
or a chain of relationships. A follow-up can refer to an earlier card. Only
a current, authorized record can establish its details. A shopper can
disambiguate a suggestion by providing a brand, category or code.

Integrators use the existing Ask, SSE, Answer, Responses and MCP contracts.
The same reasoning loop validates the final content before emitting a delta or
rendering cards. Cancellation uses the request context. A partial optional
search retains completed results. The reader can retry with a narrower question
or give context. Ordinary answer formatting and marker recovery remain available.
Private evidence sections support excerpts, identities, catalogue fields,
agreement and two-edge chains. The renderer quotes passages for explanations.
It cannot establish arbitrary entailment in a free-form draft. A JSON fallback
can retain a single caller key or use an answer field. Arbitrary caller-defined
schemas are unverified on the fallback path.

Operators can check channel timing, reuse, partial reads, matcher budgets and
verification decisions in debug logs. Existing request observations cover
instruction digests, tool calls, model usage and completion. Support can use
request identifiers to trace a clarification. Readers re-enter through the
same API. No new account, human escalation, administrative override, payment,
notification, retention, export or deletion surface is needed for these
read-only requests. Existing identity, domain authorization, conversation
retention, catalogue publication and document lifecycle still apply. The
request ledger is in memory. Cancellation or completion ends its lifetime.
No extra model call, persistent user vocabulary, data migration or new
deployment option is required.

## Following up without a selected card

An explicit English or Italian request such as “Products with silver pulse”
or “Prodotti con impulso argento” asks for the whole feature. A shared pair
like “products with” cannot establish it. The fallback shows the matching
sentence, omits overlapping copies and explains when no opened item could
be verified. A proposed product must still pass the ordinary scope, visibility,
coverage and ambiguity checks. Its title or a released, nonconflicting field
must match the requested expression. Numeric values and variants are excluded
from automatic field matching.

The UI sends bounded inline history. Stored Responses replay can supply the
same last pair of turns. When a short reply repeats an option from the
server's clarification, the independent search combines the prior expression
and that reply. The result requires both in a fresh sentence or matching
product context. History supplies no factual support. A new question,
selected card, reset, or unavailable history can prevent this resolution.
A compacted summary alone cannot restore the pair. The product evidence log
records the ask ID, counts, proposal format, follow-up and incomplete flags
under the existing agent log policy. It contains no question or draft text.

When validation would replace an ordinary Structured draft with passages,
a request matching one complete, opened title can retain its card. Matching
ignores case and outer whitespace, preserves model punctuation and excludes
variants and duplicate visible owners. Only the identity is rendered.
This recovery skips custom caller instructions, incomplete searches, clipped
tool output and private proposals. A description of a need alone does not
prove that any semantically similar item satisfies it.

## Boundaries and failure modes

- A coordinator belongs to one request, scope and embedding provider. It
  shares an embedding by query and independent reads by effective query,
  window and retrieval settings. Catalogue evidence has its own ranking.
  The first independent passage search uses the question or its resolved
  follow-up. A directly opened card for a named product or a single
  revalidated reference includes independent passages in the same tool
  result. A search already scheduled in the same or a prior round supplies
  coverage under its own date window. Conversation history cannot supply
  a new attribute. The same independent read accompanies feature and
  meaning searches. A single complete result for a released identifier
  can establish the code asked about. A partial page, conflicting field,
  or similarity hit cannot. The product still needs a visible open.
- Rank complete normalized expressions over nearby ordered words, then
  contextual and fused matches. A shared multiword span can nominate an
  excerpt in a longer question. It cannot verify a product association.
  Three contexts share 4 KiB inside the 32 KiB tool limit. Duplicate
  excerpts keep origin metadata while it fits. A removed round, oversized
  tool result or code outside the returned text cannot supply a new card.
- Entity, document and catalogue snapshots retain their existing canonical
  identifiers. The default empty `GKG_FACTS_EVIDENCE_MODE` disables graph
  reads across agent and standalone search. The chain fixtures use
  `graph_two_hop` explicitly. Expansion rechecks domain, eligibility and date.
  It explores up to three anchors, five seed chunks, 200 edges and two hops.
  A verified chain cites both confirmed directed edges. A shared target
  requires an explicitly reversed second traversal. Co-mentions provide leads.
- A title or code hit can survive optional spelling failure. A suggestion
  requires a visible open and independent confirmation. Catalogue-only
  fields require an exact released value and unit without conflict. An
  ambiguous expression cannot be resolved by a repeated semantic hit.
  See [name discovery](name-discovery.md) for limits and replay inputs.
- The ordinary prose compatibility path still relies on the model for
  non-numerical assertions outside the private proposal and ambiguity
  checks. Clarification can suppress useful recommendations. The synthetic
  label scores below cannot settle this trade-off for a real model.

## Measurements on the change from 329ec7d

All measurements are local. The frozen catalogue and logs are private.
Only synthetic examples are committed. Model requests use scripted adapters.

| Measure | Observed |
|---|---|
| Two-context Italian regression | Both modes expose the two distinct excerpts and withhold the unrelated product, ratio and ISO assertion |
| Frozen four positions | 888/946 available, including up to one separate suggestion after three ordinary hits |
| Four ordinary positions | 691/946 with embedded whole-title retrieval, 690/946 in the original experiment |
| Frozen intrusions | 13/40 generic queries and 7/273 logged searches, zero labelled fits displaced |
| Frozen top matches | Zero top-one, top-three or exact losses in the replay |
| Public passage fixture | Recall@10 1.0000, MRR 0.9375 over 12 questions, 83 chunks |
| Directed graph fixture | 8/8 two-hop pairs |
| Extra verification model turns | Zero on scripted journeys |

The independent judge received the synthetic questions and shuffled sources
without answer keys. It returned source indices and minimal supporting spans.
The fixture has 350 questions in English and Italian in two synthetic domains.
The name matcher was adjusted after an initial run exposed missing whole titles
inside sentences. Treat this first set as regression evidence. The separate confirmation set
below was labelled after the implementation was frozen for scoring.

| Group | Questions | Fully supported selections | Supported references / returned |
|---|---:|---:|---:|
| Terminology | 100 | 100 | 100/100 |
| Approximate names | 100 | 50 | 50/50 |
| Ordinary products | 100 | 100 | 100/100 |
| Two-hop | 50 | 50 | 100/100 |

The scripted proposer tries every returned candidate, including decoys. The
judge's labels are read for scoring after selection. The validator emitted
350 supported references across 300 questions. The remaining 50 approximate
questions lacked the intended suggestion under the half-query threshold.
This is a test of the validator with a simulated proposer. Precision and
answer rates with a real generation model remain unknown.

### Blind confirmation at cffdc50

A separate synthetic trial used 350 new English and Italian questions in
two domains. It has disjoint record IDs (10000 through 10349), product names
and source texts. The judge saw the questions and shuffled candidates before
scoring, with no predictions or answer key. A Go test overlay changed only the
fixture path and ID range. The labelled input stays outside the development
fixtures, with SHA-256 `5a17b96b1cb79b54d7898dc827f78b0a71a4c43f265ddbe9f05812c785604f9b`.

| Group | Fully supported selections | Supported references / returned |
|---|---:|---:|
| Terminology | 95/100 | 95/95 |
| Approximate names | 66/100 | 66/66 |
| Ordinary products | 100/100 | 100/100 |
| Two-hop | 25/50 | 50/50 |

The scripted proposer yielded 311 supported citations on 286 questions.
The other 64 had no supported selection. Passage retrieval placed a supporting
source first on 72/150 baseline trials and 150/150 treatment trials, with
all supporting sources in the first three in both arms. Family bootstrap
intervals for first-support improvement were +53 to +73 percentage points
for terminology and +18 to +42 for two-hop. A relevant first passage alone
cannot establish the second edge. These measurements do not establish the
accuracy of a deployed generation model.

### Name index

The comparison uses identical snapshots and scoring. Bytes are allocated
lookup array capacity, excluding shared postings, headers and the Go runtime.
The scale experiment repeats titles with numeric suffixes. It is a stress test
of common labels. Each arm times the first 500 queries separately.

| Products | Matcher | Build ms | Array bytes | Lookup p95 ms | Partial |
|---:|---|---:|---:|---:|---:|
| 1,327 | Deletion | 11.05 | 659,344 | 0.031 | 0/500 |
| 1,327 | Trie | 3.90 | 229,376 | 0.153 | 0/500 |
| 13,270 | Deletion | 46.84 | 1,463,688 | 0.146 | 0/500 |
| 13,270 | Trie | 31.68 | 294,912 | 0.207 | 0/500 |
| 132,700 | Deletion | 96.93 | 0 | 1.378 | 500/500 |
| 132,700 | Trie | 98.26 | 0 | 1.354 | 500/500 |

Both methods recovered 888 targets. The trie is used for its lower construction
cost and memory at 1× and 10×. At 100× the compact fallback and frequency cap
left no fuzzy accelerator. Title and identifier reads remain available. Full
approximate coverage at this scale is an open issue.

### Follow-up measurements against 594f781

The frequency pass now counts distinct rows before allocating postings.
Under pressure the index retries with two-word spans, then single words.
In the same 132,700-row stress workload the trie kept 46,174 terms eligible
for edit matching, up from zero. It built in 195 ms, with a 19,648,232-byte
index estimate against the 32 MiB cap. Lookup p95 was 0.931 ms. All 500
queries still reported partial coverage because longer spans were omitted.
The 1× and 10× samples reported zero partial results. The 946-query replay
retained 888 targets with no top-one, top-three or exact losses.

The local HTTP benchmark alternated four blocks per revision, each with
120 observations per group. It includes a loopback scripted model. The
new implementation reuses the four encoded tool lists and avoids duplicate
question normalization. Each group uses 480 observations per revision.

| Group | Deployed p95 µs | Updated p95 µs |
|---|---:|---:|
| Answer | 2082 | 1853 |
| Structured | 2030 | 1680 |
| Follow-up | 2109 | 1735 |
| Exact | 2056 | 1696 |
| Approximate | 2085 | 1681 |
| Terminology | 2188 | 1812 |

These timings measure local overhead. They do not predict hosted model
latency. The bilingual scripted holdout retained 311 supported citations
on 286 of 350 questions. The two-turn HTTP tests cover clarification with
and without storage, losing an unrelated result and retaining a verified
product. Live paired quality remains unmeasured.

### Terminology experiment

TestPairedEvidenceHoldout rotates base, coordinator and derived reranking
over identical two- or three-source sets. First-support hits improved from
85/150 to 150/150. Paired family bootstrap intervals with 2,000 resamples
were +38 to +60 points for terminology and +20 to +46 for two-hop first
support. All arms covered all required sources at three positions. Tiny
candidate pools make that measure easy to saturate. Derived reranking added
no first-support gain and increased retrieval p95 from 40.9 to 55.6 µs in
the measured run. The immutable phrase experiment stays offline. There is
no ingestion worker or serving dependency.

### End-to-end timing

The first paired local run rotated baseline and treatment in ABBA order.
Each cell contains 60 handler requests after warm-up, with identical loopback
model replies and in-memory records. The test measures handler overhead.
The simulated catalogue returns fixed candidates and the scripted model
asks for clarification. Those times exclude production index and model
latencies. No blank or failed HTTP answers occurred.

| Group | Baseline p95 µs | Treatment p95 µs | Change |
|---|---:|---:|---:|
| Answer | 1,087 | 1,214 | +11.7% |
| Structured | 988 | 1,321 | +33.7% |
| Follow-up | 967 | 1,068 | +10.4% |
| Exact | 871 | 908 | +4.2% |
| Approximate | 1,013 | 1,036 | +2.3% |
| Terminology | 1,095 | 1,211 | +10.6% |

Structured missed the +20% limit in this run. The second ceiling is
+600 ms. Keep release blocked pending matched latency and model-quality
evidence. No deployment or paid model evaluation is part of this run.

## Reproduction and reversibility

Run these commands sequentially. For integration set GKG_TEST_MEMGRAPH_URI
to an isolated disposable Memgraph 3.15.0 instance. The tests replace data.

```sh
memcap 4G -- go test -p 1 ./internal/search ./internal/agent ./internal/graph ./internal/reteval -count=1
memcap 4G -- go test -race -p 1 ./internal/search ./internal/agent -count=1
memcap 4G -- node --test internal/webui/jstest/answer.test.mjs
memcap 4G -- go test -p 1 ./... -count=1
memcap 4G -- go test -p 1 ./internal/agent ./internal/graph ./internal/reteval -count=1 -v -run 'TestIndependentClaimHoldout|TestIndependentCatalogueHoldout|TestPairedEvidenceHoldout'
GKG_SCRIPTED_LATENCY=1 memcap 4G -- go test -p 1 ./internal/agent -count=1 -v -run '^TestScriptedRetrievalLatency$'
```

Use a Go test overlay to supply the same retrieval_latency_test.go file at
the comparison revision. Pool the two batches per arm by group and take
nearest-rank p95. See the [catalogue instructions](name-discovery.md)
for replay and scale controls. Roll back changes in dependency order through
reviewed code changes. No stored key, schema or identifier migration is needed.
