import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { setImmediate } from "node:timers/promises";
import vm from "node:vm";

const script = readFileSync(new URL("../assets/app.js", import.meta.url), "utf8");
export const html = readFileSync(new URL("../assets/index.html", import.meta.url), "utf8");
export const keyStore = "gkg.api.key";
export const savedKey = "synthetic-saved-key";

class Element {
  #start;

  constructor(tag, hidden = false, innerHTMLWrites = []) {
    this.tag = tag;
    this.hidden = hidden;
    this.value = "";
    this.type = "";
    this.disabled = false;
    this.checked = false;
    this.innerHTMLWrites = innerHTMLWrites;
    this.textContent = "";
    this.dataset = {};
    this.listeners = new Map();
    this.children = [];
    this.className = "";
    this.classList = {
      contains: (name) => this.className.split(/\s+/).includes(name),
      add: (name) => {
        if (!this.classList.contains(name)) this.className = [this.className, name].filter(Boolean).join(" ");
      },
      remove: (name) => {
        this.className = this.className.split(/\s+/).filter((part) => part !== name).join(" ");
      },
    };
    this.scrolls = [];
  }
  get childNodes() {
    if (this.tag === "#text" || !this.textContent) return this.children;
    const text = Object.assign(new Element("#text"), { textContent: this.textContent, parentNode: this });
    return [text, ...this.children];
  }
  get nodeType() { return this.tag === "#text" ? 3 : 1; }
  get tagName() { return this.tag.toUpperCase(); }
  get start() { return this.#start; }
  set start(value) { this.#start = value | 0; }
  set innerHTML(value) {
    this.innerHTMLWrites.push({ tag: this.tag, value });
  }
  addEventListener(name, listener) {
    this.listeners.set(name, listener);
  }
  dispatch(name) {
    assert.ok(this.listeners.has(name), `missing ${name} listener`);
    return this.listeners.get(name)({ preventDefault() {}, stopPropagation() {} });
  }
  append(...children) {
    for (const child of children) child.parentNode = this;
    this.children.push(...children);
  }
  replaceChildren(...children) {
    this.children = [];
    this.append(...children);
  }
  replaceWith(...nodes) {
    const siblings = this.parentNode.children;
    for (const node of nodes) node.parentNode = this.parentNode;
    const index = siblings.indexOf(this);
    if (index >= 0) siblings.splice(index, 1, ...nodes);
    else {
      this.parentNode.textContent = "";
      siblings.unshift(...nodes);
    }
  }
  querySelector(selector) {
    assert.equal(selector, "tbody");
    return this.tbody ??= new Element("tbody", false, this.innerHTMLWrites);
  }
  removeAttribute(name) {
    delete this[name];
  }
  setAttribute(name, value) {
    this[name] = value;
  }
  focus(options) {
    this.focusOptions = options;
    this.ownerDocument.activeElement = this;
  }
  scrollIntoView(options) {
    this.focusedOnScroll = this.ownerDocument.activeElement === this;
    this.scrolls.push(options);
  }
}

export function deepText(node) {
  return node.textContent + node.children.map(deepText).join("");
}

export function holdTextReply(page, path) {
  let sendBody;
  let bodyRequested = false;
  const body = new Promise((resolve) => { sendBody = resolve; });
  // Once fetch returns the response, the test controls when the body arrives.
  const response = Object.assign(new Response(null, { headers: { "Content-Type": "application/json" } }), {
    text() {
      bodyRequested = true;
      return body;
    },
    async json() { return JSON.parse(await this.text()); },
  });
  page.replies.set(path, () => response);
  return { sendBody, get bodyRequested() { return bodyRequested; } };
}

async function fetchReply(reply, signal) {
  if (!signal) return reply();
  signal.throwIfAborted();
  let onAbort;
  const aborted = new Promise((_, reject) => {
    onAbort = () => reject(signal.reason);
    signal.addEventListener("abort", onAbort, { once: true });
  });
  try {
    return await Promise.race([aborted, Promise.resolve().then(reply)]);
  } finally {
    signal.removeEventListener("abort", onAbort);
  }
}

export async function page(key = savedKey, agentStatus = { enabled: true, stream: true }, domainReply, canStream = true, app = script) {
  const elements = new Map();
  const innerHTMLWrites = [];
  for (const match of html.matchAll(/<([a-z][a-z0-9-]*)\b[^>]*\bid="([^"]+)"[^>]*>/g)) {
    const node = new Element(match[1], /\bhidden\b/.test(match[0]), innerHTMLWrites);
    node.disabled = /\bdisabled\b/.test(match[0]);
    elements.set(match[2], node);
  }
  for (const [, id, value] of html.matchAll(/<select\b[^>]*\bid="([^"]+)"[^>]*>\s*<option value="([^"]*)"/g)) {
    elements.get(id).value = value;
  }
  for (const [, id, label] of html.matchAll(/<button\b[^>]*\bid="([^"]+)"[^>]*>([^<]+)<\/button>/g)) {
    elements.get(id).textContent = label;
  }
  const storage = new Map(key ? [[keyStore, key]] : []);
  const session = new Map();
  const browserStorage = (entries) => ({
    getItem: (name) => entries.get(name) ?? null,
    setItem: (name, value) => entries.set(name, value),
    removeItem: (name) => entries.delete(name),
  });
  const requests = [];
  const replies = new Map([["/v1/agent/status", agentStatus]]);
  if (domainReply !== undefined) replies.set("/v1/domains", domainReply);
  let unauthorizedPath = "";
  let challenge = "";
  const clipboard = {
    writes: [], failure: null,
    async writeText(text) {
      clipboard.writes.push(text);
      if (clipboard.failure) throw clipboard.failure;
    },
  };
  const motion = { reduced: false };
  const timers = new Map();
  let nextTimer = 0;
  const document = {
    readyState: "complete",
    activeElement: null,
    getElementById: (id) => elements.get(id),
    createElement: (tag) => Object.assign(new Element(tag, false, innerHTMLWrites), { ownerDocument: document }),
    createElementNS: (_, tag) => document.createElement(tag),
    createTextNode: (text) => Object.assign(new Element("#text"), { textContent: text }),
  };
  vm.runInNewContext(app, {
    document,
    localStorage: browserStorage(storage),
    sessionStorage: browserStorage(session),
    navigator: { clipboard },
    window: { matchMedia: (query) => ({ matches: query === "(prefers-reduced-motion: reduce)" && motion.reduced }) },
    setTimeout: (fn, delay) => {
      timers.set(++nextTimer, { fn, delay });
      return nextTimer;
    },
    clearTimeout: (id) => timers.delete(id),
    Blob, URL, TextDecoder, TextEncoder, ReadableStream: canStream ? ReadableStream : undefined, Option: class extends Element {
      constructor(text, value) { super("option", false, innerHTMLWrites); this.textContent = text; this.value = value; }
    },
    AbortController, FormData,
    fetch: async (path, options) => {
      requests.push({ path, ...options });
      const reply = replies.get(path);
      if (typeof reply === "function") return fetchReply(reply, options.signal);
      options.signal?.throwIfAborted();
      const status = path === unauthorizedPath ? 401 : 200;
      return {
        status,
        ok: status === 200,
        headers: new Headers({ "Content-Type": "application/json", "WWW-Authenticate": challenge || "" }),
        json: async () => reply ?? {},
        text: async () => JSON.stringify(reply ?? {}),
      };
    },
  });
  await setImmediate();
  return {
    document, elements, storage, session, requests, replies, innerHTMLWrites, clipboard, motion, timers,
    runTimers() {
      for (const [id, { fn }] of [...timers]) {
        timers.delete(id);
        fn();
      }
    },
    reject(path, header) {
      unauthorizedPath = path;
      challenge = header;
    },
    async fire(id, event) {
      assert.ok(elements.has(id), `missing #${id}`);
      elements.get(id).dispatch(event);
      await setImmediate();
    },
  };
}
