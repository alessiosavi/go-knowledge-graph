# Catalogue search backend comparison

Keep the existing graph and evaluate spelling candidates in its read snapshot.
The strongest case for a separate search service is a catalogue that no longer
fits the snapshot budgets. It would also require a second copy of product
identity, domain bindings, variant ownership and release state. A stale copy
can return the wrong product even when spelling retrieval succeeds.

## Reproduction

The local probe runs one temporary container at a time with 2 CPUs and 1,344
MiB. Pull the pinned ARM64 images listed in `scripts/compare_search_backends.py`
before running. Use an isolated development Docker host. Each container
publishes an ephemeral port on loopback. The graph probe uses no authentication
and the search probe uses a random key. Use a single-domain evaluation export
with no sensitive data. The script creates no persistent bind mounts.

```sh
memcap 4G -- python3 scripts/compare_search_backends.py catalogue.jsonl testset.jsonl
```

Catalogue rows require `id`, `title` and `brand`. Test rows use `query`, `gold`
(an array of acceptable IDs), `split` (dev or test) and `gen_matched`. The
probe excludes generated matches and all test rows sharing gold IDs with dev.
It warms the first ten queries then measures the entire set, including those
ten, as sequential HTTP requests over a persistent connection. Each backend can return up to 20 IDs per query.

## Results

The local replay contained 1,327 products and 946 disjoint test queries. Hit
counts measure any acceptable ID. Timings are microseconds.

| Retrieval | Hit@1 | Hit@3 | Hit@10 | p50 | p95 | p99 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Typesense 29.0 | 753 | 762 | 767 | 578 | 785 | 896 |
| Neo4j Community 2026.10.1 | 702 | 723 | 740 | 5,829 | 10,450 | 23,169 |

Typesense used [typo correction and token splitting](https://typesense.org/docs/29.0/api/search.html)
on title and brand with prefixes off. Neo4j used [full-text search](https://neo4j.com/docs/cypher-manual/current/indexes/semantic-indexes/full-text-indexes/)
with one edit at five characters and two at eight. The pinned Neo4j image
accepted data and schema writes via `POST /db/neo4j/query/v2` in the replay
(exit 0). The [Query API reference](https://neo4j.com/docs/query-api/current/query/)
documents write and schema query types. The probe checks the count in a
separate request and waits for indexes before timing.

For a reproducible check without the private export, use a temporary directory
to supply a single test row. Expect one hit at each cutoff.

```sh
probe=$(mktemp -d)
printf '%s\n' '{"id":"1","title":"Lunaris Kit","brand":"Orbelux"}' > "$probe/catalogue.jsonl"
printf '%s\n' '{"query":"Lunaris","gold":["1"],"split":"test"}' > "$probe/testset.jsonl"
memcap 4G -- python3 scripts/compare_search_backends.py "$probe/catalogue.jsonl" "$probe/testset.jsonl" --backend neo4j
```

Both probes test lexical retrieval. Neither includes vectors, application policy,
multi-hop retrieval, account isolation, ingestion lag or concurrent writes.

For context, the application replay on the same queries found 611 at rank one
and 686 in the top three using title and frozen semantic results. Adding name
verification raised those counts to 799 and 842. This comparison includes
extra retrieval inputs and tuning on these examples. The in-memory p95 of
170 µs excludes HTTP, embedding and database time. A fair service replacement
trial would give each candidate the same semantic inputs, time the full
request and use fresh labels.

## Deployment decision

No migration. In the first month monitor wrong citations, exact losses, index
caps, cold build time, resident memory and p95 in each locale. At 10× traffic
or catalogue size, repeat with real concurrency, a second tenant, deletions and
release flips. The extra search service is worth reconsidering if bounded
local indexes stop covering the catalogue or a paired trial wins on both
precision and end-to-end latency. A graph change would additionally need
transaction, vector, scope, backup and recovery parity. An independent shadow
index keyed by existing IDs would let operators discard the experiment without
rewriting production identities.
