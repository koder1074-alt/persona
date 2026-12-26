import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";

const read = (path) => readFileSync(new URL(`../${path}`, import.meta.url), "utf8");

function makeNode(tag) {
  const children = [];
  const selectors = new Map();
  const node = {
    tagName: tag.toUpperCase(),
    isConnected: true,
    style: {
      setProperty() {},
      removeProperty() {},
    },
    classList: {
      add() {},
      remove() {},
      toggle() {},
    },
    setAttribute() {},
    addEventListener() {},
    contains() { return false; },
    remove() { this.isConnected = false; },
    append(...items) { children.push(...items); },
    appendChild(item) { children.push(item); return item; },
    insertBefore(item) { children.push(item); return item; },
    focus() {},
    querySelector(sel) {
      if (sel === "img") return children.find((c) => c.tagName === "IMG") || null;
      if (!selectors.has(sel)) selectors.set(sel, makeNode("div"));
      return selectors.get(sel);
    },
    querySelectorAll() { return []; },
    attachShadow() { return makeNode("shadow"); },
  };
  return node;
}

async function runCropScenario({ rect, viewport = { width: 1000, height: 800, dpr: 2 } }) {
  const draws = [];
  const listeners = new Map();
  const targetEl = {
    nodeType: 1,
    tagName: "ARTICLE",
    id: "post",
    isConnected: true,
    classList: [],
    getAttribute: () => null,
    innerText: "Article body",
    getBoundingClientRect: () => ({
      x: rect.x,
      y: rect.y,
      width: rect.width,
      height: rect.height,
    }),
  };

  const document = {
    hidden: false,
    title: "Test Page",
    documentElement: makeNode("html"),
    elementFromPoint: () => targetEl,
    addEventListener(type, fn) { listeners.set(type, fn); },
    removeEventListener(type) { listeners.delete(type); },
    createElement(tag) {
      if (tag === "canvas") {
        const canvas = {
          width: 0,
          height: 0,
          getContext() {
            return {
              drawImage(img, sx, sy, sw, sh, dx, dy, dw, dh) {
                draws.push({ imgW: img.width, imgH: img.height, sx, sy, sw, sh, dx, dy, dw, dh, canvasW: canvas.width, canvasH: canvas.height });
              },
            };
          },
          toDataURL() { return "data:image/jpeg;base64,AAAA"; },
        };
        return canvas;
      }
      return makeNode(tag);
    },
  };

  class FakeImage {
    set src(value) {
      this._src = value;
      this.width = viewport.width * viewport.dpr;
      this.height = viewport.height * viewport.dpr;
      queueMicrotask(() => this.onload?.());
    }
  }

  const world = vm.createContext({
    document,
    Image: FakeImage,
    URL,
    DOMRect: class { constructor(x, y, width, height) { Object.assign(this, { x, y, width, height }); } },
    location: { href: "https://example.com/article" },
    innerWidth: viewport.width,
    innerHeight: viewport.height,
    scrollX: 0,
    scrollY: 0,
    devicePixelRatio: viewport.dpr,
    setTimeout: (fn, ms = 0) => {
      if (ms < 500) queueMicrotask(fn);
      return 1;
    },
    clearTimeout() {},
    chrome: {
      i18n: { getMessage: (k) => k },
      runtime: {
        id: "test-ext",
        sendMessage(_msg, cb) {
          queueMicrotask(() => cb({ ok: true, dataUrl: "data:image/png;base64,FULL" }));
        },
      },
    },
    PersonaExtensionTheme: { apply() {} },
    PersonaDestinationPicker: { css: "" },
    PersonaDrafts: {
      hideForCapture: () => () => {},
      destinationControl: () => ({ section: makeNode("div"), setDisabled() {}, dispose() {} }),
      sender: () => ({ locked: () => false, send: async () => ({ ok: true }) }),
      destination: () => null,
    },
  });
  world.globalThis = world;
  world.window = world;

  for (const script of ["lib/compatibility.js", "lib/annotation-logic.js", "annotation-mode.js"]) {
    vm.runInContext(read(script), world, { filename: script });
  }

  assert.equal(world.__personaStartAnnotation(), true);
  listeners.get("mouseup")({
    button: 0,
    clientX: 100,
    clientY: 100,
    shiftKey: false,
    composedPath: () => [],
    preventDefault() {},
    stopPropagation() {},
  });
  // Flush microtasks for capture delay, screenshot callback, FakeImage onload, and crop.
  for (let i = 0; i < 10; i++) await new Promise((r) => setImmediate(r));
  world.__personaStopAnnotation();
  return draws;
}

test("cropScreenshot clips negative top/left off-screen bounds to the visible element portion", async () => {
  // Element spans x=[-100..200], y=[-400..200] in a 1000x800 viewport at dpr=2 (image 2000x1600).
  // Visible intersection is x=[0..200], y=[0..200] -> device pixels (0, 0, 400, 400).
  const draws = await runCropScenario({ rect: { x: -100, y: -400, width: 300, height: 600 } });
  assert.equal(draws.length, 1);
  assert.deepEqual(
    { sx: draws[0].sx, sy: draws[0].sy, sw: draws[0].sw, sh: draws[0].sh, canvasW: draws[0].canvasW, canvasH: draws[0].canvasH },
    { sx: 0, sy: 0, sw: 400, sh: 400, canvasW: 400, canvasH: 400 },
  );
});

test("cropScreenshot omits the screenshot when an annotated element lies completely off-screen", async () => {
  const above = await runCropScenario({ rect: { x: 50, y: -500, width: 200, height: 100 } });
  const below = await runCropScenario({ rect: { x: 50, y: 900, width: 200, height: 100 } });
  const left = await runCropScenario({ rect: { x: -300, y: 50, width: 100, height: 100 } });
  const right = await runCropScenario({ rect: { x: 1100, y: 50, width: 100, height: 100 } });
  assert.deepEqual(above, [], "element completely above viewport must not crop top of page");
  assert.deepEqual(below, [], "element completely below viewport must not draw zero-height canvas");
  assert.deepEqual(left, [], "element completely left of viewport must not crop left edge of page");
  assert.deepEqual(right, [], "element completely right of viewport must not draw zero-width canvas");
});

function createAnnotationHarness({ viewport = { width: 1000, height: 800, dpr: 1 }, elementAtPoint, composerHeight } = {}) {
  const docListeners = new Map();
  const winListeners = new Map();
  let appliedCss = "";
  let captureCalls = 0;
  const draftAdds = [];

  function makeRichNode(tag) {
    const children = [];
    const classes = new Set();
    const nodeListeners = new Map();
    const node = {
      tagName: tag.toUpperCase(),
      isConnected: true,
      className: "",
      textContent: "",
      value: "",
      hidden: false,
      disabled: false,
      style: {
        setProperty() {},
        removeProperty() {},
      },
      classList: {
        add(...names) { for (const n of names) classes.add(n); },
        remove(...names) { for (const n of names) classes.delete(n); },
        contains(n) { return classes.has(n); },
        toggle(n, force) {
          const on = force === undefined ? !classes.has(n) : Boolean(force);
          if (on) classes.add(n); else classes.delete(n);
          return on;
        },
      },
      setAttribute() {},
      addEventListener(type, fn) { nodeListeners.set(type, fn); },
      dispatch(type, ev = {}) { nodeListeners.get(type)?.(ev); },
      contains(target) { return target === node || children.some((c) => c.contains?.(target)); },
      remove() {
        this.isConnected = false;
        if (this.parentNode) {
          const i = this.parentNode._children.indexOf(this);
          if (i >= 0) this.parentNode._children.splice(i, 1);
        }
      },
      _children: children,
      append(...items) {
        for (const item of items) {
          item.parentNode = node;
          children.push(item);
        }
      },
      appendChild(item) {
        item.parentNode = node;
        children.push(item);
        return item;
      },
      insertBefore(item) {
        item.parentNode = node;
        children.unshift(item);
        return item;
      },
      focus() {},
      matches() { return false; },
      querySelector(sel) {
        const matchNode = (n) => {
          if (sel === "img") return n.tagName === "IMG";
          if (sel.startsWith(".")) {
            const cls = sel.slice(1).split(".").pop().split(" ").pop();
            return n.className.split(/\s+/).includes(cls) || n.classList.contains(cls);
          }
          return n.tagName.toLowerCase() === sel.toLowerCase();
        };
        const walk = (list) => {
          for (const c of list) {
            if (matchNode(c)) return c;
            const nested = walk(c._children || []);
            if (nested) return nested;
          }
          return null;
        };
        const found = walk(children);
        if (found) return found;
        if (node._innerParts?.has(sel)) return node._innerParts.get(sel);
        return null;
      },
      querySelectorAll(sel) {
        const out = [];
        const cls = sel.startsWith(".") ? sel.slice(1) : "";
        const walk = (list) => {
          for (const c of list) {
            if (cls && (c.className.split(/\s+/).includes(cls) || c.classList.contains(cls))) out.push(c);
            walk(c._children || []);
          }
        };
        walk(children);
        return out;
      },
      attachShadow() {
        node.shadowRoot = makeRichNode("shadow");
        return node.shadowRoot;
      },
    };
    Object.defineProperty(node, "innerHTML", {
      set() {
        // Populate the standard composer sub-elements when annotation-mode builds `.composer`.
        node._innerParts = new Map([
          ["h4", makeRichNode("h4")],
          [".meta", makeRichNode("div")],
          ["textarea", makeRichNode("textarea")],
          [".destination", makeRichNode("div")],
          [".err", makeRichNode("div")],
          [".cancel", makeRichNode("button")],
          [".draft", makeRichNode("button")],
          [".send", makeRichNode("button")],
        ]);
      },
      get() { return ""; },
    });
    Object.defineProperty(node, "offsetWidth", {
      get() { return node.className === "composer" ? Math.min(360, viewport.width - 24) : 0; },
    });
    Object.defineProperty(node, "offsetHeight", {
      get() {
        if (node.className !== "composer") return 0;
        const hasImg = Boolean(node.querySelector("img"));
        return composerHeight ? composerHeight(hasImg) : (hasImg ? 420 : 240);
      },
    });
    return node;
  }

  let shadowRef = null;
  const docEl = makeRichNode("html");
  const document = {
    hidden: false,
    visibilityState: "visible",
    title: "Test Page",
    documentElement: docEl,
    elementFromPoint: (x, y) => elementAtPoint?.(x, y) ?? null,
    addEventListener(type, fn) { docListeners.set(type, fn); },
    removeEventListener(type, fn) { if (docListeners.get(type) === fn) docListeners.delete(type); },
    createElement(tag) {
      if (tag === "canvas") {
        const canvas = {
          width: 0,
          height: 0,
          getContext: () => ({ drawImage() {} }),
          toDataURL: () => "data:image/jpeg;base64,AAAA",
        };
        return canvas;
      }
      return makeRichNode(tag);
    },
  };

  class FakeImage {
    set src(value) {
      this._src = value;
      this.width = viewport.width * viewport.dpr;
      this.height = viewport.height * viewport.dpr;
      queueMicrotask(() => this.onload?.());
    }
  }

  const world = vm.createContext({
    document,
    Image: FakeImage,
    URL,
    DOMRect: class { constructor(x, y, width, height) { Object.assign(this, { x, y, width, height }); } },
    location: { href: "https://example.com/page" },
    innerWidth: viewport.width,
    innerHeight: viewport.height,
    scrollX: 0,
    scrollY: 0,
    devicePixelRatio: viewport.dpr,
    scrollTo() {},
    addEventListener(type, fn) { winListeners.set(type, fn); },
    removeEventListener(type, fn) { if (winListeners.get(type) === fn) winListeners.delete(type); },
    setTimeout: (fn, ms = 0) => {
      if (ms < 500) queueMicrotask(fn);
      return 1;
    },
    clearTimeout() {},
    chrome: {
      i18n: { getMessage: (k) => k },
      runtime: {
        id: "test-ext",
        sendMessage(msg, cb) {
          if (msg?.type === "persona.captureScreenshot") captureCalls += 1;
          queueMicrotask(() => cb({ ok: true, dataUrl: "data:image/png;base64,FULL" }));
        },
      },
    },
    PersonaExtensionTheme: {
      apply(shadow, css) {
        shadowRef = shadow;
        appliedCss = css;
      },
    },
    PersonaDestinationPicker: { css: "" },
    PersonaDrafts: {
      hideForCapture: () => () => {},
      destinationControl: () => ({ section: makeRichNode("div"), setDisabled() {}, dispose() {} }),
      sender: () => ({ locked: () => false, send: async () => ({ ok: true }) }),
      destination: () => null,
      add(data, anchor) {
        draftAdds.push({ data, anchor });
        return null;
      },
    },
  });
  world.globalThis = world;
  world.window = world;

  for (const script of ["lib/compatibility.js", "lib/annotation-logic.js", "annotation-mode.js"]) {
    vm.runInContext(read(script), world, { filename: script });
  }

  return {
    world,
    document,
    docListeners,
    winListeners,
    draftAdds,
    get shadow() { return shadowRef; },
    get css() { return appliedCss; },
    get captureCalls() { return captureCalls; },
    flush: async () => { for (let i = 0; i < 10; i++) await new Promise((r) => setImmediate(r)); },
  };
}

test("annotation composer fits short viewports and repositions after async screenshot attaches", async () => {
  const el = {
    nodeType: 1,
    tagName: "SECTION",
    id: "card",
    isConnected: true,
    classList: [],
    getAttribute: () => null,
    innerText: "Short viewport target",
    getBoundingClientRect: () => ({ x: 80, y: 180, width: 200, height: 60 }),
  };

  // 1) Very short viewport (height=300): composer must not pin at top=70 and CSS must constrain max-height.
  const shortRun = createAnnotationHarness({
    viewport: { width: 1000, height: 300, dpr: 1 },
    elementAtPoint: () => el,
    composerHeight: () => 276,
  });
  assert.equal(shortRun.world.__personaStartAnnotation(), true);
  assert.match(shortRun.css, /\.composer\{[^}]*max-height:\s*calc\(100vh - 24px\)/);
  assert.match(shortRun.css, /\.composer\{[^}]*overflow-y:\s*auto/);
  shortRun.docListeners.get("mouseup")({
    button: 0, clientX: 100, clientY: 200, shiftKey: false,
    composedPath: () => [], preventDefault() {}, stopPropagation() {},
  });
  const shortComposer = shortRun.shadow.querySelector(".composer");
  assert.ok(shortComposer, "composer should mount");
  assert.equal(Number.parseFloat(shortComposer.style.top), 12, "short viewport must drop top to 12px margin");
  await shortRun.flush();
  shortRun.world.__personaStopAnnotation();

  // 2) Medium viewport (height=520): target at y=180..240; composer starts at 240px tall (top=252),
  // then grows to 420px tall once screenshot attaches and must reposition so bottom stays <= 508.
  const growRun = createAnnotationHarness({
    viewport: { width: 1000, height: 520, dpr: 1 },
    elementAtPoint: () => el,
    composerHeight: (hasImg) => (hasImg ? 420 : 240),
  });
  assert.equal(growRun.world.__personaStartAnnotation(), true);
  growRun.docListeners.get("mouseup")({
    button: 0, clientX: 100, clientY: 200, shiftKey: false,
    composedPath: () => [], preventDefault() {}, stopPropagation() {},
  });
  const growComposer = growRun.shadow.querySelector(".composer");
  assert.equal(Number.parseFloat(growComposer.style.top), 252);
  await growRun.flush();
  assert.ok(growComposer.querySelector("img"), "cropped screenshot image should attach");
  const topAfterImg = Number.parseFloat(growComposer.style.top);
  assert.ok(topAfterImg + 420 <= 520 - 12, `composer should move up after image attaches (got top=${topAfterImg})`);
  growRun.world.__personaStopAnnotation();
});

test("multi-selecting collapsed 0x0 elements does not crash captureAndCompose when unionRect is null", async () => {
  const zeroA = {
    nodeType: 1, tagName: "SPAN", id: "a", isConnected: true, classList: [],
    getAttribute: () => null, innerText: "Hidden A",
    getBoundingClientRect: () => ({ x: 0, y: 0, width: 0, height: 0 }),
    scrollIntoView() {},
  };
  const zeroB = {
    nodeType: 1, tagName: "SPAN", id: "b", isConnected: true, classList: [],
    getAttribute: () => null, innerText: "Hidden B",
    getBoundingClientRect: () => ({ x: 0, y: 0, width: 0, height: 0 }),
    scrollIntoView() {},
  };
  let nextEl = zeroA;
  const run = createAnnotationHarness({
    viewport: { width: 1000, height: 700, dpr: 1 },
    elementAtPoint: () => nextEl,
  });
  assert.equal(run.world.__personaStartAnnotation(), true);

  // Shift+click both collapsed elements, then press Enter to commit the multi-selection.
  run.docListeners.get("mouseup")({
    button: 0, clientX: 10, clientY: 10, shiftKey: true,
    composedPath: () => [], preventDefault() {}, stopPropagation() {},
  });
  nextEl = zeroB;
  run.docListeners.get("mouseup")({
    button: 0, clientX: 20, clientY: 20, shiftKey: true,
    composedPath: () => [], preventDefault() {}, stopPropagation() {},
  });
  assert.doesNotThrow(() => {
    run.docListeners.get("keydown")({
      key: "Enter", code: "Enter", target: null,
      composedPath: () => [], preventDefault() {}, stopPropagation() {},
    });
  });
  await run.flush();
  const composer = run.shadow.querySelector(".composer");
  assert.ok(composer, "composer should open even when unionRect is null");
  assert.match(composer.querySelector(".meta").textContent, /2 elements/);
  assert.equal(run.captureCalls, 0, "collapsed elements must skip screenshot capture");

  // Adding the collapsed multi-selection to drafts must produce a non-crashing anchor.
  composer.querySelector(".draft").dispatch("click", { isTrusted: true });
  assert.equal(run.draftAdds.length, 1);
  assert.equal(run.draftAdds[0].anchor.rect(), null);
  assert.doesNotThrow(() => run.draftAdds[0].anchor.visit());
});

test("Space passthrough resets on window blur and document visibilitychange and cleans up listeners", async () => {
  const el = {
    nodeType: 1, tagName: "BUTTON", id: "cta", isConnected: true, classList: [],
    getAttribute: () => null, innerText: "Click",
    getBoundingClientRect: () => ({ x: 50, y: 80, width: 100, height: 32 }),
  };
  const run = createAnnotationHarness({
    viewport: { width: 1000, height: 700, dpr: 1 },
    elementAtPoint: () => el,
  });
  assert.equal(run.world.__personaStartAnnotation(), true);
  const veil = run.shadow.querySelector(".veil");
  const holdSpace = () => run.docListeners.get("keydown")({
    code: "Space", key: " ", target: null,
    composedPath: () => [], preventDefault() {}, stopPropagation() {},
  });
  const clickPage = () => run.docListeners.get("mouseup")({
    button: 0, clientX: 60, clientY: 90, shiftKey: false,
    composedPath: () => [], preventDefault() {}, stopPropagation() {},
  });

  // 1) Window blur while Space is held must exit passthrough so picking works on return.
  holdSpace();
  assert.equal(veil.classList.contains("passthrough"), true);
  clickPage();
  assert.equal(run.shadow.querySelector(".composer"), null, "clicks pass through while Space is held");

  assert.ok(run.winListeners.has("blur"), "startAnnotation should subscribe to window blur");
  run.winListeners.get("blur")();
  assert.equal(veil.classList.contains("passthrough"), false, "window blur must clear passthrough");
  clickPage();
  assert.ok(run.shadow.querySelector(".composer"), "picking must work after window blur clears Space");
  run.shadow.querySelector(".composer").remove();

  // 2) Tab hide (visibilitychange) while Space is held must also clear passthrough.
  holdSpace();
  assert.equal(veil.classList.contains("passthrough"), true);
  assert.ok(run.docListeners.has("visibilitychange"), "startAnnotation should subscribe to visibilitychange");
  run.document.hidden = true;
  run.document.visibilityState = "hidden";
  run.docListeners.get("visibilitychange")();
  run.document.hidden = false;
  run.document.visibilityState = "visible";
  assert.equal(veil.classList.contains("passthrough"), false, "visibilitychange must clear passthrough");
  clickPage();
  assert.ok(run.shadow.querySelector(".composer"), "picking must work after visibilitychange clears Space");

  // 3) Stopping annotation must remove both listeners.
  run.world.__personaStopAnnotation();
  assert.equal(run.winListeners.has("blur"), false, "stopAnnotation must remove blur listener");
  assert.equal(run.docListeners.has("visibilitychange"), false, "stopAnnotation must remove visibilitychange listener");
});
