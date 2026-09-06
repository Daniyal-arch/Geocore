import "./style.css";

import {
  listFeeds,
  getAllPoints,
  getAllTrails,
  TRAIL_SOURCES,
  ROUTE_SOURCES,
  getAllRoutes,
  type Point,
  type Trail,
  type Route,
  type FeedStatus,
} from "./api";
import { SYMBOLS, DEFAULT_SYMBOL, symbolFor } from "./symbols";
import { billboardFor, blankIcons, ICON_NAMES } from "./billboards";
import { createScene, ALT_EXAGGERATION, type Picked } from "./scene";

const REFRESH_MS = 10_000;

const state = {
  data: new Map<string, Point[]>(),
  trails: new Map<string, Trail[]>(),
  routes: new Map<string, Route[]>(),
  visible: new Set<string>(),
  sources: [] as string[],
  /** True scale by default — Cesium's perspective camera shows real altitude. */
  exaggerate: false,
  spinning: true,
  /**
   * Declutter by zoom, on by default.
   *
   * 954 markers on a whole-globe view is a texture, not a map: the three
   * cyclones you would act on vanish under 200 routine M2.5 quakes. Off, this
   * draws everything at every distance — useful for judging density, unusable
   * for reading.
   */
  declutter: true,
  /** Latest per-feed status from /feeds, for counts and error badges. */
  feeds: new Map<string, FeedStatus>(),
};

/** Sources we have listed at least once — so a user's "off" is not undone. */
const seen = new Set<string>();

/**
 * When each source's points were last pulled.
 *
 * WHY NOT JUST REFETCH EVERYTHING EVERY TICK
 * That is what this did, and it does not survive the data growing. The volcano
 * catalogue refreshes upstream once a DAY and the cable landing points once a
 * day; re-downloading 3,000 unchanging points every ten seconds is pure waste,
 * and it gets worse with every static layer added.
 *
 * The server now advertises each feed's real cadence, so the client can respect
 * it instead of guessing. Aircraft still come every tick; a catalogue comes when
 * it actually changes.
 */
const lastPulled = new Map<string, number>();

function dueSources(): string[] {
  const now = Date.now();
  return state.sources.filter((src) => {
    // Never seen it: always pull, whatever the cadence.
    if (!state.data.has(src)) return true;
    const secs = state.feeds.get(src)?.interval_seconds ?? 0;
    // Floor at the refresh tick — a feed faster than our own loop is simply
    // pulled every loop.
    const every = Math.max(REFRESH_MS, secs * 1000);
    return now - (lastPulled.get(src) ?? 0) >= every;
  });
}

const scene = createScene(document.getElementById("globe-root")!);

function render() {
  scene.sync(
    state.data,
    state.trails,
    state.visible,
    state.exaggerate,
    !state.declutter,
  );
  renderLegend();
  renderStats();
}

// ------------------------------------------------------------------- panels
const legendEl = document.getElementById("legend")!;
const statsEl = document.getElementById("stats")!;
const statusEl = document.getElementById("status")!;
const tip = document.getElementById("tooltip")!;
const spinBtn = document.getElementById("spin") as HTMLButtonElement;
const altBtn = document.getElementById("alt") as HTMLButtonElement;
const denseBtn = document.getElementById("dense") as HTMLButtonElement;
const baseBtn = document.getElementById("base") as HTMLButtonElement;

function stopSpin() {
  if (!state.spinning) return;
  state.spinning = false;
  scene.setSpinning(false);
  spinBtn.setAttribute("aria-pressed", "false");
  spinBtn.classList.add("off");
}

// Any camera input takes over from the idle spin — fighting the user's drag is
// the fastest way to make a globe feel broken.
scene.onInteract(stopSpin);

spinBtn.onclick = () => {
  state.spinning = !state.spinning;
  scene.setSpinning(state.spinning);
  spinBtn.setAttribute("aria-pressed", String(state.spinning));
  spinBtn.classList.toggle("off", !state.spinning);
};

altBtn.onclick = () => {
  state.exaggerate = !state.exaggerate;
  altBtn.setAttribute("aria-pressed", String(state.exaggerate));
  altBtn.classList.toggle("off", !state.exaggerate);
  altBtn.textContent = state.exaggerate ? `altitude x${ALT_EXAGGERATION}` : "altitude x1";
  render();
};

/**
 * The legend shows the real icon, not a coloured dot.
 *
 * It draws from the same cache the globe does, so if a symbol is wrong or blank
 * here it is wrong or blank out there too — which turns "I cannot see anything"
 * into a diagnosable statement instead of a guess.
 */
function iconChip(source: string): HTMLCanvasElement {
  const sym = SYMBOLS[source] ?? DEFAULT_SYMBOL;
  const src = billboardFor(sym.icon, sym.color);
  const chip = document.createElement("canvas");
  chip.width = chip.height = 22;
  chip.className = "chip";
  chip.getContext("2d")!.drawImage(src, 0, 0, 22, 22);
  return chip;
}

function renderLegend() {
  legendEl.innerHTML = "";
  for (const source of state.sources) {
    const sym = SYMBOLS[source] ?? DEFAULT_SYMBOL;
    const count = state.data.get(source)?.length ?? 0;
    const nTrails = state.trails.get(source)?.length ?? 0;
    const on = state.visible.has(source);

    const row = document.createElement("button");
    row.className = `legend-row${on ? "" : " off"}`;
    row.type = "button";
    row.setAttribute("aria-pressed", String(on));
    row.appendChild(iconChip(source));

    const lbl = document.createElement("span");
    lbl.className = "lbl";
    lbl.textContent = sym.label;
    // A feed at zero needs to say WHY. Listing every feed is only an improvement
    // over hiding the empty ones if "down" is distinguishable from "quiet" —
    // there genuinely are no cyclones some weeks.
    const st = state.feeds.get(source);
    if (count === 0 && st?.error) {
      const em = document.createElement("em");
      em.className = "tr down";
      em.textContent = "upstream down";
      lbl.appendChild(em);
    } else if (nTrails) {
      const em = document.createElement("em");
      em.className = "tr";
      em.textContent = `${nTrails} tracked`;
      lbl.appendChild(em);
    }
    row.appendChild(lbl);

    const cnt = document.createElement("span");
    cnt.className = "cnt";
    cnt.textContent = count.toLocaleString();
    row.appendChild(cnt);

    row.onclick = () => {
      on ? state.visible.delete(source) : state.visible.add(source);
      render();
    };
    legendEl.appendChild(row);
  }
}

// Cycles satellite -> night lights -> dark. Which globe reads best depends on
// what you are looking at, so this is a control rather than a decision.
baseBtn.onclick = () => {
  baseBtn.textContent = scene.nextBasemap().label;
};

denseBtn.onclick = () => {
  state.declutter = !state.declutter;
  denseBtn.setAttribute("aria-pressed", String(state.declutter));
  denseBtn.classList.toggle("off", !state.declutter);
  denseBtn.textContent = state.declutter ? "declutter" : "show all";
  render();
};

function renderStats() {
  let total = 0;
  for (const s of state.visible) total += state.data.get(s)?.length ?? 0;
  // Say what is being withheld rather than quietly dropping it. "312 of 954
  // shown" is information; a silently thinned map is a lie of omission.
  const shown = scene.visibleCount();
  const drawn =
    state.declutter && shown < total
      ? `${shown.toLocaleString()} of ${total.toLocaleString()} shown`
      : `${total.toLocaleString()} points`;
  statsEl.textContent = `${drawn} · ${state.visible.size}/${state.sources.length} layers`;
}

// The count changes as you fly, not only when data arrives.
scene.onCameraChange(renderStats);

function setStatus(text: string, kind: "ok" | "warn" | "err" = "ok") {
  statusEl.textContent = text;
  statusEl.className = `status ${kind}`;
}

// A render crash used to surface as "API unreachable": sync() is called inside
// refresh()'s try block, so a Cesium throw was caught and blamed on the network.
// Reporting it as what it is saves a round of chasing the wrong thing.
scene.onError((msg) => setStatus(`render stopped: ${msg}`, "err"));

/**
 * Altitude reads as height for things in the sky and as DEPTH for things under
 * the ground. A quake 77 km down was being labelled "-77 km up", which is both
 * ugly and momentarily misleading — it is the same number that used to bury the
 * marker inside the planet.
 */
function altText(alt: number | undefined): string {
  if (alt == null || alt === 0) return "";
  const km = Math.round(Math.abs(alt) / 1000).toLocaleString();
  return alt < 0 ? ` · ${km} km deep` : ` · ${km} km up`;
}

/** Escape anything that reaches innerHTML — feed labels are upstream text. */
function esc(v: unknown): string {
  return String(v).replace(/[&<>"]/g, (c) =>
    c === "&" ? "&amp;" : c === "<" ? "&lt;" : c === ">" ? "&gt;" : "&quot;",
  );
}

function propRows(props: Record<string, unknown> | undefined, limit: number): string {
  return Object.entries(props ?? {})
    .filter(([k, v]) => v != null && v !== "" && k !== "color")
    .slice(0, limit)
    .map(
      ([k, v]) =>
        `<div class="trow"><span>${esc(k.replace(/_/g, " "))}</span><b>${
          typeof v === "number" ? esc(Number(v).toLocaleString()) : esc(String(v).slice(0, 44))
        }</b></div>`,
    )
    .join("");
}

/**
 * Renders whatever was picked — a marker or a cable.
 *
 * `limit` is the only difference between hover and click: a hover is a glance
 * and should stay small, a click is a question and gets the full record.
 */
function describe(hit: Picked, limit: number): string {
  if (hit.route) {
    const r = hit.route;
    const segs = r.segments.length;
    return `
      <div class="ttitle">${esc(r.label || r.id)}</div>
      <div class="tkind">Submarine cable</div>
      <div class="tcoord">${segs} segment${segs === 1 ? "" : "s"}</div>
      ${propRows(r.props, limit)}`;
  }
  const p = hit.point;
  if (!p) return "";
  const sym = symbolFor(hit.source, p);
  return `
    <div class="ttitle">${esc(p.label || p.id)}</div>
    <div class="tkind">${esc(sym.label)}</div>
    <div class="tcoord">${p.lat.toFixed(2)}, ${p.lon.toFixed(2)}${altText(p.alt)}</div>
    ${propRows(p.props, limit)}`;
}

function placeTip(x: number, y: number) {
  tip.style.display = "block";
  tip.style.left = `${Math.min(x + 16, window.innerWidth - 320)}px`;
  tip.style.top = `${Math.min(y + 16, window.innerHeight - 260)}px`;
}

/**
 * A clicked selection PINS the panel; hover only fills it while nothing is
 * pinned. Without that, moving the mouse away to read the panel would replace
 * the thing you just clicked on — which is how a hover tooltip fails the moment
 * it carries enough detail to be worth reading.
 */
let pinned: Picked | null = null;

scene.onSelect((hit, x, y) => {
  pinned = hit;
  if (!hit) {
    tip.classList.remove("pinned");
    tip.style.display = "none";
    return;
  }
  tip.innerHTML = describe(hit, 12);
  tip.classList.add("pinned");
  placeTip(x, y);
});

scene.onHover((hit: Picked | null, x: number, y: number) => {
  if (pinned) return;
  if (!hit) {
    tip.style.display = "none";
    return;
  }
  tip.innerHTML = describe(hit, 6);
  placeTip(x, y);
});

// -------------------------------------------------------------- data loading
async function refresh() {
  try {
    /**
     * THE FEED LIST IS RE-READ EVERY CYCLE, NOT ONCE AT STARTUP.
     *
     * It used to be captured on the first load and never revisited, filtered to
     * feeds that already had points. Several upstreams (EONET, GDACS, the launch
     * library, NHC) take 30-90 s on a cold first poll, so whichever ones had not
     * answered yet were dropped permanently and the legend showed five layers
     * out of eight — with no hint that three were missing rather than empty.
     *
     * Every known feed is listed now, whether or not it currently has data. A
     * feed at zero is information: it means down or still warming up, and the
     * legend says which.
     */
    const feeds = await listFeeds();
    state.feeds = new Map(feeds.feeds.map((f: FeedStatus) => [f.source, f]));

    // Fixed display order, taken from the symbol table rather than from the
    // current counts. Sorting by count re-orders the panel under the cursor
    // every time a number changes, which makes it unusable as a set of buttons.
    const known = Object.keys(SYMBOLS);
    const live = feeds.feeds.map((f) => f.source);
    state.sources = [
      ...known.filter((k) => live.includes(k)),
      ...live.filter((l) => !known.includes(l)),
    ];
    // A feed appearing for the first time starts visible; one the user switched
    // off stays off.
    for (const src of state.sources) {
      if (!seen.has(src)) {
        seen.add(src);
        state.visible.add(src);
      }
    }

    const down = feeds.feeds.filter((f) => f.error && f.count === 0).length;
    const stale = feeds.feeds.filter((f) => f.error && f.count > 0).length;
    if (down) setStatus(`${feeds.feeds.length - down} live · ${down} down`, "err");
    else if (stale) setStatus(`${feeds.feeds.length - stale} live · ${stale} stale`, "warn");

    const wanted = state.sources.filter((s) => TRAIL_SOURCES.includes(s));
    const due = dueSources();

    // Routes are fetched once. They belong to 24-hour catalogue layers and are
    // by far the heaviest single payload here — 728 cables, 14,205 vertices.
    const routeWanted = state.sources.filter(
      (s) => ROUTE_SOURCES.includes(s) && !state.routes.has(s),
    );
    if (routeWanted.length) {
      const r = await getAllRoutes(routeWanted);
      for (const [src, list] of r) state.routes.set(src, list);
      // Geometry is built once here, not on the refresh loop.
      scene.setRoutes(r);
    }
    const [pts, trails] = await Promise.all([
      getAllPoints(due),
      getAllTrails(wanted),
    ]);
    // MERGE, do not replace: only the due sources were fetched, and dropping
    // the rest would blank every slow layer between its refreshes.
    const now = Date.now();
    for (const [src, points] of pts) {
      state.data.set(src, points);
      lastPulled.set(src, now);
    }
    state.trails = trails;

    if (!state.sources.length) setStatus("no feeds — is the Go server running?", "err");
    else setStatus(`updated ${new Date().toLocaleTimeString()}`, "ok");
  } catch (err) {
    console.error(err);
    setStatus("API unreachable — start the Go server on :8080", "err");
    return;
  }

  // RENDERING IS DELIBERATELY OUTSIDE THAT try/catch.
  // It used to be inside, so when Cesium threw during sync() the handler blamed
  // the network — the screen showed 947 points, 8/8 layers and "API unreachable"
  // at the same time. A renderer bug and a dead backend need different fixes and
  // must not share a message.
  try {
    render();
  } catch (err) {
    console.error("[render]", err);
    setStatus(`render failed: ${String((err as Error)?.message).slice(0, 80)}`, "err");
  }
}


(async () => {
  // Rasterise every icon before the first frame. This is not a warm-up
  // optimisation — it is the check. Each icon reports whether it produced any
  // visible pixels, so a broken symbol is named in the status bar within a
  // second of load instead of showing up as an empty globe.
  for (const name of ICON_NAMES) billboardFor(name, [220, 230, 240]);
  const bad = blankIcons();
  if (bad.length) setStatus(`blank icons: ${bad.join(", ")}`, "err");

  await refresh();
  setInterval(() => refresh(), REFRESH_MS);
})();
