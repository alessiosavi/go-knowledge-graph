import assert from "node:assert/strict";
import test from "node:test";
import { setImmediate } from "node:timers/promises";
import { deepText, holdJSONReply, page } from "./page.mjs";

const path = "/v1/agent/answer";
const status = { enabled: true, answer: true };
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
    contract: "gkg-answer/1", domain: catalogue.id, summary: firstSummary, complete: true, warnings: [],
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
    const textPath = "/v1/agent/ask" + (stream ? "/stream" : "");
    const reply = { answer: "Text answer" };
    p.replies.set(textPath, stream
      ? () => new Response(`event: done\ndata: ${JSON.stringify(reply)}\n\n`)
      : reply);
    await ask(p);
    assert.deepEqual(p.requests.filter((r) => r.method === "POST").map((r) => r.path), [textPath]);
    assert.deepEqual(JSON.parse(p.requests.find((r) => r.path === textPath).body), { question: firstQuestion, domain: "" });
    assert.equal(deepText(result(p)), "Text answer");
    assert.equal(get(p, "ask-download").hidden, false);
  }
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

test("a 501 agent_disabled fallback restores All domains for the next text ask", async () => {
  const p = await structured();
  assert.equal(get(p, "ask-domain").value, catalogue.id);
  respond(p, 501, { error: "agent_disabled" });
  await ask(p);
  assert.equal(get(p, "ask-mode").value, "text");
  await ask(p, "Try text.");
  assert.equal(textAskDomain(p), "");
});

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
  assert.deepEqual(latestBody(single), { question: firstQuestion, domain: catalogue.id });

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
    question: firstQuestion, domain: manuals.id,
    generation: { temperature: 0, top_p: 0.5, reasoning_effort: "low" },
  });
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
    summary: summaryAsText, complete: false, warnings: ["truncated", "budget_final"],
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

  const actual = deepText(result(p));
  for (const phrase of [
    "Summary (unverified model text)", summaryAsText, "Partial answer: the reply was cut short.",
    "Warnings: truncated, budget_final", "Products (3)", "Lamp 1125", "Beacon · Lighting · Desk lamps",
    "shop.example:1125", "Brightness: 100 lm, 200 lm", "finish: Matte", "Material: Steel", "+5 more",
    "Alternatives (1)", "Lamp 1113", "Passages (1)", "Lamp handbook", "Turn the knob.",
    "Unplug before cleaning.", "2026-01-01", "dropped: 2 not returned, 1 not found · 3 step(s) · 120 ms",
  ]) {
    assert.ok(actual.includes(phrase), `missing ${phrase}`);
  }
  assert.equal(p.innerHTMLWrites.length, previousHTMLWrites);
  assert.doesNotMatch(actual, /PRICEMARKER|feature 9/);
  assert.equal(get(p, "ask-download").hidden, true);
  assert.equal(get(p, "ask-evidence").children.length, 0);
  const nodes = descendants(result(p));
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
      products: [], summary: "", comparison, warnings: ["budget_final"],
      passages: [
        { document_id: "doc-source", source: "Fixture source", excerpts: [] },
        { document_id: "doc-id", excerpts: [] },
      ],
    }));
    await ask(p);
    const actual = deepText(result(p));
    assert.match(actual, /Products \(0\)/);
    assert.match(actual, /Fixture source.*doc-id/);
    assert.match(actual, /Warnings: budget_final/);
    assert.doesNotMatch(actual, /Alternatives|Partial answer/);
    assert.ok(!descendants(result(p)).some((node) => node.tag === "table"));
  }
  await ask(p, "Again?");
  assert.deepEqual(latestBody(p).context.history, [
    { role: "user", text: firstQuestion }, { role: "user", text: firstQuestion },
  ]);
});

test("incomplete answers name their cause: cut short versus no usable answer", async () => {
  const p = await structured();
  const noAnswer = "Incomplete answer: the agent produced no usable answer.";
  for (const [warnings, summary, want, unwanted] of [
    [["truncated"], firstSummary, "Partial answer: the reply was cut short.", /Incomplete answer|did not finish/],
    [["no_answer"], "No answer could be produced.", noAnswer, /Partial answer|cut short|did not finish/],
    [["final_turn_failed", "budget_final"], "No answer could be produced.", noAnswer, /Partial answer|cut short|did not finish/],
  ]) {
    p.replies.set(path, answer({ complete: false, warnings, summary, products: [] }));
    await ask(p);
    const actual = deepText(result(p));
    assert.ok(actual.includes(want), `missing "${want}" for ${warnings}`);
    assert.doesNotMatch(actual, unwanted);
  }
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
    p.replies.set(path, answer({ summary: `summary ${n}` }));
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
  p.replies.set(path, answer({ summary: astral.repeat(1001) }));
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

    reply({ summary: "Superseded answer." });
    await setImmediate();
    assert.equal(deepText(result(p)), resetResult);
    assert.equal(status.textContent, "");
    p.replies.set(path, answer({ domain: nextDomain.id }));
    await ask(p, "Start over.");
    assert.deepEqual(latestBody(p), { question: "Start over.", domain: nextDomain.id });
  });

  test(`${action} ignores a stale successful body while the next ask is pending`, async () => {
    const p = await structured();
    await ask(p);
    const replyA = holdJSONReply(p, path);
    await ask(p, "Ask A.");
    assert.equal(replyA.bodyRequested, true, "A must receive headers and start reading JSON before reset");
    const signalA = requests(p).at(-1).signal;
    const submit = get(p, "ask-submit");

    reset(p);
    assert.equal(signalA.aborted, true);
    const replyB = holdAnswer(p);
    await ask(p, "Ask B.");
    assert.deepEqual(latestBody(p), { question: "Ask B.", domain: nextDomain.id });
    assert.equal(submit.disabled, true);

    replyA.sendBody(answer({ summary: "Superseded answer A.", products: [] }));
    await setImmediate();
    assert.doesNotMatch(deepText(result(p)), /Superseded answer A/, "the superseded body must never render");
    assert.equal(get(p, "ask-context-note").textContent, "");
    assert.equal(submit.disabled, true);
    assert.equal(submit.textContent, "Asking…");
    assert.equal(get(p, "ask-status").textContent, "thinking…");

    replyB({ domain: nextDomain.id, summary: "Current answer B." });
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
    question: "Slow follow-up.", domain: catalogue.id,
    context: {
      product_ids: [box.value],
      history: [{ role: "user", text: firstQuestion }, { role: "assistant", text: firstSummary }],
    },
  });
  assert.equal(signal.aborted, false);
  assert.equal(submit.disabled, true);
  assert.equal(submit.textContent, "Asking…");

  p.replies.set("/v1/domains", [secondStore]);
  await p.fire("auth-save", "click");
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
  assert.deepEqual(latestBody(p), { question: "Ask the remaining store.", domain: secondStore.id });
  reply({ summary: "Superseded follow-up." });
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
  assert.deepEqual(latestBody(p), { question: "Ask B.", domain: catalogue.id });
  assert.equal(signalA?.aborted, true);
  replyA({ summary: "Superseded answer A." });
  await startedB;
  assert.equal(requests(p).at(-1).signal.aborted, false);
  assert.equal(submit.disabled, true);
  assert.equal(submit.textContent, "Asking…");
  assert.equal(status.textContent, "thinking…");
  assert.doesNotMatch(deepText(result(p)), /Superseded answer A/);

  replyB({ summary: "Current answer B." });
  await setImmediate();
  assert.match(deepText(result(p)), /Current answer B/);
  assert.equal(submit.disabled, false);
  assert.equal(submit.textContent, "Ask");
  assert.equal(status.textContent, "");
});

test("structured request errors keep prior turns and ticks for a retry", async () => {
  const p = await structured();
  await ask(p);
  tick(checkboxes(p)[0]);
  for (const [code, body, message] of [
    [201, { detail: "unexpected success status" }, "unexpected success status"],
    [400, { error: "invalid_request", detail: "unknown_domain" }, "unknown_domain"],
    [400, { error: "invalid_request" }, "The request was rejected (HTTP 400)."],
    [413, "<html>too large</html>", "The question or conversation is too large. Shorten it or start a new conversation."],
    [502, { error: "hydration_error", detail: "graph read failed" }, "gkg is unavailable right now (the agent or a graph read failed). Try again."],
    [502, "<html>upstream failure</html>", "gkg is unavailable right now (the agent or a graph read failed). Try again."],
    [504, "<html>timeout</html>", "gkg timed out before the answer was ready. Try again or narrow the question."],
    [503, { message: "service unavailable" }, "service unavailable"],
  ]) {
    respond(p, code, body);
    await ask(p, "Retry me.");
    assert.equal(get(p, "ask-status").textContent, message);
    assert.equal(get(p, "ask-status").className, "muted error");
    assert.equal(checkboxes(p)[0].checked, true);
    assert.equal(get(p, "ask-context-note").textContent, "Follow-up: 1 product(s) selected (max 10) · 2 earlier turn(s)");
  }
  p.replies.set(path, answer());
  await ask(p, "Retry me.");
  assert.deepEqual(latestBody(p).context, {
    product_ids: ["shop.example:1125"],
    history: [{ role: "user", text: firstQuestion }, { role: "assistant", text: firstSummary }],
  });
});

test("501 or agent_disabled hides structured mode and clears the conversation", async () => {
  for (const [code, body] of [[501, "<html>disabled</html>"], [502, { error: "agent_disabled" }]]) {
    const p = await structured();
    await ask(p);
    tick(checkboxes(p)[0]);
    respond(p, code, body);
    await ask(p, "Another question.");
    assert.equal(get(p, "ask-status").textContent, "Structured answers are not enabled on this server.");
    assert.equal(get(p, "ask-status").className, "muted error");
    assert.equal(get(p, "ask-mode-row").hidden, true);
    assert.equal(get(p, "ask-mode").value, "text");
    assert.equal(get(p, "ask-context-note").textContent, "");
    assert.equal(get(p, "ask-new-conversation").hidden, true);
  }
});

test("structured 401 uses the existing bearer sign-in flow", async () => {
  const p = await structured();
  respond(p, 401, "");
  await ask(p);
  assert.equal(get(p, "auth-bar").hidden, false);
  assert.equal(get(p, "ask-status").textContent, "unauthorized — provide the API key");
  assert.equal(get(p, "ask-new-conversation").hidden, true);
});
