type Callable = (...args: never[]) => unknown;

const SHELL = "Access Layer";

// Builds a function that always throws a TypeError naming the disabled feature.
function deny(name: string): () => never {
  return () => {
    throw new TypeError(`${name} is disabled in ${SHELL}`);
  };
}

// Replaces a configurable accessor's setter with a throwing one.
function lockSetter(proto: object | undefined, prop: string): void {
  const d = proto && Object.getOwnPropertyDescriptor(proto, prop);
  if (d && d.configurable) {
    Object.defineProperty(proto, prop, { ...(d.get && { get: d.get }), set: deny(prop), configurable: false });
  }
}

// Replaces a property with a fixed value that cannot be changed or redefined.
function lockValue(obj: object | undefined, prop: string, value: unknown): void {
  if (obj && prop in obj) {
    Object.defineProperty(obj, prop, { value, writable: false, configurable: false });
  }
}

function lockMethod(obj: object | undefined, prop: string): void {
  lockValue(obj, prop, deny(prop));
}

const unsafeAttr = (name: unknown): boolean => {
  const n = String(name).toLowerCase();
  return n.startsWith("on") || n === "srcdoc";
};

// Raw HTML parsing sinks, except Element.innerHTML, which the caller locks last.
function lockHtmlSinks(): void {
  lockSetter(Element.prototype, "outerHTML");
  lockSetter(ShadowRoot.prototype, "innerHTML");
  lockSetter(HTMLIFrameElement.prototype, "srcdoc");
  lockMethod(Element.prototype, "insertAdjacentHTML");
  lockMethod(Element.prototype, "setHTMLUnsafe");
  lockMethod(ShadowRoot.prototype, "setHTMLUnsafe");
  lockMethod(Document, "parseHTMLUnsafe");
  lockMethod(Document.prototype, "write");
  lockMethod(Document.prototype, "writeln");
  lockMethod(Document.prototype, "execCommand");
  lockMethod(Range.prototype, "createContextualFragment");
  lockMethod(DOMParser.prototype, "parseFromString");
}

// Refuses attributes that run code or load HTML.
function lockAttributes(): void {
  const setAttr = Element.prototype.setAttribute;
  const setAttrNS = Element.prototype.setAttributeNS;
  lockValue(Element.prototype, "setAttribute", function (this: Element, name: string, value: string) {
    if (unsafeAttr(name)) throw new TypeError(`setAttribute(${name}) is disabled in ${SHELL}`);
    return setAttr.call(this, name, value);
  });
  lockValue(Element.prototype, "setAttributeNS", function (this: Element, ns: string | null, name: string, value: string) {
    if (unsafeAttr(String(name).split(":").pop())) throw new TypeError(`setAttributeNS(${name}) is disabled in ${SHELL}`);
    return setAttrNS.call(this, ns, name, value);
  });
}

// Refuses frame, object and embed elements.
function lockFrames(): void {
  const frameTags = new Set(["iframe", "frame", "object", "embed"]);
  const createEl = Document.prototype.createElement as (this: Document, tag: string, opts?: unknown) => Element;
  const createElNS = Document.prototype.createElementNS as (this: Document, ns: string | null, tag: string, opts?: unknown) => Element;
  lockValue(Document.prototype, "createElement", function (this: Document, tag: string, opts?: unknown) {
    if (frameTags.has(String(tag).toLowerCase())) throw new TypeError(`<${tag}> is disabled in ${SHELL}`);
    return createEl.call(this, tag, opts);
  });
  lockValue(Document.prototype, "createElementNS", function (this: Document, ns: string | null, tag: string, opts?: unknown) {
    if (frameTags.has(String(tag).split(":").pop()?.toLowerCase() ?? "")) throw new TypeError(`<${tag}> is disabled in ${SHELL}`);
    return createElNS.call(this, ns, tag, opts);
  });
}

// Refuses string-to-code. eval and Function stay open under WebDriver, because Playwright evaluates through them.
function lockStringCode(): void {
  const win = window as unknown as Record<string, Callable>;
  if (!navigator.webdriver) lockValue(window, "eval", deny("eval"));
  const ctors = [function () {}, async function () {}, function* () {}, async function* () {}].map((f) => f.constructor);
  for (const C of ctors) {
    lockValue(C.prototype, "constructor", deny(C.name || "Function"));
  }
  if (!navigator.webdriver) lockValue(window, "Function", deny("Function"));
  for (const t of ["setTimeout", "setInterval"]) {
    const orig = win[t] as unknown as (handler: unknown, ...rest: unknown[]) => unknown;
    lockValue(window, t, function (handler: unknown, ...rest: unknown[]) {
      if (typeof handler !== "function") throw new TypeError(`${t} with a string is disabled in ${SHELL}`);
      return orig.call(window, handler, ...rest);
    });
  }
}

// Installs the native shell's sink lock (cmd/desktop/shell_darwin.m, kALSinkLockScript) in the dev page.
export function installDevSinkLock(): void {
  lockHtmlSinks();
  lockAttributes();
  lockFrames();
  lockStringCode();
  lockSetter(Element.prototype, "innerHTML");
}
