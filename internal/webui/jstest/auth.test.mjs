import assert from "node:assert/strict";
import { resolveObjectURL } from "node:buffer";
import { setImmediate } from "node:timers/promises";
import test from "node:test";
import { html, keyStore, page, savedKey } from "./page.mjs";

for (const stream of [false, true]) {
  for (const basic of [true, false]) {
    test(`${stream ? "stream" : "REST"} 401 ${basic ? "with Basic challenge clears stale bearer" : "without challenge prompts for bearer"}`, async () => {
      const p = await page();
      const path = stream ? "/v1/agent/ask" : "/v1/documents";
      p.reject(path, basic ? 'Basic realm="gkg"' : null);
      p.elements.get("ask-input").value = "synthetic question";
      const before = p.requests.length;
      await p.fire(stream ? "ask-form" : "docs-refresh", stream ? "submit" : "click");
      assert.equal(p.requests[before].headers.Authorization, `Bearer ${savedKey}`);
      assert.equal(p.elements.get("auth-bar").hidden, basic);
      if (basic) {
        assert.equal(p.storage.has(keyStore), false, "stale key must be removed");
        assert.match(p.elements.get("status").textContent, /reload.*sign in/i);
        assert.equal(p.elements.get("auth-forget").hidden, true);
      } else {
        assert.equal(p.storage.get(keyStore), savedKey);
        assert.match(p.elements.get("status").textContent, /API key required/);
      }
      assert.equal(p.requests.filter((r) => r.path === "/v1/agent/ask").length, stream ? 1 : 0);
      await p.fire("docs-refresh", "click");
      assert.equal(p.requests.at(-1).headers.Authorization, basic ? undefined : `Bearer ${savedKey}`);
    });
  }
}

test("forget saved key removes storage and bearer and hides its button", async () => {
  const p = await page();
  assert.ok(p.elements.has("auth-forget"), "missing #auth-forget");
  assert.equal(p.elements.get("auth-forget").hidden, false);
  await p.fire("auth-forget", "click");
  assert.equal(p.storage.has(keyStore), false);
  assert.equal(p.elements.get("auth-forget").hidden, true);
  await p.fire("docs-refresh", "click");
  assert.equal(p.requests.at(-1).headers.Authorization, undefined);
});

test("fresh page sends no bearer and saving a key reveals the forget button", async () => {
  const p = await page("");
  assert.ok(p.requests.length >= 2, "startup probes must run");
  for (const request of p.requests) assert.equal(request.headers.Authorization, undefined);
  assert.ok(p.elements.has("auth-forget"), "missing #auth-forget");
  assert.equal(p.elements.get("auth-forget").hidden, true);
  p.elements.get("auth-key").value = savedKey;
  await p.fire("auth-save", "click");
  assert.equal(p.storage.get(keyStore), savedKey);
  assert.equal(p.elements.get("auth-forget").hidden, false);
  assert.equal(p.requests.at(-1).headers.Authorization, `Bearer ${savedKey}`);
});

for (const challenge of [undefined, 'Basic realm="gkg"']) {
  test(`an obsolete status 401 cannot override sign-in (${challenge ? "Basic" : "bearer"})`, async () => {
    let reply;
    const startup = new Promise((resolve) => { reply = resolve; });
    const p = await page(savedKey, () => startup, () => new Response(null, { status: 401 }));
    assert.equal(p.elements.get("auth-bar").hidden, false);
    p.replies.set("/v1/agent/status", { enabled: true, answer: true, ask_context: true });
    p.replies.set("/v1/domains", []);
    p.elements.get("auth-key").value = "replacement-key";
    await p.fire("auth-save", "click");
    const headers = challenge ? { "WWW-Authenticate": challenge } : {};
    reply(new Response(null, { status: 401, headers }));
    await setImmediate();
    assert.deepEqual({
      panelHidden: p.elements.get("ask-panel").hidden,
      authHidden: p.elements.get("auth-bar").hidden,
      key: p.storage.get(keyStore),
    }, { panelHidden: false, authHidden: true, key: "replacement-key" });
  });
}

test("an obsolete status body cannot enable context after a newer probe", async () => {
  let reply;
  const body = new Promise((resolve) => { reply = resolve; });
  const p = await page(savedKey, () => ({ status: 200, ok: true, json: () => body }));
  p.replies.set("/v1/agent/status", { enabled: true, answer: true });
  p.elements.get("auth-key").value = "replacement-key";
  await p.fire("auth-save", "click");
  reply({ enabled: true, answer: true, ask_context: true });
  await setImmediate();
  p.replies.set("/v1/agent/ask", { answer: "Text answer." });
  p.elements.get("ask-input").value = "First question.";
  await p.fire("ask-form", "submit");
  p.elements.get("ask-input").value = "Second question.";
  await p.fire("ask-form", "submit");
  assert.deepEqual(JSON.parse(p.requests.at(-1).body), { question: "Second question.", domain: "" });
});

async function selectEntity(p) {
  p.replies.set("/v1/search", { hits: [{ kind: "entity", id: "zorbo", title: "Zorbo" }] });
  p.replies.set("/v1/entities/zorbo", { id: "zorbo", name: "Zorbo", hidden: { unclear: 1, unjudged: 2, rejected: 1 } });
  p.replies.set("/v1/entities/zorbo?include_low_confidence=true", { id: "zorbo", name: "Zorbo" });
  p.elements.get("search-input").value = "Zorbo";
  await p.fire("search-form", "submit");
  p.elements.get("results").children[0].dispatch("click");
  await setImmediate();
}

test("entity and neighborhood requests omit low confidence by default", async () => {
  const p = await page();
  await selectEntity(p);
  const entity = p.requests.find((r) => r.path.startsWith("/v1/entities/"));
  assert.equal(entity.path, "/v1/entities/zorbo");
  const traversal = p.requests.find((r) => r.path === "/v1/traverse");
  assert.equal(Object.hasOwn(JSON.parse(traversal.body), "include_low_confidence"), false);
});

test("low confidence checkbox reloads entity and neighborhood with opt-in", async () => {
  const p = await page();
  await selectEntity(p);
  const checkbox = p.elements.get("include-low-confidence");
  assert.ok(checkbox, "missing low-confidence checkbox");
  assert.equal(checkbox.checked, false);
  checkbox.checked = true;
  await p.fire("include-low-confidence", "change");
  assert.ok(p.requests.some((r) => r.path === "/v1/entities/zorbo?include_low_confidence=true"));
  assert.equal(JSON.parse(p.requests.filter((r) => r.path === "/v1/traverse").at(-1).body).include_low_confidence, true);
  checkbox.checked = false;
  await p.fire("include-low-confidence", "change");
  assert.equal(p.requests.filter((r) => r.path.startsWith("/v1/entities/")).at(-1).path, "/v1/entities/zorbo");
  assert.equal(Object.hasOwn(JSON.parse(p.requests.at(-1).body), "include_low_confidence"), false);
});

test("entity card explains hidden facts by state", async () => {
  const p = await page();
  await selectEntity(p);
  assert.ok(p.elements.get("entity").children.some((e) => e.textContent === "Hidden: 1 unclear, 2 unjudged, 1 rejected facts"));
});

test("domain keys are hidden like document keys", async () => {
 const p=await page();
 p.replies.set("/v1/search",{hits:[{kind:"entity",id:"acme",title:"Acme"}]});
 p.replies.set("/v1/entities/acme",{id:"acme",name:"Acme",key:"@a:acme"});
 p.elements.get("search-input").value="Acme";
 await p.fire("search-form","submit");
 p.elements.get("results").children[0].dispatch("click");
 await setImmediate();
 const texts=(e)=>[e.textContent,...e.children.flatMap(texts)].join(" ");
 assert.equal(texts(p.elements.get("entity" )).includes("@a:acme"),false);
});

test("domain pickers scope search, JSON ask and streaming ask", async () => {
  for (const stream of [false, true]) {
    const p = await page(savedKey, { enabled: true, stream });
    assert.ok(p.requests.some((r) => r.path === "/v1/domains"));
    p.elements.get("search-domain").value = "a";
    p.elements.get("search-input").value = "Quillon";
    await p.fire("search-form", "submit");
    assert.equal(JSON.parse(p.requests.find((r) => r.path === "/v1/search").body).domain, "a");
    p.elements.get("ask-domain").value = "b";
    p.elements.get("ask-input").value = "Quillon?";
    if (stream) {
      p.replies.set("/v1/agent/ask", () => new Response(frame("done", { answer: "Quillon" }), {
        headers: { "Content-Type": "text/event-stream" },
      }));
    }
    await p.fire("ask-form", "submit");
    const asks = p.requests.filter((r) => r.path.startsWith("/v1/agent/ask"));
    assert.equal(asks.length, 1);
    assert.equal(asks[0].path, "/v1/agent/ask");
    assert.equal(asks[0].headers.Accept, stream ? "text/event-stream" : "application/json");
    assert.equal(JSON.parse(asks[0].body).domain, "b");
  }
});

test("ask renders product and search evidence titles with graph IDs under Raw data", async () => {
  const p = await page(savedKey, { enabled: true, stream: false });
  p.elements.get("ask-input").value = "Find a product";
  p.replies.set("/v1/agent/ask", { evidence: [
    { tool: "find_products", label: "Finding products", result: { hits: [{ product: { id: "p-1", title: "Blue Widget" } }] } },
    { tool: "search", label: "Searching the catalogue: Widget", result: { hits: [{ kind: "entity", id: "e-1", title: "Widget Maker", snippet: "A manufacturer" }] } },
  ] });
  await p.fire("ask-form", "submit");
  const [products, search] = p.elements.get("ask-evidence").children;
  assert.equal(products.children[1].textContent, "Blue Widget");
  const raw = products.children[2];
  assert.equal(raw.tag, "details");
  raw.open = true;
  raw.dispatch("toggle");
  assert.match(raw.children[1].textContent, /p-1/);
  assert.equal(search.children[1].children[0].tag, "a");
  assert.equal(search.children[1].children[0].textContent, "Widget Maker");
});

test("ask summarizes product and feature results and retains their raw data", async () => {
  const p = await page(savedKey, { enabled: true, stream: false });
  p.elements.get("ask-input").value = "Show product details and feature IDs";
  const detail = { id: "p-1", title: "Blue Widget", features: [], features_omitted: 2 };
  const listing = { active_release_id: "r1", features: [{ id: "color", stores: ["example.test"] }] };
  p.replies.set("/v1/agent/ask", { evidence: [
    { tool: "get_product", label: "Reading a product", result: detail },
    { tool: "list_features", label: "Listing features", result: listing },
  ] });
  await p.fire("ask-form", "submit");
  const [product, features] = p.elements.get("ask-evidence").children;
  assert.equal(product.children[1].textContent, "Blue Widget");
  assert.equal(features.children[1].textContent, "1 feature");
  for (const row of [product, features]) {
    row.children[2].open = true;
    row.children[2].dispatch("toggle");
  }
  assert.deepEqual(JSON.parse(product.children[2].children[1].textContent).result, detail);
  assert.deepEqual(JSON.parse(features.children[2].children[1].textContent).result, listing);
});

const markdown = "# Résumé\n\n| Key | Value |\n| --- | --- |\n| α | β |\n\n```go\nfmt.Println(\"🌱\")\n```\n";
const capabilities = { top_k: true, reasoning_efforts: ["none", "high", "max"] };
const frame = (name, data) => "event: " + name + "\ndata: " + JSON.stringify(data) + "\n\n";

for (const stream of [false, true]) {
  test(`${stream ? "stream" : "JSON"} downloads exact final Markdown and clears it on the next ask`, async () => {
    const p = await page(savedKey, { enabled: true, stream, generation: capabilities });
    const get = (id) => p.elements.get(id);
    const download = get("ask-download");
    const path = "/v1/agent/ask";
    assert.ok(download.hidden);
    assert.match(html, /id="ask-download" download="gkg-answer\.md"/);
    assert.deepEqual(get("ask-reasoning").children.map((option) => option.value), ["", "none", "high", "max"]);
    get("ask-input").value = "First?";
    get("ask-temperature").value = "0";
    get("ask-top-p").value = "0";
    get("ask-top-k").value = "8";
    get("ask-reasoning").value = "none";
    const complete = { answer: markdown };
    if (stream) {
      let finish;
      const body = new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode(frame("delta", { text: markdown })));
          finish = () => {
            controller.enqueue(new TextEncoder().encode(frame("done", complete)));
            controller.close();
          };
        },
      });
      p.replies.set(path, () => new Response(body, { headers: { "Content-Type": "text/event-stream" } }));
      await p.fire("ask-form", "submit");
      assert.ok(download.hidden);
      assert.equal(get("ask-answer").children.length, 0);
      finish();
      await setImmediate();
    } else {
      p.replies.set(path, complete);
      await p.fire("ask-form", "submit");
    }
    assert.equal(download.hidden, false);
    const url = download.href;
    const before = p.requests.length;
    const file = resolveObjectURL(url);
    assert.equal(file.type, "text/markdown;charset=utf-8");
    assert.deepEqual(Buffer.from(await file.arrayBuffer()), Buffer.from(markdown));
    assert.equal(p.requests.length, before);
    get("ask-input").value = "Second?";
    p.replies.set(path, () => ({ ok: false, status: 400, json: async () => ({ detail: "invalid setting" }) }));
    await p.fire("ask-form", "submit");
    assert.ok(download.hidden);
    assert.equal(download.href, undefined);
    assert.equal(resolveObjectURL(url), undefined);
    assert.match(get("ask-status").textContent, /invalid setting/);
    const asks = p.requests.filter((r) => r.path.startsWith("/v1/agent/ask"));
    assert.equal(asks.length, 2);
    for (const ask of asks) {
      assert.deepEqual(JSON.parse(ask.body).generation, { temperature: 0, top_p: 0, top_k: 8, reasoning_effort: "none" });
    }
  });
}

test("uses page defaults and omits unavailable controls", async () => {
  const p = await page(savedKey, { enabled: true, stream: false, generation: { top_k: false, reasoning_efforts: [] } });
  const get = (id) => p.elements.get(id);
  assert.equal(get("ask-settings").hidden, false);
  assert.equal(get("ask-top-k").disabled, true);
  assert.equal(get("ask-top-k-note").hidden, false);
  assert.equal(get("ask-reasoning").disabled, true);
  get("ask-input").value = "Q";
  get("ask-top-k").value = "5";
  await p.fire("ask-form", "submit");
  assert.deepEqual(JSON.parse(p.requests.at(-1).body), { question: "Q", domain: "" });
});

test("stream transport failure waits for an explicit new submission", async () => {
  const p = await page(savedKey, { enabled: true, stream: true, generation: capabilities });
  const get = (id) => p.elements.get(id);
  get("ask-input").value = "Q";
  get("ask-temperature").value = "0.8";
  p.replies.set("/v1/agent/ask", () => {
    get("ask-temperature").value = "1.2";
    throw new TypeError("stream disconnected");
  });
  await p.fire("ask-form", "submit");
  let asks = p.requests.filter((r) => r.path.startsWith("/v1/agent/ask"));
  assert.equal(asks.length, 1);
  assert.deepEqual(JSON.parse(asks[0].body).generation, { temperature: 0.8 });
  assert.match(get("ask-status").textContent, /stream disconnected/);
  assert.equal(get("ask-submit").disabled, false);
  p.replies.set("/v1/agent/ask", () => new Response(frame("done", { answer: "retry answer" }), {
    headers: { "Content-Type": "text/event-stream" },
  }));
  await p.fire("ask-form", "submit");
  asks = p.requests.filter((r) => r.path.startsWith("/v1/agent/ask"));
  assert.equal(asks.length, 2);
  assert.deepEqual(JSON.parse(asks[1].body).generation, { temperature: 1.2 });
  assert.match(get("ask-answer").children[0].textContent, /retry answer/);
});

for (const [name, stream, type, body, failure] of [
  ["premature SSE EOF", true, "text/event-stream", frame("status", { label: "Working" }), /ended early/],
  ["JSON sent to SSE", true, "application/json", '{"answer":"wrong representation"}', /expected text\/event-stream/],
  ["SSE sent to JSON", false, "text/event-stream", frame("done", { answer: "wrong representation" }), /expected application\/json/],
]) {
  test(name + " is surfaced after one ask", async () => {
    const p = await page(savedKey, { enabled: true, stream });
    p.elements.get("ask-input").value = "Q";
    p.replies.set("/v1/agent/ask", () => new Response(body, { headers: { "Content-Type": type } }));
    await p.fire("ask-form", "submit");
    assert.equal(p.requests.filter((r) => r.method === "POST").length, 1);
    assert.match(p.elements.get("ask-status").textContent, failure);
    assert.equal(p.elements.get("ask-submit").disabled, false);
  });
}

test("text mode chooses JSON before dispatch when the browser lacks streaming", async () => {
  const p = await page(savedKey, { enabled: true, stream: true }, undefined, false);
  p.elements.get("ask-input").value = "Q";
  p.replies.set("/v1/agent/ask", { answer: "JSON answer" });
  await p.fire("ask-form", "submit");
  const asks = p.requests.filter((r) => r.method === "POST");
  assert.equal(asks.length, 1);
  assert.equal(asks[0].headers.Accept, "application/json");
  assert.equal(p.elements.get("ask-answer").children[0].textContent, "JSON answer");
});

for (const kind of ["auth_permanent", "auth_transient"]) {
  test(`stream ${kind} is terminal and does not fall back to the JSON ask`, async () => {
    const p = await page(savedKey, { enabled: true, stream: true, generation: capabilities });
    p.elements.get("ask-input").value = "Q";
    p.replies.set("/v1/agent/ask", () => ({
      ok: false, status: 502, statusText: "Bad Gateway",
      json: async () => ({ error: kind, detail: "credential failure" }),
    }));
    await p.fire("ask-form", "submit");
    const asks = p.requests.filter((r) => r.path.startsWith("/v1/agent/ask"));
    assert.equal(asks.length, 1);
  });
}

test("grouped search results open the other passage's document", async () => {
  const p = await page();
  p.replies.set("/v1/search", { hits: [{
    kind: "chunk", id: "c1", title: "Main guide", document_id: "d1",
    same_text: [{ id: "c2", document_id: "d2" }], same_text_total: 1,
  }] });
  p.replies.set("/v1/documents/d2/content", { document: { id: "d2", title: "Alternate guide" } });
  p.elements.get("search-input").value = "sample";
  await p.fire("search-form", "submit");
  const [hit] = p.elements.get("results").children;
  const details = hit.children.find((child) => child.tag === "details");
  assert.ok(details, "expected links to passages with the same text");
  const link = details.children.find((child) => child.tag === "a");
  assert.equal(link.textContent, "c2");
  link.dispatch("click");
  await setImmediate();
  assert.equal(p.elements.get("reader-title").textContent, "Alternate guide");
});
