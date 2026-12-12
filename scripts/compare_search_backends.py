"""Run disposable local catalogue probes. See docs/search-backends.md."""
import argparse
import contextlib
import http.client
import json
import math
import re
import secrets
import subprocess
import time
import urllib.parse

TYPESENSE = "typesense/typesense@sha256:316b7e71c21f7e5e5caa8daa150e1b3f2be8c876081ee1f77bc2d92cd7f137d0"
NEO4J = "neo4j@sha256:7dbd307cc8f35d6a061cf71659d3d8f783c3db9e8c2f5bb9d54f77921931952a"


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True).strip()


@contextlib.contextmanager
def local_service(port, args):
    container = docker("run", "-d", "--rm", "--pull=never", "--memory=1344m",
                       "--cpus=2", "-p", f"127.0.0.1::{port}", *args)
    try:
        mapped = docker("port", container, str(port)).split(":")[-1]
        yield http.client.HTTPConnection("127.0.0.1", int(mapped), timeout=10)
    finally:
        subprocess.run(["docker", "stop", "-t", "5", container], check=False,
                       stdout=subprocess.DEVNULL)


def request(conn, path, body=None, key=None):
    headers = {"Accept": "application/json", "Content-Type": "application/json"}
    if key:
        headers["X-TYPESENSE-API-KEY"] = key
    if isinstance(body, str):
        headers["Content-Type"] = "text/plain"
        payload = body.encode()
    else:
        payload = None if body is None else json.dumps(body).encode()
    conn.request("GET" if body is None else "POST", path, payload, headers)
    response = conn.getresponse()
    raw = response.read()
    if response.status >= 400:
        raise RuntimeError(f"HTTP {response.status} on {path.split('?')[0]}")
    if isinstance(body, str):
        return [json.loads(row) for row in raw.splitlines()]
    return json.loads(raw)


def ready(conn, path):
    for _ in range(90):
        try:
            request(conn, path)
            return
        except (OSError, RuntimeError, ValueError, http.client.HTTPException):
            conn.close()
            time.sleep(1)
    raise RuntimeError("local service did not start")


@contextlib.contextmanager
def typesense(products):
    key = secrets.token_hex(16)
    with local_service(8108, [TYPESENSE, "--data-dir=/tmp", "--api-key=" + key,
                              "--enable-search-analytics=false"]) as conn:
        ready(conn, "/health")
        fields = [{"name": field, "type": "string"} for field in ("title", "brand")]
        request(conn, "/collections", {"name": "catalogue", "fields": fields,
                                       "token_separators": ["-"]}, key)
        path = "/collections/catalogue/documents/"
        rows = request(conn, path + "import", "\n".join(map(json.dumps, products)), key)
        if len(rows) != len(products) or not all(row["success"] for row in rows):
            raise RuntimeError("incomplete import")

        def search(query):
            params = urllib.parse.urlencode(dict(q=query, query_by="title,brand",
                                                  num_typos=2, split_join_tokens="always",
                                                  prefix="false", per_page=20, include_fields="id"))
            return [hit["document"]["id"] for hit in
                    request(conn, path + "search?" + params, key=key)["hits"]]
        yield search


@contextlib.contextmanager
def neo4j(products):
    args = ["-e", "NEO4J_AUTH=none", "-e", "NEO4J_server_memory_heap_initial__size=256m",
            "-e", "NEO4J_server_memory_heap_max__size=512m",
            "-e", "NEO4J_server_memory_pagecache_size=128m", NEO4J]
    with local_service(7474, args) as conn:
        ready(conn, "/")

        def run(statement, **parameters):
            data = request(conn, "/db/neo4j/query/v2", dict(statement=statement, parameters=parameters))
            if data.get("errors"):
                raise RuntimeError(data["errors"][0]["code"])
            return data.get("data", {}).get("values", [])

        run("UNWIND $rows AS row CREATE (p:Product) SET p=row", rows=products)
        run("CREATE FULLTEXT INDEX catalogue FOR (p:Product) ON EACH [p.title,p.brand]")
        run("CALL db.awaitIndexes(60)")
        # Verify the setup writes from a fresh auto-commit query before timing.
        if run("MATCH (p:Product) RETURN count(p)") != [[len(products)]]:
            raise RuntimeError("incomplete graph import")

        def search(query):
            tokens = re.findall(r"[^\W_]+", query.lower())
            terms = [t + ("~2" if len(t) >= 8 else "~1" if len(t) >= 5 else "")
                     for t in tokens]
            if not terms:
                return []
            rows = run("CALL db.index.fulltext.queryNodes('catalogue',$q) YIELD node,score "
                       "RETURN node.id ORDER BY score DESC, node.id LIMIT 20", q=" ".join(terms))
            return [row[0] for row in rows]
        yield search


def evaluate(adapter, products, test):
    with adapter(products) as search:
        for row in test[:10]:
            search(row["query"])
        times, ranks = [], []
        for row in test:
            start = time.perf_counter_ns()
            ids = search(row["query"])
            times.append((time.perf_counter_ns() - start) // 1000)
            ranks.append(next((i for i, pid in enumerate(ids, 1) if pid in row["gold"]), 21))
        times.sort()
        return dict(backend=adapter.__name__, n=len(test), products=len(products),
                    hits={k: sum(r <= k for r in ranks) for k in (1, 3, 10)},
                    latency_us={p: times[math.ceil(p * len(times) / 100) - 1]
                                for p in (50, 95, 99)})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("catalogue", type=argparse.FileType("r"))
    parser.add_argument("queries", type=argparse.FileType("r"))
    parser.add_argument("--backend", choices=("neo4j", "typesense", "both"), default="both")
    args = parser.parse_args()
    products = [{k: row[k] for k in ("id", "title", "brand")} for row in map(json.loads, args.catalogue)]
    queries = list(map(json.loads, args.queries))
    dev = {pid for r in queries if r.get("split") == "dev" for pid in r["gold"]}
    test = [r for r in queries if r.get("split") == "test" and not r.get("gen_matched")
            and r["gold"] and dev.isdisjoint(r["gold"])]
    if not test or not products:
        parser.error("empty catalogue or disjoint test set")
    for adapter in (typesense, neo4j):
        if args.backend in ("both", adapter.__name__):
            print(json.dumps(evaluate(adapter, products, test)), flush=True)


if __name__ == "__main__":
    main()
