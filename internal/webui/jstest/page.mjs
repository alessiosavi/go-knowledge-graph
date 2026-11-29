import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { setImmediate } from "node:timers/promises";
import vm from "node:vm";

const script = readFileSync(new URL("../assets/app.js", import.meta.url), "utf8");
export const html = readFileSync(new URL("../assets/index.html", import.meta.url), "utf8");
export const keyStore = "gkg.api.key";
export const savedKey = "synthetic-saved-key";

class Element {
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
    this.classList = { add() {} };
  }
  set innerHTML(value) {
    this.innerHTMLWrites.push({ tag: this.tag, value });
  }
  addEventListener(name, listener) {
    this.listeners.set(name, listener);
  }
  dispatch(name) {
    assert.ok(this.listeners.has(name), `missing ${name} listener`);
    this.listeners.get(name)({ preventDefault() {}, stopPropagation() {} });
  }
  append(...children) {
    this.children.push(...children);
  }
  replaceChildren(...children) {
    this.children = children;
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
}

export function deepText(node) {
  return node.textContent + node.children.map(deepText).join("");
}

export function holdJSONReply(page, path) {
  let sendBody;
  let bodyRequested = false;
  const body = new Promise((resolve) => { sendBody = resolve; });
  // Once fetch returns the response, the test controls when JSON parsing finishes.
  const response = Object.assign(new Response(), {
    json() {
      bodyRequested = true;
      return body;
    },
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

export async function page(key = savedKey, agentStatus = { enabled: true, stream: true }, domainReply) {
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
  const requests = [];
  const replies = new Map([["/v1/agent/status", agentStatus]]);
  if (domainReply !== undefined) replies.set("/v1/domains", domainReply);
  let unauthorizedPath = "";
  let challenge = "";
  vm.runInNewContext(script, {
    document: {
      readyState: "complete",
      getElementById: (id) => elements.get(id),
      createElement: (tag) => new Element(tag, false, innerHTMLWrites),
      createElementNS: (_, tag) => new Element(tag, false, innerHTMLWrites),
      createTextNode: (text) => Object.assign(new Element("#text"), { textContent: text }),
    },
    localStorage: {
      getItem: (name) => storage.get(name) ?? null,
      setItem: (name, value) => storage.set(name, value),
      removeItem: (name) => storage.delete(name),
    },
    Blob, URL, TextDecoder, TextEncoder, Option: class extends Element {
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
        headers: { get: (name) => name.toLowerCase() === "www-authenticate" ? challenge : null },
        json: async () => reply ?? {},
      };
    },
  });
  await setImmediate();
  return {
    elements, storage, requests, replies, innerHTMLWrites,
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
