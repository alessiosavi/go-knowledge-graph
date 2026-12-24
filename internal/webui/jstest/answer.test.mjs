import assert from "node:assert/strict";
import { resolveObjectURL } from "node:buffer";
import test from "node:test";
import { setImmediate } from "node:timers/promises";
import { deepText, holdTextReply, keyStore, page } from "./page.mjs";

const path = "/v1/agent/responses";
const textPath = "/v1/agent/ask";
const status = { enabled: true, answer: true };
const contextStatus = { ...status, ask_context: true };
const catalogue = { id: "d-catalogue", name: "Catalogue", products_bound: true };
const manuals = { id: "d-manuals", name: "Manuals", products_bound: false };
const secondStore = { id: "d-second", name: "Second", products_bound: true };
const domains = [manuals, catalogue];
const firstQuestion = "Which lamp fits?";
const firstSummary = "Here are two lamps.";
const summaryAsText = '<img src=x onerror=alert(1)>';
const brightness = { feature: { key: "brightness", name: "Brightness" }, items: ["100 lm", "200 lm"], raw: "raw brightness" };
const finish = { feature: { key: "finish" }, raw: "Matte" };

function card(n, fields = {}) {
  return {
    id: `graph-${n}`, product_id: `shop.example:${n}`, title: `Lamp ${n}`,
    brand: "Beacon", category: "Lighting", subcategory: "Desk lamps",
    link: "https://shop.example/lamp", features: [brightness, finish], features_omitted: 0, commerce: null,
    ...fields,
  };
}

function answer(fields = {}) {
  return {
    contract: "gkg-answer/2", id: "ask_fixture", object: "agent.response", domain: catalogue.id,
    output_text: firstSummary, status: "completed", stored: false, warnings: [],
    products: [card(1125), card(1111)], alternatives: [], comparison: null, passages: [],
    dropped: { not_returned: 2, not_found: 1 }, trace: { steps: 3, ms: 120, tools: [] },
    ...fields,
  };
}

function get(p, id) {
  const el = p.elements.get(id);
  assert.ok(el, `missing #${id}`);
  return el;
}

function descendants(node) {
  return node.children.flatMap((child) => [child, ...descendants(child)]);
}

function result(p) {
  return get(p, "ask-answer");
}

function withClass(node, className) {
  const match = descendants(node).find((child) => child.classList.contains(className));
  assert.ok(match, `missing .${className}`);
  return match;
}

function reading(p) {
  return withClass(result(p), "answer-reading");
}

function tags(node, tag) {
  return descendants(node).filter((child) => child.tag === tag);
}

function checkboxes(p) {
  return descendants(result(p)).filter((node) => node.tag === "input" && node.type === "checkbox");
}

async function mode(p, value) {
  get(p, "ask-mode").value = value;
  await p.fire("ask-mode", "change");
}

async function structured(agentStatus = status) {
  const p = await page(undefined, agentStatus, domains);
  p.replies.set(path, answer());
  await mode(p, "structured");
  return p;
}

async function ask(p, question = firstQuestion) {
  get(p, "ask-input").value = question;
  await p.fire("ask-form", "submit");
}

function requests(p) {
  return p.requests.filter((r) => r.path === path);
}

function latestBody(p) {
  const last = requests(p).at(-1);
  assert.ok(last, "missing structured answer request");
  assert.equal(last.method, "POST");
  return JSON.parse(last.body);
}

function tick(box, selected = true) {
  assert.ok(box, "missing follow-up checkbox");
  box.checked = selected;
  box.dispatch("change");
}

function respond(p, status, body) {
  p.replies.set(path, () => new Response(
    typeof body === "string" ? body : JSON.stringify(body), { status },
  ));
}

function holdAnswer(p) {
  let resolve;
  const pending = new Promise((reply) => { resolve = reply; });
  p.replies.set(path, () => pending);
  return (fields) => resolve(new Response(JSON.stringify(answer(fields))));
}

function textAskDomain(p) {
  const request = p.requests.findLast((r) => r.path === "/v1/agent/ask" && r.method === "POST");
  assert.ok(request, "missing text ask request");
  return JSON.parse(request.body).domain;
}

function textPost(p) {
  const post = p.requests.findLast((request) => request.path === textPath && request.method === "POST");
  assert.ok(post, "missing text ask request");
  return post;
}

function exchange(question, summary) {
  return [{ role: "user", text: question }, { role: "assistant", text: summary }];
}

function streamTextAnswer(p) {
  let controller;
  const body = new ReadableStream({ start(c) { controller = c; } });
  p.replies.set(textPath, () => new Response(body, { headers: { "Content-Type": "text/event-stream" } }));
  return {
    send(name, data) {
      controller.enqueue(new TextEncoder().encode(`event: ${name}\ndata: ${JSON.stringify(data)}\n\n`));
    },
    close() { controller.close(); },
  };
}

async function refreshDomains(p, nextDomains) {
  const ingested = { id: "d-ingested", products_bound: false };
  p.replies.set("/v1/domains", [...nextDomains, ingested]);
  p.replies.set("/v1/ingest", { document_id: "ingest-doc" });
  p.replies.set("/v1/documents/ingest-doc/status", { status: "done", domain: ingested.id });
  get(p, "ingest-kind").value = "text";
  get(p, "ingest-body").value = "A new document";
  await p.fire("ingest-form", "submit");
  assert.ok(p.requests.filter((r) => r.path === "/v1/domains").length > 1, "ingest must refresh domains");
}

test("agent status gates the structured mode selector", async () => {
  for (const [agentStatus, panelHidden, rowHidden] of [
    [status, false, false],
    [{ enabled: true, answer: false }, false, true],
    [{ enabled: true }, false, true],
    [{ enabled: true, answer: "true" }, false, true],
    [{ enabled: false, answer: true }, true, true],
  ]) {
    const p = await page(undefined, agentStatus, domains);
    assert.equal(get(p, "ask-panel").hidden, panelHidden);
    assert.equal(get(p, "ask-mode-row").hidden, rowHidden);
    assert.equal(get(p, "ask-mode").value, "text");
  }
});

test("text asks stay unscoped on single-store instances in JSON and streaming mode", async () => {
  for (const stream of [false, true]) {
    const p = await page(undefined, { ...status, stream }, domains);
    const textPath = "/v1/agent/ask";
    const reply = { answer: "Text answer" };
    p.replies.set(textPath, stream
      ? () => new Response(`event: done\ndata: ${JSON.stringify(reply)}\n\n`, { headers: { "Content-Type": "text/event-stream" } })
      : reply);
    await ask(p);
    assert.deepEqual(p.requests.filter((r) => r.method === "POST").map((r) => r.path), [textPath]);
    const request = p.requests.find((r) => r.path === textPath);
    assert.equal(request.headers.Accept, stream ? "text/event-stream" : "application/json");
    assert.deepEqual(JSON.parse(request.body), { question: firstQuestion, domain: "" });
    assert.equal(deepText(result(p)), "Text answer");
    assert.equal(get(p, "ask-download").hidden, false);
  }
});

test("text ask shows tool labels, keeps diagnostics collapsed, and downloads the answer", async () => {
  const tool = "get_product";
  const label = "Reading a product";
  const id = "dentalica.com:4611686018427388053";
  const args = { product_id: id };
  const product = { product_id: id, title: "MinutenSpray-classic" };
  const answer = "**MinutenSpray-classic**";
  const response = { answer, steps: 1, evidence: [
    { tool, label, arguments: args, result: product },
    { tool: "get_chunks", label: "Reading passages", result: { chunks: [{ id }, { id }] } },
  ] };
  for (const stream of [false, true]) {
    const p = await page(undefined, { ...status, stream }, domains);
    const list = get(p, "ask-evidence");
    if (stream) {
      let controller;
      const body = new ReadableStream({ start(c) { controller = c; } });
      const frame = (type, data) => controller.enqueue(new TextEncoder().encode(`event: ${type}\ndata: ${JSON.stringify(data)}\n\n`));
      p.replies.set("/v1/agent/ask", () => new Response(body, { headers: { "Content-Type": "text/event-stream" } }));
      await ask(p);
      frame("tool", { name: tool, label, arguments: args });
      await setImmediate();
      assert.equal(deepText(list), label);
      assert.equal(tags(list, "pre").length, 0);
      frame("delta", { text: answer });
      await setImmediate();
      assert.equal(deepText(get(p, "ask-answer")), "");
      frame("done", response);
      controller.close();
      await setImmediate();
    } else {
      p.replies.set("/v1/agent/ask", response);
      await ask(p);
    }
    assert.match(deepText(list.children[0]), /Reading a product.*MinutenSpray-classic/);
    assert.match(deepText(list.children[1]), /Reading passages.*2 passages/);
    const raw = tags(list, "details");
    assert.equal(raw.length, 2);
    assert.ok(list.children.every((row) => row.children.filter((node) => node.tag !== "details")
      .every((node) => !deepText(node).includes(id))));
    assert.ok(raw.every((node) => !node.open && deepText(node.children[0]) === "Raw data"));
    assert.ok(tags(list, "pre").every((node) => raw.includes(node.parentNode)));
    raw[0].open = true;
    raw[0].dispatch("toggle");
    assert.match(deepText(raw[0]), /"arguments".*"result"/s);
    assert.match(deepText(raw[0]), /dentalica\.com:4611686018427388053/);
    assert.equal(await resolveObjectURL(get(p, "ask-download").href).text(), answer);
  }
});

test("raw evidence shows a bounded preview and serializes the payload on open", async () => {
  const p = await page(undefined, { ...status, stream: false }, domains);
  const large = "<strong>Example</strong>" + "A".repeat(256 * 1024);
  let serialized = 0;
  const result = { rows: [[large]], toJSON() {
    serialized++;
    return { rows: this.rows };
  } };
  const response = { answer: "The query returned a row.", evidence: [
    { tool: "cypher", label: "<em>Querying the graph</em>", arguments: { query: "RETURN example" }, result },
  ] };
  p.replies.set("/v1/agent/ask", () => ({
    ok: true, headers: new Headers({ "Content-Type": "application/json" }), json: async () => response,
  }));
  await ask(p);
  const evidence = get(p, "ask-evidence");
  const raw = tags(evidence, "details")[0];
  assert.equal(evidence.children[0].children[0].textContent, "<em>Querying the graph</em>");
  assert.ok(deepText(raw).length < 2048);
  assert.equal(serialized, 0);
  raw.open = true;
  raw.dispatch("toggle");
  assert.equal(serialized, 1);
  assert.equal(JSON.parse(raw.children[1].textContent).result.rows[0][0], large);
  assert.equal(p.innerHTMLWrites.length, 0);
  raw.open = false;
  raw.dispatch("toggle");
  assert.ok(deepText(raw).length < 2048);
});

test("leaving structured mode restores All domains for text and re-entering auto-selects again", async () => {
  const p = await structured();
  assert.equal(get(p, "ask-domain").value, catalogue.id);
  await mode(p, "text");
  await ask(p);
  assert.equal(textAskDomain(p), "");
  await mode(p, "structured");
  assert.equal(get(p, "ask-domain").value, catalogue.id);
});

for (const agentStatus of [status, contextStatus]) {
  test(`a first 501 agent_disabled restores All domains (${agentStatus.ask_context ? "shared" : "legacy"})`, async () => {
    const p = await structured(agentStatus);
    assert.equal(get(p, "ask-domain").value, catalogue.id);
    respond(p, 501, { error: "agent_disabled" });
    await ask(p);
    assert.equal(get(p, "ask-mode").value, "text");
    assert.equal(get(p, "ask-status").textContent, "Structured answers are not enabled on this server.");
    assert.equal(get(p, "ask-domain").value, "");
    await ask(p, "Try text.");
    assert.equal(textAskDomain(p), "");
  });
}

test("text asks keep a product domain explicitly picked in structured mode", async () => {
  const p = await structured();
  for (const domain of [manuals, catalogue]) {
    get(p, "ask-domain").value = domain.id;
    await p.fire("ask-domain", "change");
  }
  await mode(p, "text");
  await ask(p);
  assert.equal(textAskDomain(p), catalogue.id);
});

test("a status probe hiding structured mode restores All domains for text", async () => {
  const p = await structured();
  assert.equal(get(p, "ask-domain").value, catalogue.id);
  p.replies.set("/v1/agent/status", { enabled: true, answer: false });
  await p.fire("auth-save", "click");
  assert.equal(get(p, "ask-mode-row").hidden, true);
  assert.equal(get(p, "ask-mode").value, "text");
  await ask(p);
  assert.equal(textAskDomain(p), "");
});

test("structured mode pre-selects a single product domain and requires a domain otherwise", async () => {
  const single = await structured();
  assert.equal(get(single, "ask-domain").value, catalogue.id);
  await ask(single);
  assert.deepEqual(latestBody(single), { input: firstQuestion, domain: catalogue.id, store: false, include: ["all"] });

  for (const candidates of [[manuals], [...domains, secondStore]]) {
    const p = await page(undefined, status, candidates);
    await mode(p, "structured");
    assert.equal(get(p, "ask-domain").value, "");
    await ask(p);
    assert.equal(p.requests.filter((r) => r.method === "POST").length, 0);
    assert.equal(get(p, "ask-status").className, "muted error");
    assert.equal(get(p, "ask-status").textContent, "Choose a domain: structured answers are scoped to one domain.");
  }
});

test("a late domain reply fills the structured picker without overriding a selected domain", async () => {
  let reply;
  const pending = new Promise((resolve) => { reply = resolve; });
  const p = await page(undefined, status, () => pending);
  await mode(p, "structured");
  assert.equal(get(p, "ask-domain").value, "");
  reply(new Response(JSON.stringify(domains)));
  await setImmediate();
  assert.equal(get(p, "ask-domain").value, catalogue.id);

  await mode(p, "text");
  get(p, "ask-domain").value = manuals.id;
  await mode(p, "structured");
  assert.equal(get(p, "ask-domain").value, manuals.id);
});

test("structured asks share generation settings and keep an explicit domain", async () => {
  const p = await structured({ ...status, generation: { top_k: false, reasoning_efforts: ["low"] } });
  get(p, "ask-domain").value = manuals.id;
  get(p, "ask-temperature").value = "0";
  get(p, "ask-top-p").value = "0.5";
  get(p, "ask-top-k").value = "10";
  get(p, "ask-reasoning").value = "low";
  await ask(p);
  assert.deepEqual(latestBody(p), {
    input: firstQuestion, domain: manuals.id, store: false, include: ["all"],
    generation: { temperature: 0, top_p: 0.5, reasoning_effort: "low" },
  });
});

test("structured and text asks require a positive safe integer for sampling top-k", async () => {
  for (const [modeName, endpoint] of [["structured", path], ["text", "/v1/agent/ask"]]) {
    const p = await structured({ ...status, generation: { top_k: true } });
    await mode(p, modeName);
    p.replies.set("/v1/agent/ask", { answer: "Text answer" });
    const topK = get(p, "ask-top-k");
    const posts = () => p.requests.filter((r) => r.method === "POST");
    for (const value of ["1e21", "0", "1.5"]) {
      topK.value = value;
      await ask(p);
      assert.equal(posts().length, 0, `${modeName} accepted top-k ${value}`);
      assert.equal(get(p, "ask-status").className, "muted error");
      assert.match(get(p, "ask-status").textContent, /Sampling top-k.*positive safe integer/);
    }
    topK.value = "40";
    await ask(p);
    assert.equal(posts().length, 1);
    assert.equal(posts()[0].path, endpoint);
    assert.deepEqual(JSON.parse(posts()[0].body).generation, { top_k: 40 });
  }
});

test("structured answer settings are stateless and persist through a reset", async () => {
  const p = await structured({ ...status, stream: true });
  const settings = get(p, "ask-answer-settings");
  const prompt = get(p, "ask-instructions");
  const promptMode = get(p, "ask-instructions-mode");
  const products = get(p, "ask-max-products");
  const tools = get(p, "ask-max-tool-calls");
  const fields = [prompt, promptMode, products, tools];
  assert.equal(settings.hidden, false);
  assert.ok(fields.every((field) => !field.disabled));
  assert.equal(get(p, "ask-max-products-label").hidden, false);
  assert.equal(get(p, "ask-max-tool-calls-label").hidden, false);
  assert.equal(promptMode.value, "append");

  get(p, "ask-domain").value = "catalog";
  const base = { input: "Find lamps", domain: "catalog", store: false, include: ["all"] };
  prompt.value = " \n ";
  await ask(p, base.input);
  assert.deepEqual(latestBody(p), base);

  prompt.value = "Use metric units.";
  await p.fire("ask-new-conversation", "click");
  await ask(p, base.input);
  assert.deepEqual(latestBody(p), { ...base, instructions: prompt.value, instructions_mode: "append" });

  promptMode.value = "replace";
  products.value = "2";
  tools.value = "3";
  const withSettings = {
    ...base, instructions: "Use metric units.", instructions_mode: "replace", max_products: 2, max_tool_calls: 3,
  };
  await p.fire("ask-new-conversation", "click");
  await ask(p, base.input);
  assert.deepEqual(latestBody(p), withSettings);
  tick(checkboxes(p)[0]);
  await ask(p, "Compare this one.");
  assert.deepEqual(latestBody(p), {
    ...withSettings, input: "Compare this one.",
    context: {
      product_ids: ["shop.example:1125"],
      history: [{ role: "user", text: base.input }, { role: "assistant", text: firstSummary }],
    },
  });
  await p.fire("ask-new-conversation", "click");
  await ask(p, base.input);
  assert.deepEqual(latestBody(p), withSettings);
});

test("text mode shows the system prompt and sends it on every ask without limits", async () => {
  for (const stream of [false, true]) {
    const p = await structured({ ...status, stream });
    const textPath = "/v1/agent/ask";
    p.replies.set(textPath, () => stream
      ? new Response('event: done\ndata: {"answer":"Desk lamp.","evidence":[],"steps":0}\n\n',
        { headers: { "Content-Type": "text/event-stream" } })
      : new Response(JSON.stringify({ answer: "Desk lamp.", evidence: [], steps: 0 }),
        { headers: { "Content-Type": "application/json" } }));
    const prompt = get(p, "ask-instructions");
    const promptMode = get(p, "ask-instructions-mode");
    get(p, "ask-max-products").value = "2";
    get(p, "ask-max-tool-calls").value = "3";
    await mode(p, "text");
    get(p, "ask-domain").value = "catalog";
    assert.equal(get(p, "ask-answer-settings").hidden, false);
    assert.equal(prompt.disabled, false);
    assert.equal(promptMode.disabled, false);
    for (const id of ["ask-max-products", "ask-max-tool-calls"]) {
      assert.equal(get(p, id).disabled, true);
      assert.equal(get(p, id + "-label").hidden, true);
    }
    const posts = () => p.requests.filter((r) => r.method === "POST");
    const base = { question: "Find lamps", domain: "catalog" };
    prompt.value = " \n ";
    promptMode.value = "replace";
    await ask(p, base.question);
    assert.deepEqual(JSON.parse(posts()[0].body), base);

    prompt.value = "Use metric units.";
    const settings = { instructions: prompt.value, instructions_mode: "replace" };
    await ask(p, base.question);
    await ask(p, "Compare this one.");
    assert.deepEqual(posts().map((r) => JSON.parse(r.body)), [
      base, { ...base, ...settings }, { ...base, ...settings, question: "Compare this one." },
    ]);
    for (const post of posts()) {
      assert.equal(post.path, textPath);
      assert.equal(post.headers.Accept, stream ? "text/event-stream" : "application/json");
    }

    prompt.value = "💡".repeat(8192) + "a";
    await ask(p, base.question);
    assert.equal(posts().length, 3);
    assert.equal(get(p, "ask-status").className, "muted error");
    assert.match(get(p, "ask-status").textContent, /32 KiB/);
  }
});

test("structured validation counts question code points and prompt bytes before posting", async () => {
  const p = await structured();
  const astral = "💡";
  const status = get(p, "ask-status");
  const prompt = get(p, "ask-instructions");
  await ask(p, astral.repeat(8001));
  assert.equal(p.requests.filter((r) => r.method === "POST").length, 0);
  assert.equal(status.className, "muted error");
  assert.match(status.textContent, /8,000 characters/);
  await ask(p, astral.repeat(8000));
  assert.equal(latestBody(p).input, astral.repeat(8000));

  prompt.value = astral.repeat(8192) + "a";
  await ask(p);
  assert.equal(requests(p).length, 1);
  assert.equal(status.className, "muted error");
  assert.match(status.textContent, /32 KiB/);
  prompt.value = astral.repeat(8192);
  await ask(p);
  assert.equal(latestBody(p).instructions, prompt.value);
});

test("invalid answer limits give a visible error without posting", async () => {
  const p = await structured();
  for (const [id, values, message] of [
    ["ask-max-products", ["0", "11", "1.5"], /Max products.*1.*10/],
    ["ask-max-tool-calls", ["0", "1.5"], /Max tool calls.*positive integer/],
  ]) {
    const field = get(p, id);
    for (const value of values) {
      field.value = value;
      await ask(p);
      assert.equal(p.requests.filter((r) => r.method === "POST").length, 0);
      assert.equal(get(p, "ask-status").className, "muted error");
      assert.match(get(p, "ask-status").textContent, message);
    }
    // Number inputs in a browser block form submission before the submit event.
    field.dispatch("invalid");
    assert.match(get(p, "ask-status").textContent, message);
    field.value = "";
  }
});

test("structured results use text nodes, safe links, cards, comparison and passage evidence", async () => {
  const p = await structured();
  const featured = card(1125, { link: "HTTPS://shop.example/lamp", features_omitted: 3, features: [
    brightness, finish, { source_key: "Material", raw: "Steel" },
    ...Array.from({ length: 7 }, (_, i) => ({ source_key: `feature ${i + 4}`, raw: "detail" })),
  ] });
  const unsafe = card(1111, { link: "javascript:alert(1)", price: "PRICEMARKER" });
  const third = card(1112);
  p.replies.set(path, answer({
    output_text: summaryAsText, status: "incomplete", warnings: ["truncated", "budget_final"],
    products: [featured, unsafe, third], alternatives: [card(1113)],
    comparison: {
      product_ids: [featured.product_id, unsafe.product_id, third.product_id, "shop.example:unlisted"],
      rows: [
        { feature_id: "feature-brightness", cells: {
          [featured.product_id]: null, [unsafe.product_id]: [brightness, finish], [third.product_id]: [brightness],
        } },
        { feature_id: "feature-unknown", cells: { [featured.product_id]: [finish] } },
      ],
    },
    passages: [{
      document_id: "doc/manual", document_title: "Lamp handbook", source: "catalogue", document_date: "2026-01-01T00:00:00Z",
      excerpts: [{ tool: "get_chunks", text: "Turn the knob." }, { tool: "search", text: "Unplug before cleaning." }],
    }],
  }));
  const previousHTMLWrites = p.innerHTMLWrites.length;
  await ask(p);

  const view = reading(p);
  const actual = deepText(view);
  for (const phrase of [
    "Written by the model. Check it against the products and sources below.", summaryAsText,
    "Warnings: reply cut short, tool budget reached", "Products 3", "Lamp 1125", "Beacon", "Lighting › Desk lamps",
    "shop.example:1125", "Brightness100 lm, 200 lm", "finishMatte", "MaterialSteel", "6 more specs", "3 more not returned",
    "Alternatives 1", "Lamp 1113", "Sources", "Lamp handbook", "Turn the knob.",
    "Unplug before cleaning.", "1 Jan 2026", "dropped 2 not returned, 1 not found",
  ]) {
    assert.ok(actual.includes(phrase), `missing ${phrase}`);
  }
  assert.equal(deepText(withClass(result(p), "answer-status-pill")), "Partial: reply cut short");
  assert.equal(p.innerHTMLWrites.length, previousHTMLWrites);
  assert.doesNotMatch(actual, /PRICEMARKER/);
  assert.equal(get(p, "ask-download").hidden, true);
  assert.equal(get(p, "ask-evidence").children.length, 0);
  const nodes = descendants(view);
  const links = nodes.filter((node) => node.tag === "a");
  const productLink = links.find((node) => node.textContent === featured.title);
  assert.equal(productLink.href, featured.link);
  assert.equal(productLink.target, "_blank");
  assert.equal(productLink.rel, "noopener noreferrer");
  assert.ok(!links.some((node) => /^javascript:/i.test(node.href) || node.textContent === unsafe.title));

  const table = nodes.find((node) => node.tag === "table");
  assert.ok(table, "missing comparison table");
  const [thead, tbody] = table.children;
  assert.deepEqual([thead.tag, tbody.tag], ["thead", "tbody"]);
  assert.deepEqual(thead.children[0].children.map(deepText), ["Feature", "Lamp 1125", "Lamp 1111", "Lamp 1112", "shop.example:unlisted"]);
  assert.deepEqual(tbody.children[0].children.map(deepText), ["Brightness", "—", "100 lm, 200 lm; Matte", "100 lm, 200 lm", "—"]);
  assert.equal(deepText(tbody.children[1].children[0]), "feature-unknown");

  links.find((node) => node.textContent === "Lamp handbook").dispatch("click");
  await setImmediate();
  assert.ok(p.requests.some((r) => r.path === "/v1/documents/doc%2Fmanual/content"));
});

test("empty alternatives and null or rowless comparisons are omitted", async () => {
  const p = await structured();
  for (const comparison of [null, { product_ids: ["shop.example:1125"], rows: [] }]) {
    p.replies.set(path, answer({
      products: [], output_text: "", comparison, warnings: ["budget_final"],
      passages: [
        { document_id: "doc-source", source: "Fixture source", excerpts: [] },
        { document_id: "doc-id", excerpts: [] },
      ],
    }));
    await ask(p);
    const actual = deepText(reading(p));
    assert.match(actual, /Products 0No products cited\./);
    assert.match(actual, /Fixture source.*doc-id/);
    assert.match(actual, /Warnings: tool budget reached/);
    assert.doesNotMatch(actual, /Alternatives/);
    assert.equal(deepText(withClass(result(p), "answer-status-pill")), "Complete");
    assert.ok(!descendants(result(p)).some((node) => node.tag === "table"));
  }
  await ask(p, "Again?");
  assert.deepEqual(latestBody(p).context.history, [
    { role: "user", text: firstQuestion }, { role: "user", text: firstQuestion },
  ]);
});

test("failed replies keep the previous answer and editable products without adding a turn", async () => {
  const p = await structured();
  p.replies.set(path, answer({ status: "incomplete", output_text: "Some usable prose.", warnings: ["truncated"] }));
  await ask(p, "Partial question.");
  assert.equal(deepText(withClass(result(p), "answer-status-pill")), "Partial: reply cut short");
  assert.match(deepText(reading(p)), /Some usable prose/);
  const previous = reading(p);
  const selected = checkboxes(p)[0];
  tick(selected);
  const failed = answer({ status: "failed", warnings: ["final_turn_failed", "budget_final"], output_text: "" });
  const raw = JSON.stringify(failed);
  respond(p, 200, raw);
  await ask(p, "Failed question.");
  assert.equal(get(p, "ask-status").className, "muted error");
  assert.match(get(p, "ask-status").textContent, /No usable answer.*final model turn failed.*tool budget reached/);
  assert.ok(descendants(result(p)).includes(previous));
  assert.equal(previous.hidden, false);
  assert.equal(checkboxes(p)[0], selected);
  assert.equal(selected.checked, true);
  assert.deepEqual(latestBody(p).context.product_ids, [selected.value]);
  const details = tags(get(p, "ask-failure-data"), "details")[0];
  assert.ok(details);
  assert.ok(!details.open);
  assert.equal(deepText(withClass(details, "answer-json")), raw);
  const previousURL = tags(withClass(result(p), "answer-data"), "a")[0].href;
  const failedURL = tags(details, "a")[0].href;
  assert.ok(resolveObjectURL(previousURL));
  assert.equal(await resolveObjectURL(failedURL).text(), raw);
  tick(selected, false);
  p.replies.set(path, answer());
  await ask(p, "Try again.");
  assert.deepEqual(latestBody(p).context, { history: [
    { role: "user", text: "Partial question." }, { role: "assistant", text: "Some usable prose." },
  ] });
  assert.equal(get(p, "ask-failure-data").children.length, 0);
  assert.equal(resolveObjectURL(previousURL), undefined);
  assert.equal(resolveObjectURL(failedURL), undefined);
});

test("follow-ups send checked product identities in display order with prior turns", async () => {
  const p = await structured();
  p.replies.set(path, answer({ alternatives: [card(1113)] }));
  await ask(p);
  const boxes = checkboxes(p);
  assert.deepEqual(boxes.map((box) => box.value), ["shop.example:1125", "shop.example:1111", "shop.example:1113"]);
  tick(boxes[2]);
  tick(boxes[0]);
  assert.equal(get(p, "ask-context-note").textContent, "Follow-up: 2 product(s) selected (max 10) · 2 earlier turn(s)");
  assert.equal(get(p, "ask-new-conversation").hidden, false);

  await ask(p, "Compare these two.");
  assert.deepEqual(latestBody(p).context, {
    product_ids: ["shop.example:1125", "shop.example:1113"],
    history: [{ role: "user", text: firstQuestion }, { role: "assistant", text: firstSummary }],
  });
  assert.ok(checkboxes(p).every((box) => !box.checked));
  await ask(p, "Anything else?");
  assert.equal(Object.hasOwn(latestBody(p).context, "product_ids"), false);
});

test("a tenth selection disables the remaining checkbox until a product is unticked", async () => {
  const p = await structured();
  p.replies.set(path, answer({ products: Array.from({ length: 10 }, (_, i) => card(i)), alternatives: [card(10)] }));
  await ask(p);
  const boxes = checkboxes(p);
  assert.equal(boxes.length, 11);
  for (const box of boxes.slice(0, 10)) tick(box);
  assert.deepEqual(boxes.map((box) => box.disabled), [...Array(10).fill(false), true]);
  await ask(p, "Compare these.");
  assert.deepEqual(latestBody(p).context.product_ids, Array.from({ length: 10 }, (_, i) => `shop.example:${i}`));
  const newBoxes = checkboxes(p);
  for (const box of newBoxes.slice(0, 10)) tick(box);
  tick(newBoxes[0], false);
  assert.equal(newBoxes[10].disabled, false);
});

test("four successful exchanges retain only the last six prior turns", async () => {
  const p = await structured();
  for (let n = 1; n <= 4; n++) {
    p.replies.set(path, answer({ output_text: `summary ${n}` }));
    await ask(p, `question ${n}`);
  }
  await ask(p, "question 5");
  assert.deepEqual(latestBody(p).context.history, [2, 3, 4].flatMap((n) => [
    { role: "user", text: `question ${n}` }, { role: "assistant", text: `summary ${n}` },
  ]));
});

test("history truncates by code point and drops oldest turns by UTF-8 bytes", async () => {
  const p = await structured();
  const astral = "😀";
  await ask(p, "x".repeat(100));
  p.replies.set(path, answer({ output_text: astral.repeat(1001) }));
  await ask(p, "recent");
  await ask(p, "next");
  const history = latestBody(p).context.history;
  assert.deepEqual(history, [
    { role: "assistant", text: firstSummary },
    { role: "user", text: "recent" },
    { role: "assistant", text: astral.repeat(1000) },
  ]);
  assert.ok(history.reduce((sum, turn) => sum + Buffer.byteLength(turn.text), 0) <= 4096);
});

test("new conversation, domain change, and mode change clear history and ticks", async () => {
  const p = await structured();
  const reset = [
    () => p.fire("ask-new-conversation", "click"),
    async () => {
      get(p, "ask-domain").value = manuals.id;
      await p.fire("ask-domain", "change");
    },
    async () => {
      await mode(p, "text");
      await mode(p, "structured");
    },
  ];
  await ask(p);
  for (const clear of reset) {
    tick(checkboxes(p)[0]);
    await clear();
    assert.equal(get(p, "ask-context-note").textContent, "");
    assert.equal(get(p, "ask-new-conversation").hidden, true);
    assert.ok(checkboxes(p).every((box) => !box.checked));
    await ask(p, "Start over.");
    assert.equal(Object.hasOwn(latestBody(p), "context"), false);
  }
  await p.fire("ask-new-conversation", "click");
  tick(checkboxes(p)[0]);
  await ask(p, "Compare this lamp.");
  assert.deepEqual(latestBody(p).context, { product_ids: ["shop.example:1125"] });
});

for (const stream of [false, true]) {
  test(`shared conversation continues from text to structured and back with ${stream ? "streaming" : "JSON"} asks`, async () => {
    const p = await page(undefined, { ...contextStatus, stream }, domains);
    p.replies.set(path, answer());
    const textAnswer = "The desk lamp fits.";
    const first = stream ? streamTextAnswer(p) : null;
    if (!stream) p.replies.set(textPath, { answer: textAnswer });
    await ask(p, "What fits?");
    assert.deepEqual(JSON.parse(textPost(p).body), { question: "What fits?", domain: "" });
    assert.equal(textPost(p).headers.Accept, stream ? "text/event-stream" : "application/json");
    if (stream) {
      first.send("tool", { label: "Reading a product" });
      first.send("delta", { text: "The desk " });
      first.send("delta", { text: "lamp fits." });
      await setImmediate();
      assert.equal(deepText(get(p, "ask-live-answer")), textAnswer);
      assert.equal(deepText(get(p, "ask-live-evidence")), "Reading a product");
      assert.equal(get(p, "ask-new-conversation").hidden, true);
      first.send("done", { answer: textAnswer });
      first.close();
      await setImmediate();
      assert.equal(deepText(get(p, "ask-live-answer")), "");
      assert.equal(deepText(get(p, "ask-live-evidence")), "");
    }

    assert.equal(get(p, "ask-new-conversation").hidden, false);
    await mode(p, "structured");
    assert.equal(deepText(result(p)), textAnswer);
    await ask(p, firstQuestion);
    assert.deepEqual(latestBody(p).context, { history: exchange("What fits?", textAnswer) });
    const selected = checkboxes(p)[0];
    tick(selected);
    const previous = reading(p);
    await mode(p, "text");
    assert.equal(get(p, "ask-domain").value, catalogue.id);
    assert.equal(reading(p), previous);
    assert.equal(checkboxes(p)[0], selected);
    assert.equal(selected.checked, true);
    assert.equal(get(p, "ask-new-conversation").hidden, false);
    assert.equal(get(p, "ask-context-note").textContent, "Follow-up: 1 product(s) selected (max 10) · 4 earlier turn(s)");

    const followUp = "How bright is it?";
    const finalAnswer = "It has two brightness settings.";
    const last = stream ? streamTextAnswer(p) : null;
    if (!stream) p.replies.set(textPath, { answer: finalAnswer });
    await ask(p, followUp);
    const priorHistory = [...exchange("What fits?", textAnswer), ...exchange(firstQuestion, firstSummary)];
    assert.deepEqual(JSON.parse(textPost(p).body), {
      question: followUp, domain: catalogue.id, context: { product_ids: [selected.value], history: priorHistory },
    });
    if (stream) {
      last.send("done", { answer: finalAnswer });
      last.close();
      await setImmediate();
    }
    assert.equal(deepText(result(p)), finalAnswer);
    await mode(p, "structured");
    await ask(p, "Can I dim it?");
    assert.deepEqual(latestBody(p).context.history, [...priorHistory, ...exchange(followUp, finalAnswer)]);
  });

  test(`a failed ${stream ? "streaming" : "JSON"} text ask leaves the previous answer and context available for retry`, async () => {
    const p = await structured({ ...contextStatus, stream });
    await ask(p);
    const selected = checkboxes(p)[0];
    tick(selected);
    await mode(p, "text");
    const previous = reading(p);
    const context = { product_ids: [selected.value], history: exchange(firstQuestion, firstSummary) };
    p.replies.set(textPath, () => new Response(JSON.stringify({
      error: "invalid_context", detail: "The context was rejected.",
    }), { status: 400 }));
    await ask(p, "Failed question.");
    assert.equal(get(p, "ask-status").textContent, "The context was rejected.");
    assert.equal(get(p, "ask-status").className, "muted error");
    assert.equal(reading(p), previous);
    assert.equal(selected.checked, true);
    assert.deepEqual(JSON.parse(textPost(p).body).context, context);

    if (stream) {
      const partial = streamTextAnswer(p);
      await ask(p, "Incomplete stream.");
      partial.send("delta", { text: "Unfinished prose" });
      partial.send("error", { detail: "Stream failed." });
      partial.close();
      await setImmediate();
      assert.equal(get(p, "ask-status").textContent, "Stream failed.");
      assert.equal(deepText(get(p, "ask-live-answer")), "");
      assert.equal(reading(p), previous);
      assert.equal(selected.checked, true);
    }
    await mode(p, "structured");
    await ask(p, "Try again.");
    assert.deepEqual(latestBody(p).context, context);
  });
}

test("shared mode keeps an automatic domain only while there is history or a selection", async () => {
  const p = await structured(contextStatus);
  await mode(p, "text");
  assert.equal(get(p, "ask-domain").value, "");
  await mode(p, "structured");
  await ask(p);
  await p.fire("ask-new-conversation", "click");
  const selected = checkboxes(p)[0];
  tick(selected);
  await mode(p, "text");
  assert.equal(get(p, "ask-domain").value, catalogue.id);
  tick(selected, false);
  assert.equal(get(p, "ask-domain").value, "");
  assert.equal(get(p, "ask-new-conversation").hidden, true);

  await mode(p, "structured");
  tick(selected);
  await mode(p, "text");
  const pending = holdTextReply(p, textPath);
  await ask(p, "A scoped question.");
  assert.equal(JSON.parse(textPost(p).body).domain, catalogue.id);
  tick(selected, false);
  assert.equal(get(p, "ask-domain").value, catalogue.id);
  pending.sendBody(JSON.stringify({ answer: "A scoped reply." }));
  await setImmediate();
  assert.equal(get(p, "ask-domain").value, catalogue.id);
});

test("new conversation and an explicit domain change clear shared context in text mode", async () => {
  const p = await structured(contextStatus);
  await ask(p);
  const selected = checkboxes(p)[0];
  tick(selected);
  await mode(p, "text");
  await p.fire("ask-new-conversation", "click");
  assert.equal(selected.checked, false);
  assert.equal(get(p, "ask-context-note").textContent, "");
  assert.equal(get(p, "ask-new-conversation").hidden, true);
  assert.equal(get(p, "ask-domain").value, "");
  tick(selected);
  assert.match(get(p, "ask-context-note").textContent, /Choose a domain to send products/);
  p.replies.set(textPath, { answer: "Text reply." });
  await ask(p, "Start over.");
  assert.deepEqual(JSON.parse(textPost(p).body), { question: "Start over.", domain: "" });

  get(p, "ask-domain").value = manuals.id;
  await p.fire("ask-domain", "change");
  assert.equal(get(p, "ask-context-note").textContent, "");
  assert.equal(deepText(result(p)), "");
  await ask(p, "New domain.");
  assert.deepEqual(JSON.parse(textPost(p).body), { question: "New domain.", domain: manuals.id });
  await mode(p, "structured");
  assert.equal(get(p, "ask-domain").value, manuals.id);
  await ask(p, "Tell me more.");
  assert.deepEqual(latestBody(p).context, { history: exchange("New domain.", "Text reply.") });
});

test("retained cards do not supply products to a new automatic domain", async () => {
  const p = await structured(contextStatus);
  await ask(p);
  await mode(p, "text");
  await p.fire("ask-new-conversation", "click");
  assert.equal(get(p, "ask-domain").value, "");
  await refreshDomains(p, [secondStore]);
  const visibleBox = checkboxes(p)[0];
  if (visibleBox && !visibleBox.disabled) tick(visibleBox);
  await mode(p, "structured");
  assert.equal(get(p, "ask-domain").value, secondStore.id);
  p.replies.set(path, answer({ domain: secondStore.id, products: [] }));
  await ask(p, "Find another product.");
  assert.deepEqual(latestBody(p), {
    input: "Find another product.", domain: secondStore.id, store: false, include: ["all"],
  });
});

for (const agentStatus of [status, contextStatus]) {
  for (const pendingMode of ["structured", "text JSON", "text stream"]) {
    test(`sign-in clears a pending ${pendingMode} ask (${agentStatus.ask_context ? "shared" : "legacy"})`, async () => {
      const p = await structured({ ...agentStatus, stream: pendingMode === "text stream" });
      await ask(p);
      const [box] = checkboxes(p);
      tick(box);
      const structuredAsk = pendingMode === "structured";
      if (!structuredAsk) await mode(p, "text");
      const stream = pendingMode === "text stream" ? streamTextAnswer(p) : null;
      const held = stream ? null : holdTextReply(p, structuredAsk ? path : textPath);
      await ask(p, "Question on the old key.");
      const old = structuredAsk ? requests(p).at(-1) : textPost(p);
      if (held) assert.equal(held.bodyRequested, true);
      if (stream) {
        stream.send("tool", { label: "Old evidence" });
        stream.send("delta", { text: "Old draft" });
        await setImmediate();
      }
      const docs = "/v1/documents";
      p.replies.set(docs, () => new Response(null, { status: 401 }));
      await p.fire("docs-refresh", "click");
      assert.equal(get(p, "auth-bar").hidden, false);
      p.replies.set(docs, { documents: [] });
      get(p, "auth-key").value = "replacement-key";
      await p.fire("auth-save", "click");
      const busyAfterSignIn = get(p, "ask-submit").disabled;
      if (stream) {
        stream.send("done", { answer: "Late old reply." });
        stream.close();
      } else {
        held.sendBody(JSON.stringify(structuredAsk ? answer({ output_text: "Late old reply." }) : { answer: "Late old reply." }));
      }
      await setImmediate();
      assert.deepEqual({
        aborted: old.signal?.aborted,
        busyAfterSignIn,
        modeDisabled: get(p, "ask-mode").disabled,
        shown: deepText(result(p)),
        draft: deepText(get(p, "ask-live-answer")),
        evidence: deepText(get(p, "ask-evidence")) + deepText(get(p, "ask-live-evidence")),
        context: get(p, "ask-context-note").textContent,
      }, { aborted: true, busyAfterSignIn: false, modeDisabled: false, shown: "", draft: "", evidence: "", context: "" });
      await mode(p, "structured");
      p.replies.set(path, answer());
      await ask(p, "Question on the replacement key.");
      assert.equal(requests(p).at(-1).headers.Authorization, "Bearer replacement-key");
      assert.equal(Object.hasOwn(latestBody(p), "context"), false);
    });
  }
}

for (const from of ["structured", "text JSON", "text stream"]) {
  test(`switching during a pending ${from} ask aborts it and keeps earlier turns`, async () => {
    const p = await structured({ ...contextStatus, stream: from === "text stream" });
    await ask(p);
    const selected = checkboxes(p)[0];
    tick(selected);
    const previous = reading(p);
    const fromStructured = from === "structured";
    if (!fromStructured) await mode(p, "text");
    const stream = from === "text stream" ? streamTextAnswer(p) : null;
    const held = stream ? null : holdTextReply(p, fromStructured ? path : textPath);
    const lateAnswer = "Late answer must be ignored.";
    await ask(p, "Slow question.");
    if (held) assert.equal(held.bodyRequested, true);
    else {
      stream.send("delta", { text: "Draft" });
      await setImmediate();
      assert.equal(deepText(get(p, "ask-live-answer")), "Draft");
    }
    const { signal } = fromStructured ? requests(p).at(-1) : textPost(p);
    assert.equal(get(p, "ask-mode").disabled, false);
    assert.equal(get(p, "ask-submit").disabled, true);
    await mode(p, fromStructured ? "text" : "structured");
    assert.equal(signal.aborted, true);
    assert.equal(get(p, "ask-submit").disabled, false);
    assert.equal(get(p, "ask-submit").textContent, "Ask");
    assert.equal(get(p, "ask-status").textContent, "");
    assert.equal(reading(p), previous);
    assert.equal(selected.checked, true);
    assert.equal(deepText(get(p, "ask-live-answer")), "");
    if (held) held.sendBody(JSON.stringify(fromStructured ? answer({ output_text: lateAnswer }) : { answer: lateAnswer }));
    else {
      stream.send("done", { answer: lateAnswer });
      stream.close();
    }
    await setImmediate();
    assert.equal(reading(p), previous);
    await mode(p, "structured");
    p.replies.set(path, answer());
    await ask(p, "Follow up.");
    assert.deepEqual(latestBody(p).context, {
      product_ids: [selected.value], history: exchange(firstQuestion, firstSummary),
    });
  });
}

test("status losing ask_context clears shared history and restores legacy text behavior", async () => {
  for (const ask_context of [false, undefined]) {
    const p = await structured(contextStatus);
    await ask(p);
    const selected = checkboxes(p)[0];
    tick(selected);
    await mode(p, "text");
    assert.equal(get(p, "ask-new-conversation").hidden, false);
    assert.equal(selected.checked, true);
    const pending = holdTextReply(p, textPath);
    await ask(p, "Pending follow-up.");
    assert.equal(pending.bodyRequested, true);
    const { signal } = textPost(p);
    p.replies.set("/v1/agent/status", { ...status, ask_context });
    await p.fire("auth-save", "click");
    assert.equal(get(p, "ask-context-note").textContent, "");
    assert.equal(get(p, "ask-new-conversation").hidden, true);
    assert.equal(selected.checked, false);
    assert.equal(signal.aborted, true);
    pending.sendBody(JSON.stringify({ answer: "Stale context." }));
    await setImmediate();
    assert.doesNotMatch(deepText(result(p)), /Stale context/);
    p.replies.set(textPath, { answer: "Legacy text." });
    await ask(p);
    assert.deepEqual(JSON.parse(textPost(p).body), { question: firstQuestion, domain: "" });
    await mode(p, "structured");
    await ask(p);
    assert.equal(Object.hasOwn(latestBody(p), "context"), false);
  }
});

test("shared text history uses the same turn, character and byte bounds and disappears on reload", async () => {
  const p = await page(undefined, contextStatus, domains);
  const saved = [...p.storage];
  for (let n = 1; n <= 4; n++) {
    p.replies.set(textPath, { answer: `summary ${n}` });
    await ask(p, `question ${n}`);
  }
  const longAnswer = "😀".repeat(1001);
  p.replies.set(textPath, { answer: longAnswer });
  await ask(p, "Long reply?");
  assert.deepEqual(JSON.parse(textPost(p).body).context.history, [2, 3, 4].flatMap((n) => exchange(`question ${n}`, `summary ${n}`)));
  await ask(p, "Next?");
  const history = JSON.parse(textPost(p).body).context.history;
  assert.deepEqual(history, [
    { role: "user", text: "question 3" }, { role: "assistant", text: "summary 3" },
    ...exchange("question 4", "summary 4"),
    ...exchange("Long reply?", "😀".repeat(1000)),
  ]);
  p.replies.set(textPath, { answer: "short" });
  await ask(p, "x".repeat(1100));
  assert.deepEqual(JSON.parse(textPost(p).body).context.history, exchange("Next?", "😀".repeat(1000)));
  await ask(p, "After the long question?");
  assert.deepEqual(JSON.parse(textPost(p).body).context.history, exchange("x".repeat(1000), "short"));
  assert.deepEqual([...p.storage], saved);
  assert.deepEqual([...p.session], []);
  const reloaded = await page(p.storage.get(keyStore), contextStatus, domains);
  reloaded.replies.set(textPath, { answer: "Fresh page." });
  await ask(reloaded);
  assert.deepEqual(JSON.parse(textPost(reloaded).body), { question: firstQuestion, domain: "" });
});

for (const [action, reset, nextDomain] of [
  ["New conversation", (p) => get(p, "ask-new-conversation").dispatch("click"), catalogue],
  ["Changing domains", (p) => {
    const picker = get(p, "ask-domain");
    picker.value = manuals.id;
    picker.dispatch("change");
  }, manuals],
]) {
  test(`${action} aborts the pending follow-up and immediately releases Ask`, async () => {
    const p = await structured();
    await ask(p);
    const box = checkboxes(p)[0];
    tick(box);
    const reply = holdAnswer(p);
    const submit = get(p, "ask-submit");
    const status = get(p, "ask-status");
    await ask(p, "Slow follow-up.");
    const { signal } = requests(p).at(-1);
    assert.ok(latestBody(p).context.history.length > 0);
    assert.deepEqual(latestBody(p).context.product_ids, [box.value]);
    assert.equal(submit.disabled, true);
    assert.equal(submit.textContent, "Asking…");

    reset(p);
    assert.equal(submit.disabled, false);
    assert.equal(submit.textContent, "Ask");
    assert.equal(status.textContent, "");
    assert.equal(status.className, "muted");
    assert.equal(signal?.aborted, true);
    assert.equal(signal.reason.name, "AbortError");
    assert.equal(box.checked, false);
    assert.equal(get(p, "ask-context-note").textContent, "");
    assert.equal(get(p, "ask-new-conversation").hidden, true);
    const resetResult = deepText(result(p));

    reply({ output_text: "Superseded answer." });
    await setImmediate();
    assert.equal(deepText(result(p)), resetResult);
    assert.equal(status.textContent, "");
    p.replies.set(path, answer({ domain: nextDomain.id }));
    await ask(p, "Start over.");
    assert.deepEqual(latestBody(p), { input: "Start over.", domain: nextDomain.id, store: false, include: ["all"] });
  });

  test(`${action} ignores a stale successful body while the next ask is pending`, async () => {
    const p = await structured();
    await ask(p);
    const replyA = holdTextReply(p, path);
    await ask(p, "Ask A.");
    assert.equal(replyA.bodyRequested, true, "A must receive headers and start reading the body before reset");
    const signalA = requests(p).at(-1).signal;
    const submit = get(p, "ask-submit");

    reset(p);
    assert.equal(signalA.aborted, true);
    const replyB = holdAnswer(p);
    await ask(p, "Ask B.");
    assert.deepEqual(latestBody(p), { input: "Ask B.", domain: nextDomain.id, store: false, include: ["all"] });
    assert.equal(submit.disabled, true);

    replyA.sendBody(JSON.stringify(answer({ output_text: "Superseded answer A.", products: [] })));
    await setImmediate();
    assert.doesNotMatch(deepText(result(p)), /Superseded answer A/, "the superseded body must never render");
    assert.equal(get(p, "ask-context-note").textContent, "");
    assert.equal(submit.disabled, true);
    assert.equal(submit.textContent, "Asking…");
    assert.equal(get(p, "ask-status").textContent, "thinking…");

    replyB({ domain: nextDomain.id, output_text: "Current answer B." });
    await setImmediate();
    assert.match(deepText(result(p)), /Current answer B/);
    assert.equal(submit.disabled, false);
    assert.equal(submit.textContent, "Ask");

    p.replies.set(path, answer({ domain: nextDomain.id }));
    await ask(p, "Ask C.");
    assert.deepEqual(latestBody(p).context, { history: [
      { role: "user", text: "Ask B." }, { role: "assistant", text: "Current answer B." },
    ] });
  });
}

test("a domain refresh removing the selected domain aborts the follow-up and clears context", async () => {
  const p = await page(undefined, status, [catalogue, secondStore]);
  await mode(p, "structured");
  const picker = get(p, "ask-domain");
  picker.value = catalogue.id;
  await p.fire("ask-domain", "change");
  p.replies.set(path, answer());
  await ask(p);
  const box = checkboxes(p)[0];
  tick(box);
  const reply = holdAnswer(p);
  const submit = get(p, "ask-submit");
  await ask(p, "Slow follow-up.");
  const { signal } = requests(p).at(-1);
  assert.deepEqual(latestBody(p), {
    input: "Slow follow-up.", domain: catalogue.id, store: false, include: ["all"],
    context: {
      product_ids: [box.value],
      history: [{ role: "user", text: firstQuestion }, { role: "assistant", text: firstSummary }],
    },
  });
  assert.equal(signal.aborted, false);
  assert.equal(submit.disabled, true);
  assert.equal(submit.textContent, "Asking…");

  await refreshDomains(p, [secondStore]);
  assert.equal(picker.value, secondStore.id);
  assert.equal(signal.aborted, true, "losing the selected domain must abort the pending follow-up");
  assert.equal(submit.disabled, false);
  assert.equal(submit.textContent, "Ask");
  assert.equal(box.checked, false);
  assert.equal(checkboxes(p).length, 0);
  assert.equal(get(p, "ask-context-note").textContent, "");
  assert.equal(get(p, "ask-new-conversation").hidden, true);

  p.replies.set(path, answer({ domain: secondStore.id }));
  await ask(p, "Ask the remaining store.");
  assert.deepEqual(latestBody(p), { input: "Ask the remaining store.", domain: secondStore.id, store: false, include: ["all"] });
  reply({ output_text: "Superseded follow-up." });
  await setImmediate();
});

test("an aborted ask settling after a new ask starts leaves the new ask busy", async () => {
  const p = await structured();
  await ask(p);
  const replyA = holdAnswer(p);
  await ask(p, "Ask A.");
  const signalA = requests(p).at(-1).signal;
  const submit = get(p, "ask-submit");
  const status = get(p, "ask-status");

  // Dispatch both events before the aborted request's rejection can settle.
  get(p, "ask-new-conversation").dispatch("click");
  const replyB = holdAnswer(p);
  const startedB = ask(p, "Ask B.");
  assert.deepEqual(latestBody(p), { input: "Ask B.", domain: catalogue.id, store: false, include: ["all"] });
  assert.equal(signalA?.aborted, true);
  replyA({ output_text: "Superseded answer A." });
  await startedB;
  assert.equal(requests(p).at(-1).signal.aborted, false);
  assert.equal(submit.disabled, true);
  assert.equal(submit.textContent, "Asking…");
  assert.equal(status.textContent, "thinking…");
  assert.doesNotMatch(deepText(result(p)), /Superseded answer A/);

  replyB({ output_text: "Current answer B." });
  await setImmediate();
  assert.match(deepText(result(p)), /Current answer B/);
  assert.equal(submit.disabled, false);
  assert.equal(submit.textContent, "Ask");
  assert.equal(status.textContent, "Answer ready: 2 products");
});

test("structured request errors keep prior turns and ticks for a retry", async () => {
  const p = await structured();
  await ask(p);
  tick(checkboxes(p)[0]);
  for (const [code, body, message] of [
    [201, { detail: "unexpected success status" }, "unexpected success status"],
    [400, { error: "invalid_request", detail: "unknown_domain" }, "unknown_domain"],
    [400, { error: "invalid_request", detail: "max_tool_calls must be between 1 and 32" }, "max_tool_calls must be between 1 and 32"],
    [403, { error: "caller_unattested" }, "gkg could not verify the caller. Check how you signed in and try again."],
    [409, { error: "conversation_deleted" }, "The conversation was deleted. Start a new conversation and try again."],
    [502, { error: "compaction_failed" }, "gkg could not compact the conversation. Start a new conversation or shorten the question."],
    [502, { error: "agent_error" }, "gkg is unavailable right now (the agent or a graph read failed). Try again."],
    [400, { error: "invalid_request" }, "The request was rejected (HTTP 400)."],
    [413, "<html>too large</html>", "The question or conversation is too large. Shorten it or start a new conversation."],
    [502, { error: "hydration_error", detail: "graph read failed" }, "gkg is unavailable right now (the agent or a graph read failed). Try again."],
    [502, "<html>upstream failure</html>", "gkg is unavailable right now (the agent or a graph read failed). Try again."],
    [504, "<html>timeout</html>", "gkg timed out before the answer was ready. Try again or narrow the question."],
    [503, { message: "service unavailable" }, "service unavailable"],
  ]) {
    respond(p, code, body);
    const posts = p.requests.filter((r) => r.method === "POST").length;
    await ask(p, "Retry me.");
    assert.equal(p.requests.filter((r) => r.method === "POST").length, posts + 1);
    assert.equal(get(p, "ask-status").textContent, message);
    assert.equal(get(p, "ask-status").className, "muted error");
    assert.equal(checkboxes(p)[0].checked, true);
    assert.equal(get(p, "ask-context-note").textContent, "Follow-up: 1 product(s) selected (max 10) · 2 earlier turn(s)");
    const failure = get(p, "ask-failure-data");
    assert.equal(failure.children.length, 1);
    const [details] = tags(failure, "details");
    assert.ok(!details.open);
    assert.equal(deepText(withClass(details, "answer-json")), typeof body === "string" ? body : JSON.stringify(body));
  }
  p.replies.set(path, answer());
  await ask(p, "Retry me.");
  assert.deepEqual(latestBody(p).context, {
    product_ids: ["shop.example:1125"],
    history: [{ role: "user", text: firstQuestion }, { role: "assistant", text: firstSummary }],
  });
});

test("501 or agent_disabled hides structured mode and keeps the previous cards editable", async () => {
  for (const [code, body] of [[501, "<html>disabled</html>"], [502, { error: "agent_disabled" }]]) {
    const p = await structured();
    await ask(p);
    const selected = checkboxes(p)[0];
    tick(selected);
    respond(p, code, body);
    await ask(p, "Another question.");
    assert.equal(get(p, "ask-status").textContent, "Structured answers are not enabled on this server.");
    assert.equal(get(p, "ask-status").className, "muted error");
    assert.equal(get(p, "ask-mode-row").hidden, true);
    assert.equal(get(p, "ask-mode").value, "text");
    assert.equal(get(p, "ask-context-note").textContent, "");
    assert.equal(get(p, "ask-new-conversation").hidden, true);
    assert.ok(checkboxes(p).includes(selected));
    assert.equal(selected.checked, true);
    tick(selected, false);
    assert.equal(selected.checked, false);
  }
});

test("structured 401 uses the existing bearer sign-in flow", async () => {
  const p = await structured();
  const raw = '{"error":"unauthorized"}\n';
  respond(p, 401, raw);
  await ask(p);
  assert.equal(get(p, "auth-bar").hidden, false);
  assert.equal(get(p, "ask-status").textContent, "unauthorized — provide the API key");
  assert.equal(get(p, "ask-new-conversation").hidden, true);
  assert.equal(deepText(withClass(get(p, "ask-failure-data"), "answer-json")), raw);
});

test("structured Markdown renders the safe subset without HTML writes", async () => {
  const p = await structured();
  const summary = [
    "## A heading",
    "",
    "**Lamp name ** and __bold__ and *tilted* and _soft_ and _two_words_.",
    "silicone_type stays literal. * spaced* and [unsafe](javascript:evil) and [local](/relative)",
    "[safe](https://shop.example/lamp) and \x60code\x60 and \\* \\_ \\\x60 \\[ and **unclosed",
    summaryAsText + " <script>",
    "",
    "* first", "- second", "+ third",
    "",
    "1. first", "2) second",
    "",
    "---",
    "| Spec | Value |",
    "| :--- | ---: |",
    "| Material | Steel \\| wood |",
    "",
    "***",
    "| no header | first row |",
    "| **bold cell** | _soft cell_ |",
  ].join("\n");
  p.replies.set(path, answer({ output_text: summary }));
  const htmlWrites = p.innerHTMLWrites.length;
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.equal(p.innerHTMLWrites.length, htmlWrites);
  assert.equal(withClass(model, "md-h").tag, "p");
  assert.equal(deepText(withClass(model, "md-h")), "A heading");
  assert.deepEqual(tags(model, "strong").map(deepText), ["Lamp name", "bold", "bold cell"]);
  assert.deepEqual(tags(model, "em").map(deepText), ["tilted", "soft", "two_words", "soft cell"]);
  assert.deepEqual(tags(model, "code").map(deepText), ["code"]);
  assert.equal(tags(model, "br").length, 3);
  assert.deepEqual(tags(model, "ul")[0].children.map(deepText), ["first", "second", "third"]);
  assert.deepEqual(tags(model, "ol")[0].children.map(deepText), ["first", "second"]);
  assert.equal(tags(model, "hr").length, 2);
  const [withHeader, withoutHeader] = tags(model, "table");
  assert.deepEqual(tags(withHeader, "th").map(deepText), ["Spec", "Value"]);
  assert.deepEqual(tags(withHeader, "td").map(deepText), ["Material", "Steel | wood"]);
  assert.deepEqual(tags(withoutHeader, "th"), []);
  assert.deepEqual(tags(withoutHeader, "td").map(deepText), ["no header", "first row", "bold cell", "soft cell"]);
  const links = tags(model, "a");
  assert.deepEqual(links.map(deepText), ["safe"]);
  assert.equal(links[0].href, "https://shop.example/lamp");
  assert.equal(links[0].target, "_blank");
  assert.equal(links[0].rel, "noopener noreferrer");
  for (const literal of ["silicone_type", "* spaced*", "[unsafe](javascript:evil)", "[local](/relative)",
    "* _ \x60 [", "**unclosed", summaryAsText, "<script>"]) {
    assert.ok(deepText(model).includes(literal), "missing literal " + literal);
  }
  assert.deepEqual(tags(model, "img"), []);
  assert.deepEqual(tags(model, "script"), []);
});

test("nested Markdown lists render the answer and link a product mention to its card", async () => {
  const p = await structured();
  const summary = [
    "*   **Composizione e proprietà cliniche:**",
    "    *   **Luma** Flex usa la stessa matrice.",
    "    *   **Deformazione sotto compressione:** 3.0–5.5%",
    "        continuando sulla *riga successiva*.",
    "      seconda continuazione.",
    "    *   Conservare a temperatura ambiente.",
    "*   **Confezionamento:**",
    "    1.  **A:** cartucce da 50 ml.",
    "    2.  **B:** maxi cartuccia da 380 ml.",
  ].join("\n");
  p.replies.set(path, answer({ output_text: summary, products: [card(1, { title: "Luma Flex" })] }));
  const htmlWrites = p.innerHTMLWrites.length;
  await ask(p);
  const view = reading(p);
  const model = withClass(view, "answer-model");
  assert.deepEqual(model.children.map((node) => node.tag), ["ul"]);
  const [outer] = model.children;
  assert.deepEqual(outer.children.map((node) => node.tag), ["li", "li"]);
  const [composition, packaging] = outer.children;
  const nestedBullets = composition.children.find((node) => node.tag === "ul");
  const nestedNumbers = packaging.children.find((node) => node.tag === "ol");
  assert.deepEqual(nestedBullets?.children.map((node) => node.tag), ["li", "li", "li"]);
  assert.deepEqual(nestedNumbers?.children.map((node) => node.tag), ["li", "li"]);
  const continuation = nestedBullets.children[1];
  assert.equal(tags(continuation, "br").length, 2);
  assert.deepEqual(tags(continuation, "em").map(deepText), ["riga successiva"]);
  assert.match(deepText(continuation), /continuando sulla riga successiva\.seconda continuazione\./);
  assert.ok(tags(model, "#text").every((node) => !/^(?:\* |1\. )/.test(node.textContent.trimStart())));
  assert.equal(p.innerHTMLWrites.length, htmlWrites);
  const links = tags(nestedBullets.children[0], "a");
  assert.equal(links.map(deepText).join(""), "Luma Flex");
  assert.ok(links.every((link) => link.classList.contains("mention")));
  links[0].dispatch("click");
  const [target] = tags(view, "article");
  assert.equal(p.document.activeElement, target);
  assert.equal(target.scrolls.length, 1);
});

test("Markdown list continuations stop at discarded table debris", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: [
    "* Conditions", "----|", "  Warranty applies", "",
    "* Returns", "  Contact support", "|---", "  Keep your receipt",
  ].join("\n") }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(model.children.map((node) => node.tag), ["ul", "p", "ul", "p"]);
  const [conditions, warranty, returns, receipt] = model.children;
  assert.deepEqual(conditions.children.map(deepText), ["Conditions"]);
  assert.equal(deepText(warranty), "  Warranty applies");
  assert.deepEqual(returns.children.map(deepText), ["ReturnsContact support"]);
  assert.equal(tags(returns, "br").length, 1);
  assert.equal(deepText(receipt), "  Keep your receipt");
});

test("nested Markdown lists use four columns per tab and restart when the list type changes", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: [
    "- Root", "\t3.\tThree", "    4) Four", " \t5. Five", "\t+ Bullet", "    7. Seven", "- Sibling",
  ].join("\n") }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(model.children.map((node) => node.tag), ["ul"]);
  const [root, sibling] = model.children[0].children;
  const lists = root.children.filter((node) => node.nodeType === 1);
  assert.deepEqual(lists.map((node) => node.tag), ["ol", "ul", "ol"]);
  assert.deepEqual(lists.map((node) => node.children.map(deepText)), [["Three", "Four", "Five"], ["Bullet"], ["Seven"]]);
  assert.equal(lists[0].start, 3);
  assert.equal(lists[2].start, 7);
  assert.equal(deepText(sibling), "Sibling");
});

test("a tab nests a Markdown bullet two columns deeper than a two-space bullet", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: "* Root\n  * Child\n\t* Grandchild" }));
  await ask(p);
  const lists = tags(withClass(reading(p), "answer-model"), "ul");
  assert.deepEqual(lists.map((list) => list.children.length), [1, 1, 1]);
  const [root, child, grandchild] = lists.map((list) => list.children[0]);
  assert.equal(lists[1].parentNode, root);
  assert.equal(lists[2].parentNode, child);
  assert.equal(deepText(grandchild), "Grandchild");
});

test("a shallower continuation line joins the list item at its indentation", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: "* parent\n    * child\n  back to parent" }));
  await ask(p);
  const [outer] = tags(withClass(reading(p), "answer-model"), "ul");
  const [parentItem] = outer.children;
  const [childList] = tags(parentItem, "ul");
  assert.ok(deepText(parentItem).includes("back to parent"), "continuation belongs to the parent item");
  assert.ok(!deepText(childList).includes("back to parent"), "continuation must not join the child item");
});

test("nested Markdown ordered lists set only valid nondefault starts", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: [
    "* Parent\n  2147483648. Child", "* Parent\n  2147483647. Limit", "* Parent\n  3. x",
    "* Parent\n  0. Zero", "* Parent\n  1. First",
  ].join("\n\n") }));
  await ask(p);
  const lists = tags(withClass(reading(p), "answer-model"), "ol");
  assert.deepEqual(lists.map((list) => list.start), [undefined, 2147483647, 3, 0, undefined]);
  assert.deepEqual(lists.map((list) => list.children.map(deepText)), [["Child"], ["Limit"], ["x"], ["Zero"], ["First"]]);
});

test("nested Markdown lists clamp to four levels and use the nearest shallower level for an unmatched outdent", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: [
    "* Root", " * One-column shift", "   * Second level", "       * Third level", "         * Fourth level",
    "           * Clamped", "             * Also clamped", "     * Nearest level", "* Root sibling",
  ].join("\n") }));
  await ask(p);
  const lists = tags(withClass(reading(p), "answer-model"), "ul");
  assert.equal(lists.length, 4);
  assert.deepEqual(lists.map((list) => list.children.length), [3, 2, 1, 3]);
  assert.equal(deepText(lists[0].children[0]), "Root");
  assert.equal(deepText(lists[0].children[2]), "Root sibling");
  assert.equal(deepText(lists[1].children[1]), "Nearest level");
  assert.deepEqual(lists[3].children.map(deepText), ["Fourth level", "Clamped", "Also clamped"]);
});

test("indented Markdown lists and continuations respect block boundaries in source excerpts", async () => {
  const p = await structured();
  p.replies.set(path, answer({ passages: [{ document_id: "doc-a", excerpts: [{ text: [
    "    * Indented root", "  * Shallower root item", "    * Nested item", "    *literal marker", "    1.no space",
    " \t", "    After the blank", "\t- New list", "Plain paragraph", "    Also a paragraph",
    "## Heading", "---", "| A | B |",
  ].join("\n") }] }] }));
  await ask(p);
  const excerpt = withClass(reading(p), "answer-excerpt");
  assert.deepEqual(excerpt.children.map((node) => node.tag), ["ul", "p", "ul", "p", "p", "hr", "div"]);
  const [first, indentedParagraph, second, paragraph] = excerpt.children;
  const [root, shallower] = first.children;
  assert.equal(deepText(root), "Indented root");
  const [nested] = tags(shallower, "ul");
  assert.equal(deepText(nested), "Nested item*literal marker1.no space");
  assert.equal(tags(nested, "br").length, 2);
  assert.equal(deepText(indentedParagraph), "    After the blank");
  assert.equal(deepText(second), "New list");
  assert.equal(deepText(paragraph), "Plain paragraph    Also a paragraph");
});

test("product mentions match within individual Markdown list items", async () => {
  const p = await structured();
  p.replies.set(path, answer({
    output_text: "* Luma\n    * Flex\n    * Beacon Mini",
    products: [card(1, { title: "Luma" }), card(2, { title: "Flex" }), card(3, { title: "LumaFlex" }),
      card(4, { title: "Beacon Mini" })],
  }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(tags(model, "a").map(deepText), ["Luma", "Flex", "Beacon Mini"]);
  const [root] = model.children[0].children;
  const [nested] = tags(root, "ul");
  assert.deepEqual(nested?.children.map((item) => tags(item, "a").map(deepText)), [["Flex"], ["Beacon Mini"]]);
});

test("Markdown tables keep dash-valued data and recognize a separator only in the second row", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: [
    "| Spec | Value |", "| -- | 20 N |", "| -- | -- |",
    "",
    "| Spec | Value |", "| :-- | --: |", "| -- | 20 N |", "| -- | -- |",
  ].join("\n") }));
  await ask(p);
  const [withoutHeader, withHeader] = tags(withClass(reading(p), "answer-model"), "table");
  assert.deepEqual(tags(withoutHeader, "th").map(deepText), []);
  assert.deepEqual(tags(withoutHeader, "td").map(deepText), ["Spec", "Value", "--", "20 N", "--", "--"]);
  assert.deepEqual(tags(withHeader, "th").map(deepText), ["Spec", "Value"]);
  assert.deepEqual(tags(withHeader, "td").map(deepText), ["--", "20 N", "--", "--"]);
});

test("Markdown tables keep complete rows that fail separator validation", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: "| Input | Output |\n| : | - |\n\n| Input | Output |\n| :-- |" }));
  await ask(p);
  const tables = tags(withClass(reading(p), "answer-model"), "table");
  assert.deepEqual(tables.map((table) => tags(table, "th").map(deepText)), [[], []]);
  assert.deepEqual(tables.map((table) => tags(table, "tr").map((row) => row.children.map(deepText))), [
    [["Input", "Output"], [":", "-"]],
    [["Input", "Output"], [":--"]],
  ]);
});

test("Markdown horizontal rules end tables without a blank line", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: "| A | B |\n---\n| C | D |\n***  \n| E | F |" }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(model.children.map((node) => node.tag), ["div", "hr", "div", "hr", "div"]);
  assert.deepEqual(tags(model, "table").map((table) => tags(table, "td").map(deepText)), [
    ["A", "B"], ["C", "D"], ["E", "F"],
  ]);
});

test("Markdown tables discard an incomplete delimiter immediately after a header candidate", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: [
    "| Spec | Value |", "----|", "| Force | 20 N |",
    "",
    "| Spec | Value |", "|---", "| Force | 20 N |",
  ].join("\n") }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(model.children.map((node) => node.className), ["md-table", "md-table"]);
  for (const table of tags(model, "table")) {
    assert.deepEqual(tags(table, "th"), []);
    assert.deepEqual(tags(table, "td").map(deepText), ["Spec", "Value", "Force", "20 N"]);
  }
});

test("Markdown tables drop incomplete delimiters between data rows", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: "| Spec | Value |\n----|\n| Force | 20 N |\n|---\n--|--\n| Width | 5 cm |" }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(model.children.map((node) => node.className), ["md-table"]);
  assert.deepEqual(tags(model, "th"), []);
  assert.deepEqual(tags(model, "td").map(deepText), ["Spec", "Value", "Force", "20 N", "Width", "5 cm"]);
});

test("Markdown drops leading delimiter debris from a chunk boundary before a table", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: ["----|", "| Cartridge | X1 |", "| Maxi pack | X2 |", "", "Plain --- text | stays"].join("\n") }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(model.children.map((node) => node.className), ["md-table", ""]);
  assert.deepEqual(tags(model, "td").map(deepText), ["Cartridge", "X1", "Maxi pack", "X2"]);
  assert.ok(!deepText(model).includes("----|"));
  assert.ok(deepText(model).includes("Plain --- text | stays"));
});

test("product mentions respect boundaries and scroll to matching cards with motion preferences", async () => {
  const p = await structured();
  p.replies.set(path, answer({
    output_text: "Try **lamp PRO max ** or Lamp Pro. xLamp Pro, Lamp Pro2, éLamp Pro, x**Lamp Pro**, " +
      "**Lamp Pro**2, LED and [Lamp Pro](https://shop.example/catalogue).",
    products: [card(1, { title: "Lamp Pro" }), card(2, { title: "LED" })],
    alternatives: [card(3, { title: "Lamp Pro Max" })],
  }));
  await ask(p);
  const view = reading(p);
  const model = withClass(view, "answer-model");
  const links = tags(model, "a").filter((node) => node.classList.contains("mention"));
  assert.deepEqual(links.map(deepText), ["lamp PRO max", "Lamp Pro"]);
  assert.deepEqual(links.map((link) => link.href), ["#", "#"]);
  assert.equal(tags(model, "a").length, 3);
  const cards = tags(view, "article");
  assert.deepEqual(cards.map((node) => node.id), ["answer-card-0", "answer-card-1", "answer-card-2"]);
  links[0].dispatch("click");
  assert.equal(cards[2].scrolls[0].block, "nearest");
  assert.equal(cards[2].scrolls[0].behavior, "smooth");
  assert.equal(cards[2].classList.contains("is-targeted"), true);
  assert.equal(cards[0].classList.contains("is-targeted"), false);
  assert.equal([...p.timers.values()][0].delay, 1600);
  p.runTimers();
  assert.equal(cards[2].classList.contains("is-targeted"), false);
  p.motion.reduced = true;
  links[1].dispatch("click");
  assert.equal(cards[0].scrolls[0].block, "nearest");
  assert.notEqual(cards[0].scrolls[0].behavior, "smooth");
});

test("product mentions resolve across inline formatting and keep existing links intact", async () => {
  const p = await structured();
  p.replies.set(path, answer({
    output_text: "**Lamp Pro** Max and Lamp Pro. Desk Clip Set Deluxe. " +
      "Lamp [Pro](https://shop.example/catalogue) Max. Lamp\nPro.",
    products: [card(1, { title: "Lamp Pro" }), card(2, { title: "Desk Clip" })],
    alternatives: [card(3, { title: "Lamp Pro Max" }), card(4, { title: "Clip Set Deluxe" })],
  }));
  await ask(p);
  const view = reading(p);
  const model = withClass(view, "answer-model");
  const links = tags(model, "a");
  assert.deepEqual(links.map(deepText), ["Lamp Pro", " Max", "Lamp Pro", "Clip Set Deluxe", "Pro"]);
  assert.equal(links[0].parentNode.tag, "strong");
  assert.equal(links[1].parentNode.tag, "p");
  assert.equal(links[4].href, "https://shop.example/catalogue");
  assert.equal(links[4].classList.contains("mention"), false);
  const [shortCard, overlapCard, longCard, longestOverlapCard] = tags(view, "article");
  links[0].dispatch("click");
  assert.equal(longCard.scrolls.length, 1);
  links[1].dispatch("click");
  assert.equal(longCard.scrolls.length, 2);
  assert.equal(shortCard.scrolls.length, 0);
  links[2].dispatch("click");
  assert.equal(shortCard.scrolls.length, 1);
  links[3].dispatch("click");
  assert.equal(longestOverlapCard.scrolls.length, 1);
  assert.equal(overlapCard.scrolls.length, 0);
});

test("product mention activation focuses its card before scrolling", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: "Try Lamp Pro.", products: [card(1, { title: "Lamp Pro" })] }));
  await ask(p);
  const view = reading(p);
  const mention = withClass(view, "mention");
  const [article] = tags(view, "article");
  mention.focus();
  mention.dispatch("click");
  assert.ok(p.document.activeElement === article, "mention activation must focus the target card");
  assert.equal(article.tabIndex, -1);
  assert.equal(article.focusOptions.preventScroll, true);
  assert.equal(article.focusedOnScroll, true);
});

test("product mentions treat combining marks as word characters", async () => {
  const p = await structured();
  p.replies.set(path, answer({
    output_text: "éLamp Pro, e\u0301Lamp Pro, and Lamp Pro.",
    products: [card(1, { title: "Lamp Pro" })],
  }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(tags(model, "a").map(deepText), ["Lamp Pro"]);
});

test("the structured live region announces completion counts and incomplete outcomes", async () => {
  const p = await structured();
  const source = { chunk_id: "chunk-a", document_id: "doc-a" };
  for (const [fields, expected] of [
    [{ alternatives: [card(1), card(2)], passages: [source, { chunk_id: "chunk-b", document_id: "doc-b" }] },
      "Answer ready: 2 products, 2 alternatives, 2 sources"],
    [{ products: [card(1)] }, "Answer ready: 1 product"],
    [{ products: [], passages: [source] }, "Answer ready: 1 source"],
    [{ products: [] }, "Answer ready: no products"],
    [{ status: "incomplete", warnings: ["truncated"] }, "Partial answer: reply cut short"],
    [{ status: "incomplete", warnings: [] }, "Partial answer"],
  ]) {
    p.replies.set(path, answer(fields));
    await ask(p);
    const live = get(p, "ask-status");
    assert.equal(live.textContent, expected);
    assert.equal(live.className, "muted");
  }
});

test("the structured live region announces an alternatives-only answer", async () => {
  const p = await structured();
  p.replies.set(path, answer({ products: [], alternatives: [card(1)] }));
  await ask(p);
  assert.equal(get(p, "ask-status").textContent, "Answer ready: 1 alternative");
  assert.deepEqual(checkboxes(p).map((box) => box.value), ["shop.example:1"]);
});

test("structured run status shows elapsed time, warning words and empty results", async () => {
  const p = await structured();
  for (const [status, warnings, label, warningText] of [
    ["completed", [], "Complete", null],
    ["incomplete", ["truncated", "future_code"], "Partial: reply cut short", "reply cut short, future_code"],
  ]) {
    p.replies.set(path, answer({
      status, warnings, products: [], trace: { steps: 2, ms: 3300, tools: ["find_products", "get_product"] },
      usage: { input_tokens: 91, output_tokens: 15, total_tokens: 106, steps: 3, tool_calls: 2, estimated: true },
    }));
    await ask(p);
    assert.equal(deepText(withClass(result(p), "answer-status-pill")), label);
    assert.match(deepText(result(p)), /3\.3 s/);
    const view = reading(p);
    assert.match(deepText(view), /No products cited\./);
    assert.match(deepText(view), /find_products › get_product/);
    assert.match(deepText(view), /3 steps.*2 tool calls.*106 tokens.*91 input.*15 output.*estimated/);
    assert.match(deepText(view), /dropped 2 not returned, 1 not found/);
    assert.match(deepText(withClass(view, "answer-model")), /Here are two lamps/);
    assert.equal(tags(view, "article").length, 0);
    assert.ok(!tags(view, "h3").some((node) => deepText(node) === "Sources"));
    if (warningText) assert.ok(deepText(view).includes(warningText));
    else assert.doesNotMatch(deepText(view), /Warnings/);
  }
});

test("product cards disclose extra specs, notes, omissions and reader links", async () => {
  const p = await structured();
  const passage = { chunk_id: "chunk-manual", document_id: "doc/manual", document_title: "Desk lamp guide" };
  const feature = (name) => ({ source_key: name, raw: "graph value" });
  p.replies.set(path, answer({
    products: [card(1, {
      features: [brightness, finish, ...["Mount", "Switch", "Cable", "Base"].map(feature)],
      features_omitted: 3, texts_omitted: 2,
      texts: [{ key: "care_instructions", text: "*wipe with a dry cloth*", excerpt_cut: true }],
      passage_ids: [passage.chunk_id, "missing-chunk"],
      link: "javascript:evil", price: "PRICE-MARKER",
    }), card(2, { category: "", subcategory: "Floor lamps" }),
    card(3, { features: [], texts_omitted: 1 })],
    passages: [passage],
  }));
  await ask(p);
  const [first, second, third] = tags(reading(p), "article");
  assert.match(deepText(first), /Lighting › Desk lamps/);
  assert.match(deepText(second), /Floor lamps/);
  assert.doesNotMatch(deepText(second), /›/);
  const [visible, rest] = tags(first, "dl");
  assert.equal(visible.parentNode, first);
  assert.deepEqual(tags(visible, "dt").map(deepText), ["Brightness", "finish", "Mount", "Switch"]);
  assert.deepEqual(tags(visible, "dd").map(deepText), ["100 lm, 200 lm", "Matte", "graph value", "graph value"]);
  assert.deepEqual(tags(rest, "dt").map(deepText), ["Cable", "Base"]);
  const [details] = tags(first, "details");
  assert.equal(rest.parentNode, details);
  assert.ok(!details.open);
  assert.equal(deepText(details.children[0]), "2 more specs, 1 note, 1 source");
  assert.match(deepText(details), /Notescare instructions\*wipe with a dry cloth\*…/);
  assert.match(deepText(details), /3 more not returned/);
  assert.match(deepText(details), /2 more not returned/);
  assert.doesNotMatch(deepText(first), /PRICE-MARKER/);
  assert.equal(tags(first, "h4")[0].children.length, 0);
  assert.equal(tags(second, "details").length, 0);
  assert.deepEqual(tags(third, "summary").map(deepText), ["1 more not returned"]);
  const [link] = tags(details, "a");
  assert.equal(deepText(link), passage.document_title);
  link.dispatch("click");
  await setImmediate();
  assert.ok(p.requests.some((r) => r.path === "/v1/documents/doc%2Fmanual/content"));
  assert.equal(get(p, "reader").hidden, false);
});

test("product card notes remove a repeated key prefix from the displayed text", async () => {
  const p = await structured();
  p.replies.set(path, answer({ products: [card(1, { texts: [
    { key: "impression_precision", text: "impression precision: designed for precise reproduction" },
    { key: "beam_width", text: "Beam Width:   measured at the shade", excerpt_cut: true },
    { key: "care_instructions", text: "Follow the care instructions: wipe with a dry cloth" },
  ] })] }));
  await ask(p);
  const [article] = tags(reading(p), "article");
  const notes = descendants(article).filter((node) => node.classList.contains("answer-note"));
  assert.deepEqual(notes.map(deepText), [
    "designed for precise reproduction", "measured at the shade…",
    "Follow the care instructions: wipe with a dry cloth",
  ]);
  assert.equal(deepText(withClass(article, "answer-note-key")), "impression precision");
});

test("comparison counts differing rows and filters with row and column headers", async () => {
  const p = await structured();
  const [first, second] = [card(1), card(2)];
  p.replies.set(path, answer({
    products: [first, second],
    comparison: {
      product_ids: [first.product_id, second.product_id],
      rows: [
        { feature_id: "equal", cells: { [first.product_id]: [brightness], [second.product_id]: [brightness] } },
        { feature_id: "some-missing", cells: { [first.product_id]: [finish], [second.product_id]: null } },
        { feature_id: "all-missing", cells: { [first.product_id]: null, [second.product_id]: null } },
        { feature_id: "unequal", cells: { [first.product_id]: [finish], [second.product_id]: [brightness] } },
      ],
    },
  }));
  await ask(p);
  const view = reading(p);
  assert.match(deepText(view), /4 specs, 2 differ/);
  const [table] = tags(view, "table");
  const [thead, tbody] = table.children;
  assert.deepEqual(thead.children[0].children.map(deepText), ["Feature", first.title, second.title]);
  assert.ok(thead.children[0].children.every((th) => th.tag === "th" && th.scope === "col"));
  assert.deepEqual(tbody.children.map((row) => deepText(row.children[0])), [
    "Brightness", "some-missing", "all-missing", "unequal",
  ]);
  assert.ok(tbody.children.every((row) => row.children[0].tag === "th" && row.children[0].scope === "row"));
  assert.deepEqual(tbody.children.map((row) => row.classList.contains("differs")), [false, true, false, true]);
  const label = tags(view, "label").find((node) => deepText(node) === "Only differences");
  assert.ok(label);
  const [filter] = tags(label, "input");
  tick(filter);
  assert.deepEqual(tbody.children.map((row) => row.hidden), [true, false, true, false]);
  tick(filter, false);
  assert.ok(tbody.children.every((row) => !row.hidden));
});

test("legacy answers without sources disclose dates, product associations and Markdown excerpts", async () => {
  const p = await structured();
  p.replies.set(path, answer({
    passages: [
      { chunk_id: "chunk-a", document_id: "doc-a", document_title: "Lamp handbook",
        document_date: "2026-11-21T12:00:00Z",
        links: [{ product_id: "shop.example:1125" }, { product_id: "shop.example:unknown" }],
        excerpts: [{ text: "## Cleaning\n\n| Action | Item |\n| Wipe | **Lamp** |" }] },
      { chunk_id: "chunk-b", document_id: "doc-b", source: "Fixture source", document_date: "not-a-date" },
    ],
  }));
  await ask(p);
  const sources = withClass(reading(p), "answer-sources");
  const [first, second] = tags(sources, "details");
  assert.equal(first.open, true);
  assert.ok(!second.open);
  assert.match(deepText(first.children[0]), /Lamp handbook/);
  assert.match(deepText(first.children[0]), /21 Nov 2026/);
  assert.match(deepText(first.children[0]), /Linked to: Lamp 1125, shop\.example:unknown/);
  assert.deepEqual(tags(second.children[0], "time"), []);
  assert.equal(deepText(second.children[0]), "Fixture source");
  const excerpts = withClass(first, "answer-excerpts");
  assert.equal(deepText(withClass(excerpts, "md-h")), "Cleaning");
  assert.equal(tags(excerpts, "table").length, 1);
  assert.deepEqual(tags(excerpts, "strong").map(deepText), ["Lamp"]);
});

function splitCatalogueFixture() {
  // Keys are opaque to the UI: no client logic may parse or rebuild them.
  const key = "opaque-part-key";
  const parts = [
    { document_id: "doc/acme-1", title: "Acme Catalogue p001 008", source: "fixtures/acme-catalogue-p001-008",
      label: "pp. 1–8", page_start: 1, page_end: 8, passage_ids: ["a1", "a1-extra"] },
    { document_id: "doc/acme-2", title: "Acme Catalogue p009 016", source: "fixtures/acme-catalogue-p009-016",
      label: "pp. 9–16", page_start: 9, page_end: 16, passage_ids: ["a2"] },
  ];
  const partPassage = (id, part, product, text) => ({
    chunk_id: id, document_id: part.document_id, document_title: part.title, source: part.source,
    part: { source_key: key, page_start: part.page_start, page_end: part.page_end },
    links: [{ product_id: product }], excerpts: [{ text }],
  });
  const manual = { chunk_id: "manual", document_id: "doc-manual", document_title: "Fixture Manual",
    document_date: "2026-11-21T12:00:00Z", links: [{ product_id: "shop.example:2" }],
    excerpts: [{ text: "Ordinary excerpt." }] };
  return {
    products: [card(1, { passage_ids: ["manual", "a1", "a1-extra"] }), card(2, { passage_ids: ["a2"] })],
    passages: [
      partPassage("a2", parts[1], "shop.example:2", "Second part."),
      partPassage("a1", parts[0], "shop.example:1", "First excerpt."),
      partPassage("a1-extra", parts[0], "shop.example:1", "Another excerpt."),
      manual,
    ],
    sources: [
      { key, kind: "part", title: "Acme <Catalogue>", documents: parts },
      { key: "opaque-passage-key", kind: "passage", title: manual.document_title, documents: [{
        document_id: manual.document_id, title: manual.document_title, source: "", label: "",
        page_start: null, page_end: null, passage_ids: [manual.chunk_id],
      }] },
    ],
  };
}

test("split catalogue sources show ordered ranges and each card links only to its cited part", async () => {
  const p = await structured();
  p.replies.set(path, answer(splitCatalogueFixture()));
  await ask(p);
  assert.equal(get(p, "ask-status").textContent, "Answer ready: 2 products, 2 sources");

  const view = reading(p);
  const [group, manual, ...extra] = tags(withClass(view, "answer-sources"), "details");
  assert.equal(extra.length, 0);
  assert.equal(group.open, true);
  assert.equal(manual.open, false);
  const [heading] = tags(group, "summary");
  assert.equal(heading.childNodes[0].nodeType, 3);
  assert.equal(heading.childNodes[0].textContent, "Acme <Catalogue>");
  assert.deepEqual(tags(heading, "a"), []);
  const linked = deepText(withClass(heading, "answer-source-links"));
  assert.match(linked, /^Linked to: /);
  assert.deepEqual(linked.slice("Linked to: ".length).split(", ").sort(), ["Lamp 1", "Lamp 2"]);
  assert.deepEqual(tags(manual, "summary").map((summary) => tags(summary, "a").map(deepText)), [["Fixture Manual"]]);
  assert.equal(deepText(tags(manual, "time")[0]), "21 Nov 2026");
  assert.equal(deepText(withClass(manual, "answer-source-links")), "Linked to: Lamp 2");
  assert.equal(deepText(withClass(manual, "answer-excerpts")), "Ordinary excerpt.");

  const rangeLinks = tags(group, "a");
  assert.deepEqual(rangeLinks.map(deepText), ["pp. 1–8", "pp. 9–16"]);
  const [cardX, cardY] = tags(view, "article");
  assert.deepEqual(tags(cardX, "summary").map(deepText), ["2 sources"]);
  assert.deepEqual(tags(cardY, "summary").map(deepText), ["1 source"]);
  const xLinks = tags(withClass(cardX, "answer-card-sources"), "a");
  const yLinks = tags(withClass(cardY, "answer-card-sources"), "a");
  assert.deepEqual(xLinks.map(deepText), ["pp. 1–8", "Fixture Manual"]);
  assert.deepEqual(yLinks.map(deepText), ["pp. 9–16"]);

  for (const [link, id, encodedID, title] of [
    [rangeLinks[0], "doc/acme-1", "doc%2Facme-1", "Acme Catalogue p001 008"],
    [rangeLinks[1], "doc/acme-2", "doc%2Facme-2", "Acme Catalogue p009 016"],
    [xLinks[0], "doc/acme-1", "doc%2Facme-1", "Acme Catalogue p001 008"],
    [yLinks[0], "doc/acme-2", "doc%2Facme-2", "Acme Catalogue p009 016"],
  ]) {
    assert.equal(link.title, title);
    const readerPath = `/v1/documents/${encodedID}/content`;
    p.replies.set(readerPath, { document: { id, title } });
    const before = p.requests.length;
    link.dispatch("click");
    await setImmediate();
    assert.deepEqual(p.requests.slice(before).map((r) => [r.method, r.path]), [["GET", readerPath]]);
    assert.equal(get(p, "reader-title").textContent, title);
  }
});

test("two cards citing different chunks of one part each show a single member link", async () => {
  const p = await structured();
  const { passages, sources } = splitCatalogueFixture();
  const [group] = sources;
  const [member] = group.documents;
  p.replies.set(path, answer({
    products: [card(1, { passage_ids: ["a1"] }), card(2, { passage_ids: ["a1-extra"] })],
    passages: [
      passages[1], { ...passages[2], links: [{ product_id: "shop.example:2" }] },
    ],
    sources: [{ ...group, documents: [member] }],
  }));
  await ask(p);
  const view = reading(p);
  for (const article of tags(view, "article")) {
    assert.deepEqual(tags(article, "summary").map(deepText), ["1 source"]);
    assert.deepEqual(tags(withClass(article, "answer-card-sources"), "a").map(deepText), ["pp. 1–8"]);
  }
  const entries = tags(withClass(view, "answer-sources"), "details");
  assert.equal(entries.length, 1);
  assert.deepEqual(tags(entries[0], "a").map(deepText), ["pp. 1–8"]);
  assert.deepEqual(descendants(entries[0]).filter((node) => node.classList.contains("answer-excerpt")).map(deepText),
    ["First excerpt.", "Another excerpt."]);
});

test("ordered source excerpts preserve their opening step number", async () => {
  const p = await structured();
  p.replies.set(path, answer({ passages: [{
    chunk_id: "chunk-a", document_id: "doc-a",
    excerpts: [{ text: "7. Disconnect power\n8) Replace the bulb\n\n1. Test the lamp" }],
  }] }));
  await ask(p);
  const excerpts = withClass(reading(p), "answer-excerpts");
  const [middle, beginning] = tags(excerpts, "ol");
  assert.equal(middle.start, 7);
  assert.deepEqual(middle.children.map(deepText), ["Disconnect power", "Replace the bulb"]);
  assert.equal(beginning.start, undefined);
});

test("Markdown converts supported inline math commands and keeps literal prices", async () => {
  const p = await structured();
  p.replies.set(path, answer({
    output_text: "($\\le 0,4\\%$)\n\n$5 and $6\n\n**$7 \\geq 6$** and \x60$\\le 3$\x60",
    passages: [{ chunk_id: "chunk-a", document_id: "doc-a", excerpts: [
      { text: "$2 \\ge 1 \\pm 1 \\times 3 \\approx 4\\,kg \\leq 5\\left$" },
    ] }],
  }));
  await ask(p);
  const view = reading(p);
  const model = withClass(view, "answer-model");
  const [formula, prices] = tags(model, "p");
  assert.equal(deepText(formula), "(≤ 0,4%)");
  assert.equal(deepText(prices), "$5 and $6");
  assert.equal(deepText(tags(model, "strong")[0]), "7 ≥ 6");
  assert.equal(deepText(tags(model, "code")[0]), "$\\le 3$");
  assert.equal(deepText(withClass(view, "answer-excerpts")), "2 ≥ 1 ± 1 × 3 ≈ 4\u2009kg ≤ 5\\left");
});

test("Markdown math preserves same-line prices around code spans", async () => {
  const p = await structured();
  const price = "Price $5, use `\\le`, or $6.";
  p.replies.set(path, answer({ output_text: `${price}\n\n**${price}**\n\n($\\le 0,4\\%$)` }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.deepEqual(tags(model, "p").map(deepText), ["Price $5, use \\le, or $6.", "Price $5, use \\le, or $6.", "(≤ 0,4%)"]);
  assert.deepEqual(tags(model, "code").map(deepText), ["\\le", "\\le"]);
  assert.equal(tags(model, "code")[1].parentNode.tag, "strong");
});

test("Markdown math preserves same-line prices around links", async () => {
  const p = await structured();
  p.replies.set(path, answer({ output_text: "Price $5, see [\\le](https://shop.example/guide), or $6." }));
  await ask(p);
  const model = withClass(reading(p), "answer-model");
  assert.equal(deepText(model), "Price $5, see \\le, or $6.");
  const [link] = tags(model, "a");
  assert.equal(deepText(link), "\\le");
  assert.equal(link.href, "https://shop.example/guide");
});

test("Data view preserves selections, copies and downloads exact JSON, and resets on a new answer", async () => {
  const p = await structured();
  const payload = answer({
    output_text: 'A "quoted" résumé with {"braces": true}.',
    Extra: { "a\"b": null, value: -1.25e-8 },
    tool_calls: [{ tool: "search", arguments: { limit: "unsafe-integer" } }],
  });
  const expected = ` ${JSON.stringify(payload, null, 2).replace('"unsafe-integer"', "9007199254740993")}\r\n`;
  respond(p, 200, expected);
  await ask(p);
  const view = reading(p);
  const buttons = tags(result(p), "button");
  const [readButton, dataButton, copy] = ["Answer", "Data", "Copy JSON"].map((label) =>
    buttons.find((button) => deepText(button) === label));
  assert.ok(readButton && dataButton && copy);
  const data = withClass(result(p), "answer-data");
  const pre = withClass(data, "answer-json");
  const selected = checkboxes(p)[0];
  tick(selected);
  assert.equal(view.hidden, false);
  assert.equal(data.hidden, true);
  assert.equal(readButton["aria-pressed"], "true");
  assert.equal(dataButton["aria-pressed"], "false");
  dataButton.dispatch("click");
  assert.equal(view.hidden, true);
  assert.equal(data.hidden, false);
  assert.equal(readButton["aria-pressed"], "false");
  assert.equal(dataButton["aria-pressed"], "true");
  assert.equal(deepText(pre), expected);
  assert.ok(deepText(withClass(pre, "json-key")).startsWith('"'));
  assert.match(deepText(withClass(pre, "json-string")), /"/);
  assert.ok(descendants(pre).some((node) => node.classList.contains("json-value") && deepText(node) === "null"));
  assert.ok(descendants(pre).some((node) => node.classList.contains("json-value") && deepText(node) === "-1.25e-8"));
  assert.match(deepText(withClass(data, "answer-json-toolbar")), /\d+\.\d KB/);
  await copy.dispatch("click");
  assert.deepEqual(p.clipboard.writes, [expected]);
  assert.equal(deepText(copy), "Copied");
  assert.equal([...p.timers.values()][0].delay, 1500);
  p.runTimers();
  assert.equal(deepText(copy), "Copy JSON");
  p.clipboard.failure = new Error("clipboard denied");
  await copy.dispatch("click");
  assert.match(deepText(withClass(data, "answer-json-toolbar")), /Copy failed: select the text below/);
  const download = tags(data, "a").find((node) => deepText(node) === "Download JSON");
  assert.equal(download.download, "gkg-answer.json");
  const url = download.href;
  const file = resolveObjectURL(url);
  assert.equal(file.type, "application/json");
  assert.equal(await file.text(), expected);
  readButton.dispatch("click");
  assert.equal(data.hidden, true);
  assert.equal(view.hidden, false);
  assert.equal(selected.checked, true);
  dataButton.dispatch("click");
  p.replies.set(path, answer({ output_text: "New answer" }));
  await ask(p, "Try again?");
  assert.deepEqual(latestBody(p).context.product_ids, [selected.value]);
  assert.equal(reading(p).hidden, false);
  assert.equal(withClass(result(p), "answer-data").hidden, true);
  assert.equal(resolveObjectURL(url), undefined);
  const nextURL = tags(withClass(result(p), "answer-data"), "a")[0].href;
  await mode(p, "text");
  assert.equal(resolveObjectURL(nextURL), undefined);
});
