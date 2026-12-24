// gkg web UI: a read-only viewer over the existing REST endpoints
// (/v1/search, /v1/entities, /v1/traverse, /v1/documents, /v1/ingest),
// plus the explicit ingest box. No dependencies; every request is
// same-origin. Direct gkg bearer keys are saved in localStorage and can be
// forgotten. An edge Basic challenge clears a stale key and asks for a reload
// so the browser can sign in. Credentials never go in URLs.
(() => {
  "use strict";

  const KEY_STORE = "gkg.api.key";
  const STATUS_POLL_MS = 1500;
  const STATUS_POLL_MAX = 80; // ~2 minutes
  const SVG_NS = "http://www.w3.org/2000/svg"; // XML namespace, not a network URL

  const $ = (id) => document.getElementById(id);

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function svgEl(tag, attrs) {
    const node = document.createElementNS(SVG_NS, tag);
    for (const key of Object.keys(attrs || {}))
      node.setAttribute(key, attrs[key]);
    return node;
  }

  function fit(label, max) {
    const text = String(label == null ? "" : label);
    return text.length > max ? text.slice(0, max - 1) + "…" : text;
  }

  let apiKey = "";
  try {
    apiKey = localStorage.getItem(KEY_STORE) || "";
  } catch (_) {
    apiKey = "";
  }

  function showAuthBar() {
    $("auth-bar").hidden = false;
    $("status").textContent = "API key required";
  }

  function forgetSavedKey() {
    apiKey = "";
    try {
      localStorage.removeItem(KEY_STORE);
    } catch (_) {}
    $("auth-key").value = "";
    $("auth-forget").hidden = true;
    $("status").textContent = "";
  }

  function unauthorized(res) {
    let message = "unauthorized — provide the API key";
    if (/^\s*Basic(?:\s|$)/i.test(res.headers.get("WWW-Authenticate") || "")) {
      forgetSavedKey();
      $("auth-bar").hidden = true;
      message = "Reload the page to sign in.";
      $("status").textContent = message;
    } else {
      showAuthBar();
    }
    return Object.assign(new Error(message), { status: res.status });
  }

  // api talks to the gkg REST surface. A 401 selects Basic or bearer sign-in;
  // errors carry the HTTP status and the server's detail and code when available.
  // withRawText retains the response text alongside the parsed JSON.
  async function api(path, options) {
    const opts = options || {};
    const headers = Object.assign(
      {},
      opts.json ? { "Content-Type": "application/json" } : {},
      opts.accept ? { Accept: opts.accept } : {},
      apiKey ? { Authorization: "Bearer " + apiKey } : {},
    );
    const res = await fetch(path, {
      method: opts.method || "GET",
      headers,
      signal: opts.signal,
      body:
        opts.form instanceof FormData
          ? opts.form
          : opts.json
            ? JSON.stringify(opts.json)
            : undefined,
    });
    opts.signal?.throwIfAborted();
    const authError = res.status === 401 ? unauthorized(res) : null;
    if (authError && !opts.withRawText) throw authError;
    if (res.ok && opts.accept) {
      const received = res.headers.get("Content-Type")?.split(";", 1)[0].trim().toLowerCase();
      if (received !== opts.accept) {
        throw new Error("Unexpected answer format (expected " + opts.accept + ").");
      }
      if (opts.accept === "text/event-stream") return res;
    }
    let data = null;
    let rawText;
    try {
      if (opts.withRawText) {
        rawText = await res.text();
        data = JSON.parse(rawText);
      } else {
        data = await res.json();
      }
    } catch (_) {
      if (res.ok && opts.accept) throw new Error("The agent returned invalid JSON.");
    }
    if (authError) throw Object.assign(authError, { rawText });
    if (!res.ok || (opts.expectedStatus !== undefined && res.status !== opts.expectedStatus)) {
      const error = Object.assign(
        new Error((data && (data.detail || data.message)) || "HTTP " + res.status + " " + res.statusText),
        { status: res.status, code: data && data.error, detail: data && data.detail },
      );
      if (opts.withRawText) error.rawText = rawText;
      throw error;
    }
    return opts.withRawText ? { data, rawText } : data;
  }

  function fail(node, err) {
    node.replaceChildren(el("li", "error", String(err.message || err)));
  }

  function setBusy(button, busy, label) {
    if (!button) return;
    if (busy) {
      button.dataset.label = button.textContent;
      button.textContent = label || "…";
      button.disabled = true;
    } else {
      button.textContent = button.dataset.label || button.textContent;
      button.disabled = false;
    }
  }

  const AUTO_DOMAIN_LABEL = "Auto (detect)";
  const INGEST_DOMAIN_RESELECT = "Choose a domain again (or Auto) before submitting";
  const domainNames = new Map();
  const productBoundDomains = new Set();
  const domainName = (id) => domainNames.get(id) || id;
  let domainRequest = 0;
  let ingestDomainNeedsSelection = false;
  let ingestDomainsUnavailable = false;

  function domainPickerLabels(domainsByID, parentSuffix) {
    const labels = new Map();
    // Native option labels collapse ordinary leading spaces.
    const childIndent = "\u00a0\u00a0\u00a0\u00a0";
    for (const { id, parent, children = [] } of domainsByID.values()) {
      if (domainsByID.has(parent)) continue;
      labels.set(id, domainName(id) + (children.length ? parentSuffix : ""));
      for (const child of children) {
        if (domainsByID.has(child)) labels.set(child, childIndent + domainName(child));
      }
    }
    return labels;
  }

  function fillDomainPicker(id, defaultLabel, labels) {
    const picker = $(id);
    const selected = picker.value;
    const first = el("option", "", defaultLabel);
    first.value = "";
    picker.replaceChildren(first);
    for (const [slug, label] of labels) {
      const option = el("option", "", label);
      option.value = slug;
      picker.append(option);
    }
    picker.value = labels.has(selected) ? selected : "";
    return selected !== "" && picker.value === "";
  }

  function updateIngestDomainNote() {
    const notes = [];
    if (ingestDomainsUnavailable) notes.push("domains unavailable");
    if (ingestDomainNeedsSelection) {
      notes.push("Selected domain is no longer available. Choose a domain again.");
    }
    $("ingest-domain-note").textContent = notes.join(". ");
  }

  function fillIngestDomainPicker(labels, unavailable = false) {
    const selectionLost = fillDomainPicker("ingest-domain", AUTO_DOMAIN_LABEL, labels);
    ingestDomainNeedsSelection ||= selectionLost;
    ingestDomainsUnavailable = unavailable;
    if (ingestDomainNeedsSelection) {
      // Leave Auto available as a new choice that will fire a change event.
      $("ingest-domain").selectedIndex = -1;
    }
    updateIngestDomainNote();
  }

  function appendCollidingDomainIds(labels, reservedLabel) {
    const counts = new Map();
    if (reservedLabel) counts.set(reservedLabel, 1);
    for (const label of labels.values()) {
      counts.set(label, (counts.get(label) || 0) + 1);
    }
    let changed = false;
    for (const [id, label] of labels) {
      if (counts.get(label) > 1) {
        labels.set(id, `${label} (${id})`);
        changed = true;
      }
    }
    return changed;
  }

  async function loadDomains() {
    const request = ++domainRequest;
    let domains;
    try {
      domains = await api("/v1/domains");
    } catch (_) {
      if (request === domainRequest) {
        fillIngestDomainPicker(new Map(), true);
      }
      return;
    }
    if (request !== domainRequest) return;

    domainNames.clear();
    productBoundDomains.clear();
    const domainsByID = new Map();
    for (const d of (Array.isArray(domains) ? domains : [])) {
      domainsByID.set(d.id, d);
      domainNames.set(d.id, d.name || d.id);
      if (d.products_bound === true) productBoundDomains.add(d.id);
    }
    const readLabels = domainPickerLabels(domainsByID, " — all subdomains");
    fillDomainPicker("search-domain", "All domains", readLabels);
    const askSelectionLost = fillDomainPicker("ask-domain", "All domains", readLabels);

    const ingestLabels = domainPickerLabels(domainsByID, " (this domain only)");
    appendCollidingDomainIds(ingestLabels);
    while (appendCollidingDomainIds(ingestLabels, AUTO_DOMAIN_LABEL)) {
      // A suffixed label can collide with another label on the next pass.
    }
    fillIngestDomainPicker(ingestLabels);
    if (askSelectionLost && (askContext || structuredMode())) resetAnswerConversation(true);
    chooseStructuredDomain();
  }

  // ---- search -------------------------------------------------------------

  async function search(query) {
    const list = $("results");
    list.replaceChildren(el("li", "muted", "Searching…"));
    let data;
    try {
      data = await api("/v1/search", {
        method: "POST",
        json: { query: query, kind: "auto", limit: 20, domain: $("search-domain").value },
      });
    } catch (err) {
      fail(list, err);
      return;
    }
    const hits = (data && data.hits) || [];
    list.replaceChildren();
    if (!hits.length) {
      list.append(el("li", "muted", "No hits."));
      return;
    }
    for (const hit of hits) {
      const item = el("li");
      const head = el("div");
      head.append(el("span", "badge", hit.kind || "hit"));
      head.append(document.createTextNode(hit.title || hit.id || ""));
      if (hit.domain) {
        head.append(el("span", "badge", domainName(hit.domain)));
      }
      item.append(head);
      if (hit.snippet) item.append(el("div", "snippet", hit.snippet));
      if (hit.kind === "entity") {
        item.classList.add("hit");
        item.addEventListener("click", () => {
          loadEntity(hit.id).catch(() => {});
        });
      } else if (hit.kind === "chunk" && hit.document_id) {
        item.classList.add("hit");
        item.addEventListener("click", () => {
          openDocument(hit.document_id).catch(() => {});
        });
        item.append(el("div", "snippet", "doc " + hit.document_id));
        const copies = sameTextLinks(hit);
        if (copies) {
          copies.addEventListener("click", (ev) => ev.stopPropagation());
          item.append(copies);
        }
      } else {
        item.append(el("div", "snippet", "doc " + (hit.id || "")));
      }
      list.append(item);
    }
  }

  // ---- entity card + facts ------------------------------------------------

  let selectedEntityID = "";

  async function loadEntity(id) {
    selectedEntityID = id;
    const box = $("entity");
    box.replaceChildren(el("p", "muted", "Loading…"));
    const view = await api(
      "/v1/entities/" + encodeURIComponent(id) +
        ($("include-low-confidence").checked ? "?include_low_confidence=true" : ""),
    );
    box.replaceChildren();
    const title = el("p");
    title.append(el("strong", null, view.name || view.id));
    if (view.type) title.append(el("span", "badge", view.type));
    box.append(title);
    if (view.key && !view.key.startsWith("#") && !view.key.startsWith("@")) {
      box.append(el("p", "muted", view.key));
    }
    if (view.aliases && view.aliases.length) {
      box.append(el("p", "muted", "aliases: " + view.aliases.join(", ")));
    }
    box.append(el("p", "muted", (view.mention_count || 0) + " mentions"));
    if (view.hidden) {
      box.append(el("p", "muted", "Hidden: " + (view.hidden.unclear || 0) +
        " unclear, " + (view.hidden.unjudged || 0) + " unjudged, " +
        (view.hidden.rejected || 0) + " rejected facts"));
    }
    if (view.together && view.together.length) {
      const heading = el("p");
      heading.append(el("strong", null, "Appears with"));
      box.append(heading);
      for (const other of view.together) {
        const row = el("p");
        const link = el("a", "node-link", other.name || other.id);
        link.href = "#";
        link.addEventListener("click", (ev) => {
          ev.preventDefault();
          loadEntity(other.id).catch(() => {});
        });
        row.append(link, document.createTextNode(" "));
        if (other.type) row.append(el("span", "badge", other.type));
        const count = other.shared_chunks;
        row.append(el("span", "muted", count + (count === 1 ? " shared chunk" : " shared chunks")));
        box.append(row);
      }
    }
    renderFacts(view.facts || []);
    await renderNeighborhood(view);
  }

  function renderFacts(facts) {
    const body = $("facts").querySelector("tbody");
    body.replaceChildren();
    if (!facts.length) {
      const row = el("tr");
      const cell = el("td", "muted", "No facts.");
      cell.colSpan = 4;
      row.append(cell);
      body.append(row);
      return;
    }
    for (const f of facts) {
      const row = el("tr");
      const fact = el("td");
      fact.append(el("span", "arrow", f.outgoing ? "→ " : "← "));
      fact.append(document.createTextNode(f.rel + " "));
      const other = f.other || {};
      const link = el("a", null, other.name || other.id || "?");
      link.href = "#";
      link.addEventListener("click", (ev) => {
        ev.preventDefault();
        loadEntity(other.id).catch(() => {});
      });
      fact.append(link);
      row.append(fact);
      row.append(el("td", null, Number(f.confidence || 0).toFixed(2)));
      row.append(el("td", "muted", f.judge || "—"));
      const evi = el("td", "muted");
      evi.append(el("div", null, f.excerpt || ""));
      if (f.doc_id) {
        const source = el("div");
        const link = el("a", "node-link", "doc " + f.doc_id);
        link.href = "#";
        link.addEventListener("click", (ev) => {
          ev.preventDefault();
          openDocument(f.doc_id).catch(() => {});
        });
        source.append(link);
        if (f.chunk_id) {
          source.append(document.createTextNode(" · " + f.chunk_id));
        }
        evi.append(source);
      }
      row.append(evi);
      body.append(row);
    }
  }

  // ---- neighborhood (one-hop radial SVG) ----------------------------------

  async function renderNeighborhood(entity) {
    const svg = $("graph");
    const placeholder = svgEl("text", {
      x: 320,
      y: 210,
      "text-anchor": "middle",
    });
    placeholder.textContent = "Loading…";
    svg.replaceChildren(placeholder);

    let sub;
    try {
      sub = await api("/v1/traverse", {
        method: "POST",
        json: {
          entity: entity.id,
          direction: "both",
          depth: 1,
          ...($("include-low-confidence").checked ? { include_low_confidence: true } : {}),
          limit: 100,
        },
      });
    } catch (err) {
      placeholder.textContent = String(err.message || err);
      placeholder.setAttribute("class", "error");
      return;
    }

    const nodes = (sub && sub.nodes) || [];
    const edges = (sub && sub.edges) || [];
    const neighbors = nodes.filter((n) => n.id !== entity.id);
    svg.replaceChildren();
    if (!neighbors.length) {
      const none = svgEl("text", {
        x: 320,
        y: 210,
        "text-anchor": "middle",
        class: "muted",
      });
      none.textContent = "No fact edges from this entity yet.";
      svg.append(none);
      return;
    }

    const cx = 320,
      cy = 210,
      radius = 155;
    // Edges carry entity keys while nodes carry ids: place each node under
    // both so the edge lookup resolves under either convention.
    const pos = new Map();
    const place = (node, point) => {
      pos.set(node.key || node.id, point);
      pos.set(node.id, point);
    };
    place(entity, { x: cx, y: cy });
    neighbors.forEach((n, i) => {
      const angle = (2 * Math.PI * i) / neighbors.length - Math.PI / 2;
      place(n, {
        x: cx + radius * Math.cos(angle),
        y: cy + radius * Math.sin(angle),
      });
    });

    for (const e of edges) {
      const a = pos.get(e.from),
        b = pos.get(e.to);
      if (!a || !b) continue;
      const g = svgEl("g", { class: "edge" });
      g.append(svgEl("line", { x1: a.x, y1: a.y, x2: b.x, y2: b.y }));
      const label = svgEl("text", {
        x: (a.x + b.x) / 2,
        y: (a.y + b.y) / 2 - 3,
        "text-anchor": "middle",
      });
      label.textContent = fit(e.rel, 18);
      g.append(label);
      svg.append(g);
    }

    for (const n of neighbors) {
      const p = pos.get(n.id);
      const g = svgEl("g", { class: "node" });
      g.append(svgEl("circle", { cx: p.x, cy: p.y, r: 9 }));
      const label = svgEl("text", {
        x: p.x,
        y: p.y + 24,
        "text-anchor": "middle",
      });
      label.textContent = fit(n.name || n.key || n.id, 22);
      g.append(label);
      g.addEventListener("click", () => {
        loadEntity(n.id).catch(() => {});
      });
      svg.append(g);
    }

    const center = svgEl("g", { class: "node center" });
    center.append(svgEl("circle", { cx: cx, cy: cy, r: 12 }));
    const label = svgEl("text", { x: cx, y: cy - 20, "text-anchor": "middle" });
    label.textContent = fit(entity.name, 26);
    center.append(label);
    svg.append(center);
  }

  // ---- ask the graph -------------------------------------------------------

  // askStreaming mirrors GET /v1/agent/status's stream field: when true the
  // ask panel consumes the SSE endpoint; otherwise it uses the JSON one.
  let askStreaming = false;
  let askContext = false;
  let agentProbe = null;
  const FOLLOW_UP_LIMIT = 10;
  let followUpBoxes = [];
  let followUpDomain = "";
  let answerHistory = [];
  let autoStructuredDomain = null;
  let pendingAsk = null;
  // Legacy text asks can be canceled at sign-in while keeping their usual mode lock.
  let pendingLegacyTextAsk = null;
  const answerLimits = [
    { key: "max_products", id: "ask-max-products", max: 10, error: "Max products must be a whole number from 1 to 10." },
    { key: "max_tool_calls", id: "ask-max-tool-calls", max: Infinity, error: "Max tool calls must be a positive integer." },
  ];

  function structuredMode() {
    return $("ask-mode").value === "structured";
  }

  function updateAnswerSettings() {
    const disabled = !structuredMode();
    for (const { id } of answerLimits) {
      $(id + "-label").hidden = disabled;
      $(id).disabled = disabled;
    }
  }

  function chooseStructuredDomain() {
    const picker = $("ask-domain");
    if (structuredMode() && picker.value === "" && productBoundDomains.size === 1) {
      autoStructuredDomain = productBoundDomains.values().next().value;
      picker.value = autoStructuredDomain;
      if (askContext) updateAnswerContext();
    }
  }

  function clearAutomaticAskDomain() {
    const picker = $("ask-domain");
    if (picker.value === autoStructuredDomain) picker.value = "";
    autoStructuredDomain = null;
  }

  function selectedProducts() {
    return followUpBoxes.filter((box) => box.checked).map((box) => box.value);
  }

  function productsMatchDomain(domain) {
    return !askContext || domain === followUpDomain;
  }

  function boundedAnswerHistory() {
    const history = answerHistory.slice(-6).map(({ role, text }) => ({
      role, text: Array.from(text).slice(0, 1000).join(""),
    }));
    const encoder = new TextEncoder();
    let bytes = history.reduce((total, { text }) => total + encoder.encode(text).length, 0);
    while (bytes > 4096) bytes -= encoder.encode(history.shift().text).length;
    return history;
  }

  function addAnswerContext(request) {
    const productIDs = request.domain && productsMatchDomain(request.domain) ? selectedProducts() : [];
    const history = boundedAnswerHistory();
    if (!productIDs.length && !history.length) return;
    request.context = {};
    if (productIDs.length) request.context.product_ids = productIDs;
    if (history.length) request.context.history = history;
  }

  function rememberAnswer(question, text) {
    answerHistory.push({ role: "user", text: question });
    if (text) answerHistory.push({ role: "assistant", text });
    answerHistory = answerHistory.slice(-6);
    updateAnswerContext();
  }

  function updateAnswerContext() {
    const domain = $("ask-domain").value;
    const productsAvailable = productsMatchDomain(domain || followUpDomain);
    const selected = productsAvailable ? selectedProducts().length : 0;
    for (const box of followUpBoxes) {
      if (!productsAvailable) box.checked = false;
      box.disabled = !productsAvailable || (!box.checked && selected >= FOLLOW_UP_LIMIT);
    }
    const turns = boundedAnswerHistory().length;
    const sharedText = askContext && !structuredMode();
    const visible = (sharedText || structuredMode()) && (selected > 0 || turns > 0);
    if (sharedText && !visible && !pendingAsk) clearAutomaticAskDomain();
    let note = "";
    if (visible) {
      note = `Follow-up: ${selected} product(s) selected (max ${FOLLOW_UP_LIMIT}) · ${turns} earlier turn(s)`;
      if (sharedText && selected && !$("ask-domain").value) note += " · Choose a domain to send products";
    }
    $("ask-new-conversation").hidden = !visible;
    $("ask-context-note").textContent = note;
  }

  function clearAskProgress() {
    $("ask-live-answer").textContent = "";
    $("ask-live-evidence").replaceChildren();
  }

  function cancelPendingAsk(request = pendingAsk) {
    if (!request) return;
    if (request === pendingAsk) {
      pendingAsk = null;
    } else {
      pendingLegacyTextAsk = null;
      $("ask-mode").disabled = false;
    }
    request.abort();
    setBusy($("ask-submit"), false);
    clearAskProgress();
    $("ask-status").textContent = "";
    $("ask-status").className = "muted";
  }

  function resetAnswerConversation(clearResult = false) {
    cancelPendingAsk();
    answerHistory = [];
    for (const box of followUpBoxes) box.checked = false;
    updateAnswerContext();
    clearFailedAnswerData();
    if (clearResult) {
      followUpBoxes = [];
      clearAnswerJSONDownload();
      $("ask-answer").replaceChildren();
      $("ask-evidence").replaceChildren();
      setAnswerDownload("");
    }
    if (clearResult || askContext || structuredMode()) {
      $("ask-status").textContent = "";
      $("ask-status").className = "muted";
    }
  }

  function showAskModes(available, preserveAnswer = false) {
    $("ask-mode-row").hidden = !available;
    if (!available) {
      const wasStructured = structuredMode();
      $("ask-mode").value = "text";
      if (askContext) {
        if (!preserveAnswer && wasStructured) cancelPendingAsk();
        updateAnswerContext();
      } else {
        clearAutomaticAskDomain();
        if (preserveAnswer) updateAnswerContext();
        else resetAnswerConversation(wasStructured);
      }
    }
    updateAnswerSettings();
  }

  function setAskContext(supported) {
    const lostContext = askContext && !supported;
    askContext = supported;
    if (lostContext) {
      resetAnswerConversation();
      if (!structuredMode()) clearAutomaticAskDomain();
    }
  }

  async function probeAgent() {
    agentProbe?.abort();
    agentProbe = new AbortController();
    const { signal } = agentProbe;
    try {
      const st = await api("/v1/agent/status", { signal });
      signal.throwIfAborted();
      $("ask-panel").hidden = !(st && st.enabled);
      askStreaming = !!(st && st.enabled && st.stream);
      setAskContext(!!(st && st.enabled && st.ask_context === true));
      showAskModes(!!(st && st.enabled && st.answer === true));
      const caps = st && st.generation;
      $("ask-settings").hidden = !caps;
      if (caps) {
        $("ask-top-k").disabled = !caps.top_k;
        $("ask-top-k-note").hidden = !!caps.top_k;
        const reasoning = $("ask-reasoning");
        const previous = reasoning.value;
        const efforts = caps.reasoning_efforts || [];
        reasoning.replaceChildren(new Option("Provider default", ""));
        for (const effort of efforts) {
          reasoning.append(new Option(effort[0].toUpperCase() + effort.slice(1), effort));
        }
        reasoning.value = efforts.includes(previous) ? previous : "";
        reasoning.disabled = efforts.length === 0;
      }
    } catch (_) {
      if (signal.aborted) return;
      $("ask-panel").hidden = true;
      askStreaming = false;
      setAskContext(false);
      showAskModes(false);
    }
  }

  function entityLink(id, label) {
    const link = el("a", "node-link", label);
    link.href = "#";
    link.addEventListener("click", (ev) => {
      ev.preventDefault();
      loadEntity(id).catch(() => {});
    });
    return link;
  }

  function documentLink(id, label) {
    const link = el("a", "node-link", label);
    link.href = "#";
    link.addEventListener("click", (ev) => {
      ev.preventDefault();
      openDocument(id).catch(() => {});
    });
    return link;
  }

  function sameTextLinks(hit) {
    if (!hit.same_text_total) return null;
    const details = el("details", "snippet");
    const total = hit.same_text_total;
    details.append(el("summary", "", total + (total === 1 ? " passage with the same text" : " passages with the same text")));
    const refs = hit.same_text || [];
    for (const ref of refs) {
      details.append(documentLink(ref.document_id, ref.id), document.createTextNode(" "));
    }
    if (refs.length < total) {
      details.append(el("div", "muted", (total - refs.length) + " more omitted"));
    }
    return details;
  }

  // Evidence shows names and counts, with links where a named result can be opened.
  function evidenceDetails(item) {
    const result =
      item.result && typeof item.result === "object" ? item.result : {};
    const snippet = (text) => el("div", "snippet", text);
    const count = (n, singular) => snippet(`${n} ${singular}${n === 1 ? "" : "s"}`);
    if (typeof result.error === "string") {
      return item.label === "Skipped (limit reached)" ? [] : [el("div", "snippet error", "Tool call failed")];
    }
    if (item.tool === "get_product" && result.title) {
      return [snippet(result.title)];
    }
    if (Array.isArray(result.hits)) {
      const nodes = [];
      const hits = item.tool === "find_products" ? result.hits : result.hits.slice(0, 8);
      for (const h of hits) {
        const title = h.product?.title || h.title;
        const line = snippet();
        if (h.kind === "entity" && h.id) {
          line.append(entityLink(h.id, title || "Unnamed entity"));
        } else if (h.kind === "chunk" && h.document_id) {
          line.append(documentLink(h.document_id, title || "Untitled document"));
          const copies = sameTextLinks(h);
          if (copies) line.append(copies);
        } else if (title) {
          line.textContent = title;
        } else continue;
        nodes.push(line);
      }
      return nodes.length ? nodes : [count(result.hits.length, "result")];
    }
    if (result.name && result.id) {
      const line = snippet();
      line.append(entityLink(result.id, result.name), document.createTextNode(` · ${result.mention_count || 0} mentions`));
      return [line];
    }
    if (Array.isArray(result.edges) && Array.isArray(result.nodes)) {
      const names = new Map(result.nodes.map((node) => [node.id, node.name]));
      const nodes = [];
      for (const e of result.edges.slice(0, 8)) {
        const line = snippet();
        line.append(entityLink(e.from, names.get(e.from) || "Unnamed entity"),
          document.createTextNode(` —${e.rel}→ `), entityLink(e.to, names.get(e.to) || "Unnamed entity"));
        nodes.push(line);
      }
      return [count(result.edges.length, "relationship"), ...nodes];
    }
    if (Array.isArray(result.documents)) {
      const nodes = [];
      for (const d of result.documents.slice(0, 8)) {
        const line = snippet();
        if (d.id) line.append(documentLink(d.id, d.title || "Untitled document"));
        else if (d.title) line.textContent = d.title;
        else continue;
        nodes.push(line);
      }
      return nodes.length ? nodes : [count(result.documents.length, "document")];
    }
    for (const [field, singular] of [["chunks", "passage"], ["features", "feature"], ["rows", "row"], ["candidates", "candidate"]]) {
      if (Array.isArray(result[field])) return [count(result[field].length, singular)];
    }
    return [];
  }

  // Only server-sanitized Markdown HTML reaches this insertion point.
  function insertMarkdown(body, html) {
    body.innerHTML = html;
    for (const link of body.querySelectorAll("a[href]")) {
      if (/^https?:/i.test(link.getAttribute("href") || "")) {
        link.target = "_blank";
        link.rel = "noopener noreferrer";
      }
    }
  }

  let answerURL = null;

  function setAnswerDownload(markdown) {
    const link = $("ask-download");
    if (answerURL) URL.revokeObjectURL(answerURL);
    answerURL = null;
    link.removeAttribute("href");
    link.hidden = !markdown;
    if (markdown) {
      const file = new Blob([markdown], { type: "text/markdown;charset=utf-8" });
      answerURL = URL.createObjectURL(file);
      link.href = answerURL;
    }
  }

  function rawEvidence(item) {
    function preview(value) {
      if (typeof value === "string") return value.length > 200 ? value.slice(0, 200) + "…" : value;
      if (Array.isArray(value)) return `${value.length} items`;
      if (!value || typeof value !== "object") return String(value ?? "—");
      const keys = Object.keys(value);
      const shown = keys.slice(0, 6).map((key) => key.length > 60 ? key.slice(0, 60) + "…" : key);
      return shown.join(", ") + (keys.length > shown.length ? ", …" : "");
    }
    const raw = el("details");
    const payload = { arguments: item.arguments, result: item.result };
    const short = `Arguments\n${preview(payload.arguments)}\nResult\n${preview(payload.result)}`;
    const body = el("pre", null, short);
    raw.append(el("summary", null, "Raw data"), body);
    raw.addEventListener("toggle", () => {
      body.textContent = raw.open ? JSON.stringify(payload, null, 2) : short;
    });
    return raw;
  }

  function renderAnswer(res) {
    // The server projects this Markdown before rendering the HTML or sending either field.
    setAnswerDownload(res.answer);
    const answer = $("ask-answer");
    answer.replaceChildren();
    if (res.answer_html) {
      const body = el("div", "markdown-body");
      insertMarkdown(body, res.answer_html);
      answer.append(body);
    } else if (res.answer) {
      answer.append(el("p", "answer", res.answer));
    }
    const list = $("ask-evidence");
    list.replaceChildren();
    const evidence = res.evidence || [];
    for (const item of evidence) {
      const li = toolEventRow(item);
      li.append(...evidenceDetails(item), rawEvidence(item));
      list.append(li);
    }
    if (evidence.length) {
      $("ask-status").textContent =
        evidence.length +
        (evidence.length === 1 ? " tool call" : " tool calls") +
        " · " +
        (res.steps || 0) +
        " step(s)";
    }
  }

  function finishTextAnswer(res, statusNode, question, shared) {
    statusNode.textContent = "";
    renderAnswer(res);
    if (shared) {
      clearAnswerJSONDownload();
      clearAskProgress();
      followUpBoxes = [];
      rememberAnswer(question, res.answer);
    }
  }

  // parseSSEFrame parses one SSE block ("event: x\ndata: {...}"); comments
  // and frames without a JSON payload return null.
  function parseSSEFrame(frame) {
    let name = "message";
    let data = null;
    for (const line of frame.split("\n")) {
      if (line.startsWith("event:")) {
        name = line.slice(6).trim();
      } else if (line.startsWith("data:")) {
        try {
          data = JSON.parse(line.slice(5).trim());
        } catch (_) {
          data = null;
        }
      }
    }
    return data === null ? null : { name: name, data: data };
  }

  function toolEventRow(data) {
    const li = el("li");
    li.append(el("div", null, data?.label || "Tool call"));
    return li;
  }

  // The done payload completes the answer. Progress for a shared conversation
  // is provisional so a canceled or failed ask leaves the last answer intact.
  async function askViaStream(request, statusNode, signal, shared) {
    const res = await api("/v1/agent/ask", {
      method: "POST",
      json: request,
      accept: "text/event-stream",
      signal,
    });
    signal?.throwIfAborted();
    if (!res.body || !res.body.getReader) {
      throw new Error("this browser cannot read streams");
    }
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    const evidence = $(shared ? "ask-live-evidence" : "ask-evidence");
    const draft = $("ask-live-answer");
    let buffer = "";
    let done = null;
    for (;;) {
      let chunk;
      try {
        chunk = await reader.read();
      } catch (err) {
        // The authoritative done payload completes the response.
        if (done) break;
        throw err;
      }
      signal?.throwIfAborted();
      if (chunk.done) break;
      buffer += decoder.decode(chunk.value, { stream: true });
      let idx;
      while ((idx = buffer.indexOf("\n\n")) >= 0) {
        const frame = buffer.slice(0, idx);
        buffer = buffer.slice(idx + 2);
        const ev = parseSSEFrame(frame);
        if (!ev || done) continue;
        if (ev.name === "tool") {
          evidence.append(toolEventRow(ev.data));
        } else if (shared && ev.name === "delta" && typeof ev.data.text === "string") {
          draft.textContent += ev.data.text;
        } else if (ev.name === "done") {
          done = ev.data;
          finishTextAnswer(done, statusNode, request.question, shared);
        } else if (ev.name === "error") {
          const detail =
            (ev.data && (ev.data.detail || ev.data.error)) ||
            "the agent failed";
          throw new Error(detail);
        }
      }
    }
    if (!done) throw new Error("The answer stream ended early. Submit the question again to retry.");
  }

  const topKError = "Sampling top-k must be a positive safe integer.";

  function askPayload(question) {
    const request = { question, domain: $("ask-domain").value };
    if ($("ask-settings").hidden) return request;
    const generation = {};
    for (const [key, id] of [
      ["temperature", "ask-temperature"],
      ["top_p", "ask-top-p"],
      ["top_k", "ask-top-k"],
    ]) {
      const field = $(id);
      if (field.disabled || field.value === "") continue;
      const value = Number(field.value);
      if (key === "top_k" && (!Number.isSafeInteger(value) || value < 1)) throw new Error(topKError);
      generation[key] = value;
    }
    const effort = $("ask-reasoning");
    if (!effort.disabled && effort.value) generation.reasoning_effort = effort.value;
    if (Object.keys(generation).length) request.generation = generation;
    return request;
  }

  function evidenceValue(evidence) {
    return evidence.items?.length ? evidence.items.join(", ") : evidence.raw;
  }

  function evidenceName(evidence) {
    return evidence?.feature?.name || evidence?.feature?.key || evidence?.source_key;
  }

  function answerExternalLink(href, label) {
    if (!/^https?:\/\//i.test(href)) return null;
    const link = el("a", "", label);
    link.href = href;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    return link;
  }

  function unescapeMarkdown(text) {
    return text.replace(/\\([*_`\[])/g, "$1");
  }

  const markdownMathSymbols = new Map([
    ["le", "≤"], ["leq", "≤"], ["ge", "≥"], ["geq", "≥"],
    ["pm", "±"], ["times", "×"], ["approx", "≈"], ["%", "%"], [",", "\u2009"],
  ]);

  function convertMarkdownMath(text) {
    return text.replace(/\$(?=[^$]*\\[a-zA-Z%,])([^$]*)\$/g, (_, math) =>
      math.replace(/\\([a-zA-Z]+|[%,])/g, (command, name) => markdownMathSymbols.get(name) ?? command));
  }

  function markdownInlineText(text) {
    return unescapeMarkdown(convertMarkdownMath(text));
  }

  function markdownWordEdge(text, index, before) {
    const adjacent = before ? text.slice(Math.max(0, index - 2), index) : text.slice(index, index + 2);
    return before ? /[\p{L}\p{N}_]$/u.test(adjacent) : /^[\p{L}\p{N}_]/u.test(adjacent);
  }

  // Index closing delimiters once per line so unmatched openers never repeatedly
  // scan the rest of an excerpt. Escapes and runs of delimiters are single tokens.
  function markdownDelimiters(text) {
    const tokens = Array.from(text.matchAll(/\\[*_`\[]|\*+|_+|`|\[|\]\(|\]|[()]/g), (match) => ({
      mark: match[0], start: match.index, end: match.index + match[0].length,
    }));
    const closing = new Map();
    const parens = [];
    let star;
    let bracket;
    for (let i = tokens.length - 1; i >= 0; i--) {
      const token = tokens[i];
      const { mark, end } = token;
      switch (mark) {
        case "*": token.close = star?.mark === "*" ? star : undefined; break;
        case "[": token.close = bracket?.mark === "](" ? bracket : undefined; break;
        case ")": parens.push(token); break;
        case "(":
        case "](": token.close = parens.pop(); break;
        case "_":
          token.close = closing.get(mark);
          if (!markdownWordEdge(text, end, false)) closing.set(mark, token);
          break;
        case "**":
        case "__":
        case "`":
          token.close = closing.get(mark);
          closing.set(mark, token);
          break;
      }
      if (mark[0] === "*") star = token;
      if (mark === "[" || mark.startsWith("]")) bracket = token;
    }
    return tokens;
  }

  function renderMarkdownInline(container, text, allowEmphasis = true) {
    let position = 0;
    // Convert math only in the text between rendered inline elements.
    function appendText(end) {
      if (position < end) container.append(document.createTextNode(markdownInlineText(text.slice(position, end))));
    }
    for (const { mark, start, end, close } of markdownDelimiters(text)) {
      if (start < position || !close || close.start === end) continue;
      let node;
      let finish = close.end;
      switch (mark) {
        case "**":
        case "__":
        case "*":
        case "_": {
          if (!allowEmphasis || (mark === "*" && /\s/.test(text[end])) ||
            (mark === "_" && markdownWordEdge(text, start, true))) break;
          const strong = mark.length === 2;
          const content = text.slice(end, close.start);
          const label = strong ? content.trim() : content;
          if (label) {
            node = el(strong ? "strong" : "em");
            renderMarkdownInline(node, label, false);
          }
          break;
        }
        case "`":
          node = el("code", "", text.slice(end, close.start));
          break;
        case "[": {
          if (!close.close) break;
          finish = close.close.end;
          const href = text.slice(close.end, close.close.start);
          node = answerExternalLink(href, markdownInlineText(text.slice(end, close.start)));
          node ||= document.createTextNode(text.slice(start, finish));
          break;
        }
      }
      if (!node) continue;
      appendText(start);
      container.append(node);
      position = finish;
    }
    appendText(text.length);
  }

  function markdownLine(line, sourceIndex) {
    if (!line.trim()) return { tag: "" };
    if (/^(?:---|\*\*\*)\s*$/.test(line)) return { tag: "hr", text: line };
    const startsWithPipe = line.startsWith("|");
    // Chunk boundaries can leave incomplete delimiter rows such as "----|" or "|---".
    if (line.includes("|") && /^[\s:|-]+$/.test(line) && !(startsWithPipe && line.endsWith("|"))) {
      return { tag: "debris" };
    }
    const heading = /^#{1,6}[ \t]+(.*)$/.exec(line);
    if (heading) return { tag: "heading", text: heading[1] };
    const leading = /^[ \t]*/.exec(line)[0];
    const indent = leading.replace(/\t/g, "    ").length;
    const list = /^([*+-]|\d+[.)])[ \t]+(.*)$/.exec(line.slice(leading.length));
    if (list) return { tag: list[1].length === 1 ? "ul" : "ol", text: list[2], marker: list[1], indent, sourceIndex };
    return { tag: startsWithPipe ? "table" : "p", text: line, indent, sourceIndex };
  }

  function markdownPipeCells(line) {
    const cells = [];
    const row = line.trimEnd();
    let cell = "";
    for (let i = 1; i < row.length; i++) {
      const ch = row[i];
      if (ch === "\\" && (row[i + 1] === "|" || row[i + 1] === "\\")) {
        cell += row[++i];
      } else if (ch === "|") {
        cells.push(cell.trim());
        cell = "";
      } else {
        cell += ch;
      }
    }
    if (cell || !row.endsWith("|")) cells.push(cell.trim());
    return cells;
  }

  function renderMarkdownTable(lines) {
    const first = markdownPipeCells(lines[0].text);
    const second = lines[1] ? markdownPipeCells(lines[1].text) : [];
    const hasHeader = second.length > 0 && second.length === first.length &&
      second.every((cell) => /^:?-{2,}:?$/.test(cell));
    const wrapper = el("div", "md-table");
    const table = el("table");
    const tbody = el("tbody");
    wrapper.append(table);
    lines.forEach(({ text }, index) => {
      if (index === 1 && hasHeader) return;
      const row = el("tr");
      const header = index === 0 && hasHeader;
      const cells = index === 0 ? first : index === 1 ? second : markdownPipeCells(text);
      for (const value of cells) {
        const cell = el(header ? "th" : "td");
        if (header) cell.scope = "col";
        renderMarkdownInline(cell, value);
        row.append(cell);
      }
      if (header) {
        const thead = el("thead");
        thead.append(row);
        table.append(thead);
      } else {
        tbody.append(row);
      }
    });
    table.append(tbody);
    return wrapper;
  }

  function renderMarkdownList(container, lines, start) {
    const stack = [];
    let previousIndent = lines[start].indent;
    let i = start;
    for (; i < lines.length; i++) {
      const { tag, marker, text, indent, sourceIndex } = lines[i];
      if (!marker) {
        // A discarded debris line still interrupts a continuation.
        if (tag !== "p" || indent < 2 || sourceIndex !== lines[i - 1].sourceIndex + 1) break;
        // Attach to the open item at this line's indentation, not always the deepest one.
        const { item } = stack.findLast((entry) => entry.indent <= indent) ?? stack.at(-1);
        item.append(el("br"));
        renderMarkdownInline(item, text.replace(/^[ \t]+/, ""));
        continue;
      }

      while (stack.length > 1 && indent < stack.at(-1).indent) stack.pop();
      if (!stack.length || (stack.length < 4 && indent - previousIndent >= 2)) {
        stack.push({ indent });
      }
      const level = stack.at(-1);
      // An outdent beyond the first marker lowers the root list's indentation.
      level.indent = Math.min(level.indent, indent);
      if (level.tag !== tag) {
        level.tag = tag;
        level.list = el(tag);
        if (tag === "ol") {
          const number = Number(marker.slice(0, -1));
          // The native start property is a signed 32-bit integer.
          if (Number.isInteger(number) && number !== 1 && number >= 0 && number <= 2_147_483_647) level.list.start = number;
        }
        const parent = stack.at(-2)?.item ?? container;
        parent.append(level.list);
      }
      level.item = el("li");
      renderMarkdownInline(level.item, text);
      level.list.append(level.item);
      previousIndent = indent;
    }
    return i;
  }

  function renderMarkdownInto(container, text, { decorate } = {}) {
    const lines = (text || "").split(/\r\n?|\n/).map(markdownLine).filter((line) => line.tag !== "debris");
    for (let i = 0; i < lines.length; i++) {
      const { tag, text, marker } = lines[i];
      if (!tag) continue;
      if (tag === "hr") {
        container.append(el("hr"));
        continue;
      }
      if (tag === "heading") {
        const heading = el("p", "md-h");
        renderMarkdownInline(heading, text);
        container.append(heading);
        continue;
      }
      if (marker) {
        i = renderMarkdownList(container, lines, i) - 1;
        continue;
      }
      let end = i + 1;
      while (lines[end]?.tag === tag) end++;
      const group = lines.slice(i, end);
      i = end - 1;
      if (tag === "table") {
        container.append(renderMarkdownTable(group));
        continue;
      }
      const block = el("p");
      for (const [index, line] of group.entries()) {
        if (index) block.append(el("br"));
        renderMarkdownInline(block, line.text);
      }
      container.append(block);
    }
    decorate?.(container);
  }

  function answerMentionBlocks(container, decorate) {
    for (const node of container.childNodes) {
      if (node.nodeType !== 1) continue;
      if (["P", "LI", "TD", "TH"].includes(node.tagName)) decorate(node);
      answerMentionBlocks(node, decorate);
    }
  }

  function answerMentionText(block) {
    const parts = [];
    let text = "";
    function collect(node, linked) {
      const lineBreak = node.tagName === "BR";
      if (node.nodeType === 3 || lineBreak) {
        const start = text.length;
        text += lineBreak ? "\n" : node.textContent;
        if (start < text.length) parts.push({ node, start, end: text.length, blocked: linked || lineBreak });
      } else if (node.tagName !== "UL" && node.tagName !== "OL") {
        for (const child of node.childNodes) collect(child, linked || node.tagName === "A");
      }
    }
    collect(block, false);
    return { text, parts };
  }

  function answerMentionLink(label, article, timers) {
    const link = el("a", "mention", label);
    link.href = "#";
    link.addEventListener("click", (event) => {
      event.preventDefault();
      const reduced = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
      article.focus({ preventScroll: true });
      article.scrollIntoView({ block: "nearest", behavior: reduced ? "instant" : "smooth" });
      article.classList.add("is-targeted");
      clearTimeout(timers.get(article));
      timers.set(article, setTimeout(() => article.classList.remove("is-targeted"), 1600));
    });
    return link;
  }

  function linkAnswerMentions(container, entries) {
    const wordCharacter = "[\\p{L}\\p{N}\\p{M}]";
    const titles = [];
    for (const { card, article } of entries) {
      const length = Array.from(card.title || "").length;
      if (length < 4) continue;
      const title = card.title.replace(/[.*+?^$(){}|[\]\\]/g, "\\$&");
      // Look ahead so a rejected overlap cannot hide another occurrence.
      const pattern = "(?<!" + wordCharacter + ")(?=(" + title + ")(?!" + wordCharacter + "))";
      titles.push({ length, pattern: new RegExp(pattern, "giu"), article });
    }
    if (!titles.length) return;
    titles.sort((a, b) => b.length - a.length);
    const timers = new WeakMap();

    answerMentionBlocks(container, (block) => {
      const { text, parts } = answerMentionText(block);
      const occupied = new Uint8Array(text.length);
      // Keep link text for boundary checks and reserve its range against matches.
      for (const { start, end, blocked } of parts) {
        if (blocked) occupied.fill(1, start, end);
      }
      const matches = [];
      for (const { pattern, article } of titles) {
        for (const match of text.matchAll(pattern)) {
          const start = match.index;
          const end = start + match[1].length;
          if (occupied.subarray(start, end).includes(1)) continue;
          occupied.fill(1, start, end);
          matches.push({ start, end, article });
        }
      }
      matches.sort((a, b) => a.start - b.start);

      let matchIndex = 0;
      for (const { node, start, end, blocked } of parts) {
        if (blocked || !(matches[matchIndex]?.start < end)) continue;
        const nodes = [];
        let position = start;
        while (matches[matchIndex]?.start < end) {
          const match = matches[matchIndex];
          const pieceStart = Math.max(start, match.start);
          const pieceEnd = Math.min(end, match.end);
          const prefix = text.slice(position, pieceStart);
          if (prefix) nodes.push(document.createTextNode(prefix));
          nodes.push(answerMentionLink(text.slice(pieceStart, pieceEnd), match.article, timers));
          position = pieceEnd;
          if (match.end > end) break;
          matchIndex++;
        }
        const suffix = text.slice(position, end);
        if (suffix) nodes.push(document.createTextNode(suffix));
        node.replaceWith(...nodes);
      }
    });
  }

  function answerSection(title, count) {
    const section = el("section");
    const heading = el("h3", "", title);
    if (count !== undefined) heading.append(el("span", "muted answer-count", " " + count));
    section.append(heading);
    return section;
  }

  function answerCount(count, noun) {
    return count + " " + noun + (count === 1 ? "" : "s");
  }

  function answerSpecs(features) {
    const specs = el("dl", "answer-specs");
    for (const evidence of features) {
      specs.append(el("dt", "", evidenceName(evidence)), el("dd", "", evidenceValue(evidence)));
    }
    return specs;
  }

  function passageTitle(passage) {
    return passage.document_title || passage.source || passage.document_id;
  }

  function answerPassageSource(passage) {
    return {
      kind: "passage", title: passageTitle(passage),
      documents: [{ document_id: passage.document_id, passage_ids: [passage.chunk_id] }],
    };
  }

  function answerCardSources(card, sources, passages) {
    const ids = card.passage_ids || [];
    if (sources == null) {
      return ids.map((id) => passages.get(id)).filter(Boolean).map(answerPassageSource);
    }
    // Match by passage IDs, not by key: source keys are opaque.
    const selected = new Set(ids);
    return sources.map((source) => ({
      ...source, documents: source.documents.filter((doc) => (doc.passage_ids || []).some((id) => selected.has(id))),
    })).filter((source) => source.documents.length);
  }

  function partDocumentLink(doc) {
    const link = documentLink(doc.document_id, doc.label);
    link.title = doc.title;
    return link;
  }

  function answerCardDetails(card, features, sources) {
    const notes = card.texts || [];
    const omitted = (card.features_omitted || 0) + (card.texts_omitted || 0);
    const counts = [
      features.length && answerCount(features.length, "more spec"),
      notes.length && answerCount(notes.length, "note"),
      sources.length && answerCount(sources.length, "source"),
    ].filter(Boolean);
    if (!counts.length && !omitted) return null;

    const details = el("details", "answer-card-details");
    details.append(el("summary", "", counts.join(", ") || omitted + " more not returned"));
    if (features.length) details.append(answerSpecs(features));
    if (card.features_omitted) details.append(el("p", "muted", card.features_omitted + " more not returned"));
    if (notes.length || card.texts_omitted) {
      details.append(el("h5", "", "Notes"));
      for (const note of notes) {
        const key = note.key.replace(/_/g, " ");
        const prefix = key + ":";
        const text = note.text.slice(0, prefix.length).toLowerCase() === prefix.toLowerCase()
          ? note.text.slice(prefix.length).trimStart() : note.text;
        details.append(
          el("p", "answer-note-key muted", key),
          el("p", "answer-note", text + (note.excerpt_cut ? "…" : "")),
        );
      }
      if (card.texts_omitted) details.append(el("p", "muted", card.texts_omitted + " more not returned"));
    }
    if (sources.length) {
      details.append(el("h5", "", "Sources"));
      const list = el("ul", "answer-card-sources");
      for (const source of sources) {
        const item = el("li");
        if (source.kind === "part") {
          item.append(document.createTextNode(source.title));
          for (const doc of source.documents) {
            const line = el("div");
            line.append(partDocumentLink(doc));
            item.append(line);
          }
        } else {
          item.append(documentLink(source.documents[0].document_id, source.title));
        }
        list.append(item);
      }
      details.append(list);
    }
    return details;
  }

  function renderAnswerProducts(title, entries, boxes) {
    const section = answerSection(title, entries.length);
    if (!entries.length) {
      section.append(el("p", "muted answer-empty", "No products cited."));
      return section;
    }
    const grid = el("div", "answer-grid");
    for (const { card, article, sources } of entries) {
      const heading = el("h4");
      const title = card.title || card.product_id;
      const link = answerExternalLink(card.link, title);
      if (link) heading.append(link);
      else heading.textContent = title;
      article.append(heading);

      if (card.brand) article.append(el("p", "answer-card-meta muted", card.brand));
      const category = [card.category, card.subcategory].filter(Boolean).join(" › ");
      if (category) article.append(el("p", "answer-card-meta muted", category));
      const features = card.features || [];
      if (features.length) article.append(answerSpecs(features.slice(0, 4)));
      const details = answerCardDetails(card, features.slice(4), sources);
      if (details) article.append(details);

      const tick = el("input");
      tick.type = "checkbox";
      tick.value = card.product_id;
      tick.addEventListener("change", updateAnswerContext);
      boxes.push(tick);
      const label = el("label");
      label.append(tick, document.createTextNode("Use in follow-up"));
      const footer = el("footer");
      footer.append(label, el("small", "muted", card.product_id));
      article.append(footer);
      grid.append(article);
    }
    section.append(grid);
    return section;
  }

  function renderAnswerComparison(comparison, titles) {
    const section = answerSection("Comparison");
    const wrapper = el("div", "answer-comparison");
    wrapper.tabIndex = 0;
    const table = el("table");
    table.setAttribute("aria-label", "Product comparison");
    const thead = el("thead");
    const tbody = el("tbody");
    const headers = el("tr");
    for (const title of ["Feature", ...comparison.product_ids.map((id) => titles.get(id) || id)]) {
      const header = el("th", "", title);
      header.scope = "col";
      headers.append(header);
    }
    thead.append(headers);

    const equalRows = [];
    for (const row of comparison.rows) {
      const cells = comparison.product_ids.map((id) => row.cells[id]);
      const values = cells.map((cell) => cell == null ? null : cell.map(evidenceValue).join("; "));
      const differs = new Set(values).size > 1;
      const tr = el("tr", differs ? "differs" : "");
      if (!differs) equalRows.push(tr);
      const header = el("th", "", cells.find((cell) => cell?.length)?.[0]?.feature?.name || row.feature_id);
      header.scope = "row";
      if (differs) {
        const marker = el("span", "answer-diff-marker");
        marker.setAttribute("aria-label", "Differs");
        marker.setAttribute("role", "img");
        header.append(marker);
      }
      tr.append(header);
      for (const value of values) tr.append(el("td", "", value ?? "—"));
      tbody.append(tr);
    }
    table.append(thead, tbody);
    wrapper.append(table);

    const controls = el("div", "answer-comparison-controls");
    const count = el("span", "muted",
      answerCount(comparison.rows.length, "spec") + ", " + (comparison.rows.length - equalRows.length) + " differ",
    );
    const filter = el("input");
    filter.type = "checkbox";
    filter.addEventListener("change", () => {
      for (const row of equalRows) row.hidden = filter.checked;
    });
    const label = el("label");
    label.append(filter, document.createTextNode("Only differences"));
    controls.append(count, label);
    section.append(controls, wrapper);
    return section;
  }

  function renderAnswerSources(sources, passages, titles) {
    const section = answerSection("Sources");
    section.className = "answer-sources";
    sources.forEach((source, index) => {
      const entry = el("details", "answer-source");
      entry.open = index === 0;
      const summary = el("summary");
      const members = source.documents.map((doc) => ({
        doc, passages: doc.passage_ids.map((id) => passages.get(id)).filter(Boolean),
      }));
      if (source.kind === "part") {
        summary.append(document.createTextNode(source.title));
      } else {
        summary.append(documentLink(members[0].doc.document_id, source.title));
        const documentDate = members[0].passages[0]?.document_date;
        const date = documentDate ? new Date(documentDate) : null;
        if (date && !Number.isNaN(date.getTime())) {
          const time = el("time", "muted", date.toLocaleDateString("en-GB", {
            day: "numeric", month: "short", year: "numeric", timeZone: "UTC",
          }));
          time.dateTime = documentDate;
          summary.append(time);
        }
      }
      const linked = new Set(members.flatMap((member) => member.passages)
        .flatMap((passage) => (passage.links || []).map(({ product_id }) => product_id)));
      if (linked.size) {
        summary.append(el("span", "muted answer-source-links",
          "Linked to: " + Array.from(linked, (id) => titles.get(id) || id).join(", "),
        ));
      }
      entry.append(summary);
      for (const member of members) {
        if (source.kind === "part") {
          const line = el("p");
          line.append(partDocumentLink(member.doc));
          entry.append(line);
        }
        const excerpts = member.passages.flatMap((passage) => passage.excerpts || []);
        if (!excerpts.length) continue;
        const body = el("div", "answer-excerpts");
        body.tabIndex = 0;
        for (const excerpt of excerpts) {
          const part = el("div", "answer-excerpt");
          renderMarkdownInto(part, excerpt.text);
          body.append(part);
        }
        entry.append(body);
      }
      section.append(entry);
    });
    return section;
  }

  let answerJSONURL;

  function clearAnswerJSONDownload() {
    if (answerJSONURL) URL.revokeObjectURL(answerJSONURL);
    answerJSONURL = undefined;
  }

  function renderAnswerJSON(json) {
    const view = el("div", "answer-data");
    const toolbar = el("div", "answer-json-toolbar");
    const copy = el("button", "", "Copy JSON");
    copy.type = "button";
    const feedback = el("span", "muted");
    feedback.setAttribute("role", "status");
    let copyTimer;
    copy.addEventListener("click", async () => {
      clearTimeout(copyTimer);
      copy.disabled = true;
      feedback.textContent = "";
      try {
        await navigator.clipboard.writeText(json);
        copy.textContent = "Copied";
        copyTimer = setTimeout(() => { copy.textContent = "Copy JSON"; }, 1500);
      } catch (_) {
        copy.textContent = "Copy JSON";
        feedback.textContent = "Copy failed: select the text below";
      } finally {
        copy.disabled = false;
      }
    });
    const download = el("a", "", "Download JSON");
    const file = new Blob([json], { type: "application/json" });
    const url = URL.createObjectURL(file);
    download.href = url;
    download.download = "gkg-answer.json";
    const size = file.size < 1000 ? file.size + " B" : (file.size / 1000).toFixed(1) + " KB";
    toolbar.append(copy, download, el("span", "muted", size), feedback);

    const pre = el("pre", "answer-json");
    pre.tabIndex = 0;
    const tokens = /"(?:[^"\\]|\\.)*"(:)?|-?\d+(?:\.\d+)?(?:e[+-]?\d+)?|true|false|null/gi;
    let position = 0;
    for (const match of json.matchAll(tokens)) {
      const key = Boolean(match[1]);
      const token = key ? match[0].slice(0, -1) : match[0];
      const kind = key ? "json-key" : token[0] === '"' ? "json-string" : "json-value";
      if (position < match.index) pre.append(document.createTextNode(json.slice(position, match.index)));
      pre.append(el("span", kind, token));
      position = match.index + token.length;
    }
    if (position < json.length) pre.append(document.createTextNode(json.slice(position)));
    view.append(toolbar, pre);
    return { view, url };
  }

  const answerWarnings = new Map([
    ["truncated", "reply cut short"], ["budget_final", "tool budget reached"],
    ["no_answer", "no answer produced"], ["final_turn_failed", "final model turn failed"],
  ]);

  function answerWarningLabels(res) {
    return (res.warnings || []).map((code) => answerWarnings.get(code) || code);
  }

  function incompleteAnswerLabel(res, partialLabel) {
    if (res.status !== "incomplete") return "";
    return res.warnings?.includes("truncated") ? partialLabel + ": reply cut short" : partialLabel;
  }

  function structuredAnswerAnnouncement(res) {
    const incomplete = incompleteAnswerLabel(res, "Partial answer");
    if (incomplete) return incomplete;
    const products = res.products?.length ?? 0;
    const alternatives = res.alternatives?.length ?? 0;
    const sources = res.sources?.length ?? res.passages?.length ?? 0;
    const counts = [
      products && answerCount(products, "product"),
      alternatives && answerCount(alternatives, "alternative"),
      sources && answerCount(sources, "source"),
    ];
    return "Answer ready: " + (counts.filter(Boolean).join(", ") || "no products");
  }

  function answerViewBar(res, reading, data) {
    const bar = el("div", "answer-view-bar");
    const switcher = el("div", "answer-switch");
    switcher.setAttribute("role", "group");
    switcher.setAttribute("aria-label", "Structured answer view");
    const answer = el("button", "", "Answer");
    const json = el("button", "", "Data");
    function showData(visible) {
      reading.hidden = visible;
      data.hidden = !visible;
      answer.setAttribute("aria-pressed", String(!visible));
      json.setAttribute("aria-pressed", String(visible));
    }
    answer.type = json.type = "button";
    answer.addEventListener("click", () => showData(false));
    json.addEventListener("click", () => showData(true));
    showData(false);
    switcher.append(answer, json);
    const status = el("div", "answer-status");
    const label = incompleteAnswerLabel(res, "Partial") || "Complete";
    status.append(
      el("span", res.status === "incomplete" ? "answer-status-pill partial" : "answer-status-pill complete", label),
      el("span", "muted", ((res.trace?.ms ?? 0) / 1000).toFixed(1) + " s"),
    );
    bar.append(switcher, status);
    return bar;
  }

  function renderStructuredAnswer(res, rawText) {
    const result = el("div", "structured-answer");
    const reading = el("div", "answer-reading");
    const products = res.products || [];
    const alternatives = res.alternatives || [];
    const passages = res.passages || [];
    const byChunk = new Map(passages.map((passage) => [passage.chunk_id, passage]));
    const sources = res.sources ?? passages.map(answerPassageSource);
    const entries = [...products, ...alternatives].map((card, index) => {
      const article = el("article", "answer-card");
      article.id = "answer-card-" + index;
      article.tabIndex = -1;
      return { card, article, sources: answerCardSources(card, res.sources, byChunk) };
    });
    const titles = new Map(entries.map(({ card }) => [card.product_id, card.title]));
    const boxes = [];

    const summary = el("section", "answer-summary");
    const prose = el("div", "answer-model");
    renderMarkdownInto(prose, res.output_text, { decorate: (container) => linkAnswerMentions(container, entries) });
    summary.append(prose, el("p", "answer-summary-note muted",
      "Written by the model. Check it against the products and sources below.",
    ));
    if (res.warnings?.length) {
      summary.append(el("p", "answer-warnings muted", "Warnings: " + answerWarningLabels(res).join(", ")));
    }
    reading.append(summary, renderAnswerProducts("Products", entries.slice(0, products.length), boxes));
    if (alternatives.length) reading.append(renderAnswerProducts("Alternatives", entries.slice(products.length), boxes));
    if (res.comparison?.rows.length) reading.append(renderAnswerComparison(res.comparison, titles));
    if (sources.length) reading.append(renderAnswerSources(sources, byChunk, titles));

    const dropped = res.dropped || {};
    const trace = res.trace || {};
    const trail = el("p", "muted answer-debug");
    if (trace.tools?.length) trail.append(el("span", "", trace.tools.join(" › ")));
    const usage = res.usage;
    trail.append(el("span", "", answerCount(usage?.steps ?? trace.steps ?? 0, "step")));
    if (usage) {
      const tokens = `${answerCount(usage.total_tokens, "token")} (${usage.input_tokens} input, ${usage.output_tokens} output${usage.estimated ? ", estimated" : ""})`;
      trail.append(el("span", "", answerCount(usage.tool_calls, "tool call")), el("span", "", tokens));
    }
    trail.append(el("span", "", "dropped " + (dropped.not_returned ?? 0) + " not returned, " + (dropped.not_found ?? 0) + " not found"));
    reading.append(trail);
    const data = renderAnswerJSON(rawText);
    result.append(answerViewBar(res, reading, data.view), reading, data.view);
    clearAnswerJSONDownload();
    answerJSONURL = data.url;
    setAnswerDownload("");
    $("ask-evidence").replaceChildren();
    $("ask-answer").replaceChildren(result);
    followUpBoxes = boxes;
  }

  let failedAnswerJSONURL;

  function clearFailedAnswerData() {
    if (failedAnswerJSONURL) URL.revokeObjectURL(failedAnswerJSONURL);
    failedAnswerJSONURL = undefined;
    $("ask-failure-data").replaceChildren();
  }

  function showAskFailure(statusNode, message, rawText) {
    statusNode.textContent = message;
    statusNode.className = "muted error";
    if (!rawText) return;
    const data = renderAnswerJSON(rawText);
    const details = el("details");
    details.append(el("summary", "", "Failed response data"), data.view);
    $("ask-failure-data").append(details);
    failedAnswerJSONURL = data.url;
  }

  function structuredError(err) {
    if (err.status === 501 || err.code === "agent_disabled") {
      showAskModes(false, true);
      return "Structured answers are not enabled on this server.";
    }
    switch (err.code) {
      case "caller_unattested": return "gkg could not verify the caller. Check how you signed in and try again.";
      case "conversation_deleted": return "The conversation was deleted. Start a new conversation and try again.";
      case "compaction_failed": return "gkg could not compact the conversation. Start a new conversation or shorten the question.";
    }
    switch (err.status) {
      case 400: return err.detail || "The request was rejected (HTTP 400).";
      case 413: return "The question or conversation is too large. Shorten it or start a new conversation.";
      case 502: return "gkg is unavailable right now (the agent or a graph read failed). Try again.";
      case 504: return "gkg timed out before the answer was ready. Try again or narrow the question.";
      default: return String(err.message || err);
    }
  }

  function addCallerInstructions(request) {
    const instructions = $("ask-instructions").value;
    if (instructions.trim()) {
      if (new TextEncoder().encode(instructions).length > 32 * 1024) {
        throw new Error("The system prompt is limited to 32 KiB of UTF-8 text.");
      }
      request.instructions = instructions;
      request.instructions_mode = $("ask-instructions-mode").value;
    }
  }

  function structuredPayload({ question, domain, generation }) {
    if (!domain) throw new Error("Choose a domain: structured answers are scoped to one domain.");
    if (Array.from(question).length > 8000) throw new Error("Structured questions are limited to 8,000 characters.");
    const request = { input: question, domain, store: false, include: ["all"] };
    addCallerInstructions(request);
    for (const { key, id, max, error } of answerLimits) {
      const field = $(id);
      if (field.validity?.badInput) throw new Error(error);
      if (field.value === "") continue;
      const value = Number(field.value);
      if (!Number.isInteger(value) || value < 1 || value > max) throw new Error(error);
      request[key] = value;
    }
    addAnswerContext(request);
    if (generation) {
      if (Object.values(generation).some((value) => typeof value === "number" && !Number.isFinite(value))) {
        throw new Error("Generation settings must contain finite values.");
      }
      request.generation = generation;
    }
    return request;
  }

  async function askStructured(askRequest, statusNode, submit) {
    const controller = new AbortController();
    pendingAsk = controller;
    setBusy(submit, true, "Asking…");
    statusNode.className = "muted";
    statusNode.textContent = "thinking…";
    let rawText;
    try {
      const request = structuredPayload(askRequest);
      const reply = await api("/v1/agent/responses", {
        method: "POST", json: request, expectedStatus: 200, signal: controller.signal, withRawText: true,
      });
      // The user may reset the conversation or leave its domain while waiting.
      if (pendingAsk !== controller) return;
      const res = reply.data;
      rawText = reply.rawText;
      if (res?.contract !== "gkg-answer/2" || !["completed", "incomplete", "failed"].includes(res.status)) {
        throw new Error("Unexpected structured answer format.");
      }
      if (res.status === "failed") {
        const warnings = answerWarningLabels(res);
        const message = warnings.length ? "No usable answer. " + warnings.join(", ") + "." : "No usable answer. Try again.";
        showAskFailure(statusNode, message, rawText);
        return;
      }
      renderStructuredAnswer(res, rawText);
      followUpDomain = request.domain;
      rememberAnswer(request.input, res.output_text);
      statusNode.textContent = structuredAnswerAnnouncement(res);
    } catch (err) {
      if (pendingAsk !== controller) return;
      showAskFailure(statusNode, structuredError(err), err.rawText ?? rawText);
    } finally {
      if (pendingAsk === controller) {
        pendingAsk = null;
        if (askContext) updateAnswerContext();
        setBusy(submit, false);
      }
    }
  }

  async function askText(request, statusNode, submit) {
    const controller = new AbortController();
    const { signal } = controller;
    const shared = askContext;
    if (shared) {
      pendingAsk = controller;
    } else {
      pendingLegacyTextAsk = controller;
      followUpBoxes = [];
      clearAnswerJSONDownload();
      setAnswerDownload("");
      $("ask-answer").replaceChildren();
      $("ask-evidence").replaceChildren();
      $("ask-mode").disabled = true;
    }
    setBusy(submit, true, "Asking…");
    statusNode.className = "muted";
    statusNode.textContent = "thinking…";
    try {
      addCallerInstructions(request);
      if (shared) addAnswerContext(request);
      if (askStreaming && typeof ReadableStream === "function" &&
        typeof ReadableStream.prototype.getReader === "function" && typeof TextDecoder === "function") {
        await askViaStream(request, statusNode, signal, shared);
        return;
      }
      const res = await api("/v1/agent/ask", {
        method: "POST",
        json: request,
        accept: "application/json",
        signal,
      });
      signal.throwIfAborted();
      finishTextAnswer(res, statusNode, request.question, shared);
    } catch (err) {
      if (!signal.aborted) showAskFailure(statusNode, String(err.message || err));
    } finally {
      if (!signal.aborted) {
        if (shared) {
          pendingAsk = null;
          clearAskProgress();
          updateAnswerContext();
        } else {
          pendingLegacyTextAsk = null;
          $("ask-mode").disabled = false;
        }
        setBusy(submit, false);
      }
    }
  }

  async function ask() {
    const question = $("ask-input").value.trim();
    const statusNode = $("ask-status");
    const submit = $("ask-submit");
    if (!question || submit.disabled) return;
    clearFailedAnswerData();
    let request;
    try {
      request = askPayload(question);
    } catch (err) {
      showAskFailure(statusNode, String(err.message || err));
      return;
    }
    if (structuredMode()) return askStructured(request, statusNode, submit);
    return askText(request, statusNode, submit);
  }

  // ---- documents + ingest -------------------------------------------------

  function statusBadge(status) {
    const span = el("span", "badge", status || "unknown");
    if (status) span.classList.add(status);
    return span;
  }

  function documentDateSuffix(doc) {
    if (!doc.document_date) return "";
    const origin = doc.document_date_source ? " (" + doc.document_date_source + ")" : "";
    return " · " + doc.document_date + origin;
  }

  async function loadDocuments() {
    const list = $("documents");
    list.replaceChildren(el("li", "muted", "Loading…"));
    let data;
    try {
      data = await api("/v1/documents");
    } catch (err) {
      fail(list, err);
      return;
    }
    const docs = (data && data.documents) || [];
    list.replaceChildren();
    if (!docs.length) {
      list.append(el("li", "muted", "Nothing ingested yet."));
      return;
    }
    for (const d of docs.slice(0, 50)) {
      const item = el("li");
      const head = el("div");
      head.append(statusBadge(d.status));
      head.append(document.createTextNode(d.title || d.source || d.id));
      if (d.domain) {
        head.append(el("span", "badge", domainName(d.domain)));
      }
      const del = el("button", "mini doc-del", "✕");
      del.type = "button";
      del.title = "delete this document";
      del.setAttribute("aria-label", "Delete " + (d.title || d.source || d.id));
      del.addEventListener("click", (ev) => {
        // The row itself opens the reader: keep the delete self-contained.
        ev.stopPropagation();
        deleteDocument(d.id).catch(() => {});
      });
      head.append(del);
      item.append(head);
      const metadata = (d.source_kind || "?") + " · " + d.id + documentDateSuffix(d);
      item.append(el("div", "snippet", metadata));
      item.classList.add("hit");
      item.addEventListener("click", () => {
        openDocument(d.id).catch(() => {});
      });
      list.append(item);
    }
  }

  async function pollStatus(id, statusNode, message) {
    const documentPath = "/v1/documents/" + encodeURIComponent(id);
    for (let i = 0; i < STATUS_POLL_MAX; i++) {
      let s;
      try {
        s = await api(documentPath + "/status");
      } catch (err) {
        statusNode.textContent =
          "status unavailable: " + String(err.message || err);
        return;
      }
      statusNode.textContent = message + " · " + s.status;
      if (
        s.status === "done" ||
        s.status === "failed" ||
        s.status === "superseded"
      ) {
        if (s.error) statusNode.textContent += " · " + s.error;
        if (s.status === "done" && s.domain) {
          // A domain created by detection during this ingest is not listed yet.
          if (!domainNames.has(s.domain)) await loadDomains();
          statusNode.textContent += " · " + domainName(s.domain);
        }
        await loadDocuments();
        return;
      }
      await new Promise((resolve) => setTimeout(resolve, STATUS_POLL_MS));
    }
    statusNode.textContent =
      message + " is still processing; refresh Documents later";
  }

  async function ingest() {
    const statusNode = $("ingest-status");
    if (ingestDomainNeedsSelection) {
      statusNode.textContent = INGEST_DOMAIN_RESELECT;
      statusNode.className = "muted error";
      return;
    }
    const kind = $("ingest-kind").value;
    const domain = $("ingest-domain").value;
    const body = $("ingest-body").value.trim();
    const source = $("ingest-source").value.trim();
    const labels = $("ingest-labels").value.trim();
    const date = $("ingest-date").value.trim();
    const submit = $("ingest-submit");
    const fileInput = $("ingest-file");
    const file = kind === "file" && fileInput.files ? fileInput.files[0] : null;
    if (kind === "file" && !file) {
      statusNode.textContent = "choose a file first";
      statusNode.className = "muted error";
      return;
    }
    if (kind !== "file" && !body) return;
    const opts = { method: "POST" };
    if (kind === "file") {
      // FormData must go through untouched: the browser sets the multipart
      // Content-Type with the boundary itself.
      const form = new FormData();
      form.append("file", file);
      if (source) form.append("source", source);
      if (labels) form.append("labels", labels);
      if (date) form.append("document_date", date);
      if (domain) form.append("domain", domain);
      opts.form = form;
    } else {
      const payload = kind === "url" ? { url: body } : { text: body };
      if (source) payload.source = source;
      if (labels) payload.labels = labels;
      if (date) payload.document_date = date;
      if (domain) payload.domain = domain;
      opts.json = payload;
    }
    setBusy(submit, true, "Submitting…");
    statusNode.className = "muted";
    statusNode.textContent = "";
    try {
      const res = await api("/v1/ingest", opts);
      if (kind === "file") fileInput.value = "";
      if (res.noop && res.duplicate_of) {
        const { id, source } = res.duplicate_of;
        statusNode.replaceChildren(document.createTextNode("Already stored as "), documentLink(id, source));
        return;
      }
      const message = "document " + res.document_id + (res.noop ? " (no reprocessing)" : "");
      statusNode.textContent = message + (res.noop ? "" : " queued");
      await pollStatus(res.document_id, statusNode, message);
    } catch (err) {
      const message = String(err.message || err);
      statusNode.textContent = err.code ? err.code + ": " + message : message;
      statusNode.className = "muted error";
      if (err.code === "unknown_domain") await loadDomains();
    } finally {
      setBusy(submit, false);
    }
  }

  // deleteDocument removes a document with its whole version chain
  // (DELETE /v1/documents/{id}?chain=1): chunks, facts and mentions go too,
  // and there is no undo — hence the confirm. The API default stays
  // per-version; the UI sends the chain flag on purpose.
  async function deleteDocument(id) {
    if (
      !window.confirm(
        "Delete document " +
          id +
          "?\n\nChunks, facts and mentions are removed permanently — including older versions of the same source. This cannot be undone.",
      )
    ) {
      return;
    }
    const status = $("docs-status");
    status.className = "muted";
    status.textContent = "deleting…";
    try {
      const res = await api(
        "/v1/documents/" + encodeURIComponent(id) + "?chain=1",
        { method: "DELETE" },
      );
      const n = (res && res.deleted) || 0;
      status.textContent =
        "deleted " + n + (n === 1 ? " version" : " versions");
      await loadDocuments();
    } catch (err) {
      status.className = "muted error";
      status.textContent = String(err.message || err);
    }
  }

  // ---- document reader ----------------------------------------------------

  // openDocument shows the reader panel with the server-rendered markdown
  // (GET /v1/documents/{id}/content): the fold + render happens server-side,
  // the page injects the returned HTML and hardens external links.
  async function openDocument(id) {
    const panel = $("reader");
    panel.hidden = false;
    const title = $("reader-title");
    const meta = $("reader-meta");
    const banner = $("reader-banner");
    const body = $("reader-body");
    title.textContent = "Loading…";
    meta.replaceChildren();
    banner.hidden = true;
    banner.className = "";
    banner.textContent = "";
    body.replaceChildren();

    let data;
    try {
      data = await api("/v1/documents/" + encodeURIComponent(id) + "/content");
    } catch (err) {
      title.textContent = "Document " + id;
      banner.textContent = String(err.message || err);
      banner.className = "error";
      banner.hidden = false;
      return;
    }
    const doc = (data && data.document) || {};
    title.textContent = doc.title || doc.source || doc.id || id;
    if (doc.domain) {
      meta.append(el("span", "badge", domainName(doc.domain)));
    }
    meta.append(
      document.createTextNode(
        (doc.source_kind || "?") + " · " + (doc.id || id) + " · ",
      ),
    );
    meta.append(statusBadge(doc.status));
    const chunks = (data && data.chunks) || [];
    meta.append(
      document.createTextNode(
        " · " + chunks.length + (chunks.length === 1 ? " chunk" : " chunks") + documentDateSuffix(doc),
      ),
    );
    if (doc.status === "superseded") {
      banner.textContent =
        "Superseded version: the newer version is a separate entry.";
      banner.hidden = false;
    }
    if (doc.status === "failed" && doc.error) {
      banner.textContent = doc.error;
      banner.className = "error";
      banner.hidden = false;
    }
    const html = (data && data.html) || "";
    if (html) {
      insertMarkdown(body, html);
    } else {
      body.append(el("p", "muted", "No stored text."));
    }
  }

  function closeReader() {
    $("reader").hidden = true;
  }

  // ---- wiring -------------------------------------------------------------

  function wire() {
    $("include-low-confidence").addEventListener("change", () => {
      if (selectedEntityID) loadEntity(selectedEntityID).catch(() => {});
    });
    $("search-form").addEventListener("submit", (ev) => {
      ev.preventDefault();
      const query = $("search-input").value.trim();
      if (query) search(query);
    });
    $("docs-refresh").addEventListener("click", () => {
      loadDocuments().catch(() => {});
    });
    $("reader-close").addEventListener("click", () => {
      closeReader();
    });
    $("ingest-form").addEventListener("submit", (ev) => {
      ev.preventDefault();
      ingest();
    });
    $("ingest-domain").addEventListener("change", () => {
      ingestDomainNeedsSelection = false;
      updateIngestDomainNote();
      const statusNode = $("ingest-status");
      if (statusNode.textContent === INGEST_DOMAIN_RESELECT) {
        statusNode.textContent = "";
        statusNode.className = "muted";
      }
    });
    // The file row and the textarea trade places with the kind; required
    // moves with visibility (a hidden required control blocks submit).
    $("ingest-kind").addEventListener("change", () => {
      const isFile = $("ingest-kind").value === "file";
      $("ingest-file-row").hidden = !isFile;
      $("ingest-body").hidden = isFile;
      $("ingest-body").required = !isFile;
      $("ingest-file").required = isFile;
    });
    // Picking a file prefills the source (editable: the same string is the
    // stable identity, so a renamed file still supersedes).
    $("ingest-file").addEventListener("change", () => {
      const f = $("ingest-file").files && $("ingest-file").files[0];
      if (f) $("ingest-source").value = f.name;
    });
    $("ask-settings").addEventListener("invalid", () => {
      $("ask-settings").open = true;
    }, true);
    $("ask-top-k").addEventListener("invalid", () => showAskFailure($("ask-status"), topKError));
    for (const { id, error } of answerLimits) {
      $(id).addEventListener("invalid", () => {
        $("ask-answer-settings").open = true;
        showAskFailure($("ask-status"), error);
      });
    }
    $("ask-mode").addEventListener("change", () => {
      updateAnswerSettings();
      if (askContext) {
        cancelPendingAsk();
        updateAnswerContext();
      } else {
        resetAnswerConversation(true);
      }
      if (structuredMode()) chooseStructuredDomain();
      else if (!askContext) clearAutomaticAskDomain();
    });
    $("ask-domain").addEventListener("change", () => {
      autoStructuredDomain = null;
      if (askContext || structuredMode()) resetAnswerConversation(true);
    });
    $("ask-new-conversation").addEventListener("click", () => resetAnswerConversation());
    $("ask-form").addEventListener("submit", (ev) => {
      ev.preventDefault();
      ask();
    });
    $("auth-save").addEventListener("click", () => {
      cancelPendingAsk(pendingLegacyTextAsk);
      resetAnswerConversation(true);
      apiKey = $("auth-key").value.trim();
      try {
        localStorage.setItem(KEY_STORE, apiKey);
      } catch (_) {}
      $("auth-key").value = "";
      $("auth-bar").hidden = true;
      $("auth-forget").hidden = !apiKey;
      $("status").textContent = "";
      loadDocuments().catch(() => {});
      probeAgent();
      loadDomains();
    });
    $("auth-forget").addEventListener("click", forgetSavedKey);
    $("auth-forget").hidden = !apiKey;
    $("status").textContent = apiKey ? "using a saved API key" : "";
    loadDocuments().catch(() => {});
    probeAgent();
    loadDomains();
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", wire);
  } else {
    wire();
  }
})();
