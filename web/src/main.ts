import "./style.css";
import "./workspace.css";
import { createWorkspace, PRESETS, type Preset } from "./workspace";
import { createProfile } from "./profile";
import { safeURL, ageLabel, icon } from "./ui";
import { observeMapViewport } from "./viewport";

import {
  listFeeds,
  listOverlays,
  getAllPoints,
  getAllTrails,
  TRAIL_SOURCES,
  ROUTE_SOURCES,
  getAllRoutes,
  getBbox,
  getElements,
  searchPlaces,
  listCountries,
  GRAPH_SOURCES,
  getAllBoundaries,
  type Country,
  type CountryBoundary,
  type Place,
  type Point,
  type Trail,
  type Route,
  type Overlay,
  type FeedStatus,
  subscribeChanges,
  type StoreChange,
} from "./api";
import {
  SYMBOLS,
  DEFAULT_SYMBOL,
  GROUPS,
  isGaugeSource,
  expectsNoPoints,
  symbolFor,
  setLayerStyle,
  getLayerStyle,
  styleableProps,
  categoriesOf,
  CATEGORY_PALETTE,
  setLayerPeriod,
  getLayerPeriod,
  seriesOf,
  periodsOf,
} from "./symbols";
import { billboardFor, blankIcons, hasIcon, ICON_NAMES } from "./billboards";
import { createScene, RELATIONSHIP_SOURCES, RELATION_KIND, type Picked, type MapMode } from "./scene";
import { buildCountryIndex, countryAt } from "./geo";
import type { OrbitElement } from "./orbits";
import type { Gauge } from "./api";

const REFRESH_MS = 10_000;

const state = {
  data: new Map<string, Point[]>(),
  trails: new Map<string, Trail[]>(),
  routes: new Map<string, Route[]>(),
  visible: new Set<string>(),
  sources: [] as string[],
  /**
   * The spread view by default. Cesium's perspective camera shows true
   * altitude, but at globe range the LEO shell then sits a few pixels off the
   * limb and the layer looks painted on. This is a satellite setting and it
   * lives in the satellite panel; see the altitude row in renderLegend.
   */
  exaggerate: true,
  spinning: false,
  /** Per-source updated_at, so unchanged layers are never rebuilt. */
  stamps: new Map<string, string>(),
  overlays: [] as Overlay[],
  overlaysOn: new Set<string>(),
  /** The one layer currently drawn in full detail, if any. */
  detail: null as string | null,
  /** Which layer's options panel is open. */
  expanded: null as string | null,
  /** Category headings the viewer has folded. Remembered per browser. */
  collapsed: loadCollapsed(),
  /** Bumped per source when its styling changes, to force a rebuild. */
  styleRev: new Map<string, number>(),
  /** Orbital elements, refreshed on the feed's own long interval. */
  orbits: [] as OrbitElement[],
  /** Gauge layers' values, by source, refreshed on each feed's interval. */
  gauges: new Map<string, Gauge[]>(),
  gaugesAt: new Map<string, number>(),
  orbitsAt: 0,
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

/**
 * PUSH, WHEN THE SERVER CAN.
 *
 * With the /events stream open, the server says which sources changed, so a
 * source is pulled because it MOVED, not because its interval elapsed. The
 * interval logic below stays as the fallback for when the stream is down.
 * A slow safety pull still runs, so a missed event can never pin a layer.
 */
let pushLive = false;
/** Sources the stream reported as changed and not yet pulled. */
const changed = new Set<string>();
/** The last version of each source's points this client has pulled. */
const pulledVersion = new Map<string, number>();
/** The newest version the stream announced for each source's points. */
const announcedVersion = new Map<string, number>();
const PUSH_SAFETY_MS = 10 * 60 * 1000;
let pushTimer: number | undefined;

function scheduleRefresh(): void {
  // Coalesce bursts: several pollers often finish within the same second.
  if (pushTimer !== undefined) return;
  pushTimer = window.setTimeout(() => {
    pushTimer = undefined;
    void refresh();
  }, 400);
}

function noteChange(c: StoreChange): void {
  if (c.kind === "elements") {
    // Gauges and orbits have their own loaders; clearing their stamps makes
    // the next cycle fetch them.
    if (c.source === "satellites") state.orbitsAt = 0;
    else state.gaugesAt.delete(c.source);
    return;
  }
  if (c.kind === "points") announcedVersion.set(c.source, c.version);
  // Routes ride on the points cadence (see routeWanted), so a routes change
  // marks the source changed too.
  if (pulledVersion.get(c.source) !== c.version || c.kind === "routes") changed.add(c.source);
}

function startPush(): void {
  subscribeChanges({
    onSync: (list) => {
      for (const c of list) noteChange(c);
      scheduleRefresh();
    },
    onChange: (c) => {
      noteChange(c);
      if (state.visible.has(c.source) || c.kind === "elements") scheduleRefresh();
    },
    onStatus: (open) => {
      pushLive = open;
    },
  });
}

function dueSources(): string[] {
  const now = Date.now();
  return state.sources.filter((src) => {
    // SATELLITES ARE NEVER PULLED AS POSITIONS. They arrive as orbits and are
    // propagated in the browser; asking for positions too would download 3.2 MB
    // every ten seconds to draw a layer that is already on screen and moving.
    if (src === "satellites") return false;
    // Gauge layers have no points; their values come as elements, below.
    if (isGaugeSource(src)) return false;
    // Never seen it: always pull, whatever the cadence.
    if (!state.data.has(src)) return true;
    /**
     * WE HAVE NOTHING AND THE SERVER HAS SOMETHING: pull, whatever the cadence.
     *
     * A feed that was empty or broken when the page loaded got an empty array
     * cached here, and the cadence then held that emptiness for the feed's
     * whole interval — an HOUR for fires, a DAY for the volcano catalogue.
     * The layer read 0 in the panel while the server had 23,823 points, and
     * nothing would have corrected it until the interval elapsed.
     */
    const have = state.data.get(src)?.length ?? 0;
    if (have === 0 && (state.feeds.get(src)?.count ?? 0) > 0) return true;
    if (pushLive) {
      return changed.has(src) || now - (lastPulled.get(src) ?? 0) >= PUSH_SAFETY_MS;
    }
    const secs = state.feeds.get(src)?.interval_seconds ?? 0;
    // Floor at the refresh tick — a feed faster than our own loop is simply
    // pulled every loop.
    const every = Math.max(REFRESH_MS, secs * 1000);
    return now - (lastPulled.get(src) ?? 0) >= every;
  });
}

/**
 * Layers named by the link, held until the feed list arrives.
 *
 * DECLARED HERE, NOT BESIDE readLink. readLink is called a few lines below,
 * long before the search block further down has executed, and a `let` is in
 * its temporal dead zone until its own statement runs — so assigning this from
 * a function hoisted above it throws ReferenceError at load. The compiler does
 * not catch that across a function boundary; the blank globe does.
 */
let linkedLayers: Set<string> | null = null;
/**
 * Whatever was visible before a profile opened, so closing one restores it
 * instead of leaving every default-on layer (weather, aircraft, ships,
 * news) drawn underneath a dozen relationship arcs. A profile REPLACES the
 * view rather than adding to it -- that is the fix for "everything is on
 * and I can't tell what country I'm looking at".
 */
let preProfileVisible: Set<string> | null = null;
/** Resolves once the first /feeds load has populated state.sources — see pendingProfile. */
function whenSourcesReady(): Promise<void> {
  if (state.sources.length) return Promise.resolve();
  return new Promise((resolve) => {
    const t = window.setInterval(() => {
      if (state.sources.length) {
        window.clearInterval(t);
        resolve();
      }
    }, 100);
  });
}
/** The country profile, created once the workspace exists (it renders into the inspector). */
let profile: ReturnType<typeof createProfile> | undefined;
/** The country table, for search and for turning a clicked mark's country into a profile. */
let countries: Country[] = [];
const countryByName = new Map<string, Country>();
const countryByISO3 = new Map<string, Country>();
/** A profile requested by the link before data arrived; opened once the table loads. */
let pendingProfile: string | null = null;
let workspace: ReturnType<typeof createWorkspace> | undefined;
let mapViewport: ReturnType<typeof observeMapViewport> | undefined;

/**
 * Gates whether opening a country (search or a globe click) draws its
 * relationship arcs, or just answers "what is this country" -- the direct
 * fix for arcs appearing unasked-for on every search. Off by default; the
 * Connections button in the map toolbar flips it, and the lite card's own
 * "Show connections" button flips it on for that one profile without
 * needing the toolbar at all.
 */
let relationsOn = false;
/** Every country's outline, loaded once -- the borders basemap layer and the
 * point-in-polygon index a globe click resolves against, both built from it. */
let countryIndex: ReturnType<typeof buildCountryIndex> = [];
let activePreset: Preset | null = null;
let layerQuery = "";
let activeLayersOnly = false;

const scene = createScene(document.getElementById("globe-root")!);
scene.setSpinning(false);

/**
 * The link is read as soon as there is a camera to point, and before any data
 * arrives — restoring the VIEW must not wait on the network, or the globe
 * visibly starts somewhere else and then jumps to where it was asked for.
 */
readLink();
if (!new URLSearchParams(location.hash.slice(1)).has("v")) {
  if (scene.mapMode() === "2d") scene.resetView();
  else scene.setCameraView({ lon: 40, lat: 20, height: 16_000_000, heading: 0, pitch: -90 });
}

function render() {
  scene.setOrbits(state.orbits, state.visible.has("satellites"));
  // The stamp folds in the style revision: a layer restyled by the viewer has
  // not changed upstream, so without this the rebuild would be skipped and the
  // new colours would never appear.
  // The style revision is passed SEPARATELY rather than folded into the data
  // stamp: restyling has to rebuild every marker, whereas a plain refresh only
  // moves them, and mashing the two into one string made them indistinguishable.
  // A profile narrows the relationship layers to one country's marks and
  // arcs. The stamp carries the profile state so the scene rebuilds those
  // layers when the country or the what-if changes, not only when upstream
  // data does.
  const pf = profile?.state();
  const data = profile ? profile.filterPoints(state.data, GRAPH_SOURCES) : state.data;
  let stamps = state.stamps;
  if (pf) {
    stamps = new Map(state.stamps);
    const tag = `|pf:${pf.iso3}:${pf.exclude.join("+")}:${pf.close.join("+")}`;
    for (const src of GRAPH_SOURCES) stamps.set(src, (state.stamps.get(src) ?? "") + tag);
  }
  scene.sync(
    data,
    state.trails,
    state.visible,
    state.exaggerate,
    stamps,
    state.styleRev,
  );
  if (state.routes.size) scene.setRoutes(profile ? profile.filterRoutes(state.routes, GRAPH_SOURCES) : state.routes);
  renderLegend();
  renderStats();
  workspace?.update(state);
  writeLink();
}

// ------------------------------------------------------------------- panels
const legendEl = document.getElementById("legend")!;
const statsEl = document.getElementById("stats")!;
const statusEl = document.getElementById("status")!;
const tip = document.getElementById("tooltip")!;
const spinBtn = document.getElementById("spin") as HTMLButtonElement;
const baseBtn = document.getElementById("base") as HTMLButtonElement;

function updateMapModeControls() {
  const mode = scene.mapMode();
  document.body.dataset.mapMode = mode;
  document.getElementById("mode-3d")!.setAttribute("aria-pressed", String(mode === "3d"));
  document.getElementById("mode-2d")!.setAttribute("aria-pressed", String(mode === "2d"));
  document.getElementById("globe-root")!.setAttribute("aria-label", mode === "2d" ? "Interactive 2D map. Drag to pan and scroll to zoom." : "Interactive globe. Drag to navigate and scroll to zoom.");
}
for (const mode of ["3d", "2d"] as MapMode[]) {
  document.getElementById(`mode-${mode}`)!.onclick = () => {
    stopSpin();
    clearSelection();
    setDetail(null);
    scene.setMapMode(mode);
    updateMapModeControls();
    render();
  };
}
updateMapModeControls();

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

const bordersBtn = document.getElementById("borders") as HTMLButtonElement;
let bordersOn = false;
bordersBtn.onclick = () => {
  bordersOn = !bordersOn;
  scene.showBorders(bordersOn);
  bordersBtn.setAttribute("aria-pressed", String(bordersOn));
  bordersBtn.classList.toggle("off", !bordersOn);
};

/**
 * Whether opening a country draws its relationship arcs, everywhere a
 * country can be opened from (search AND a click on the globe). Off by
 * default -- see the `relationsOn` declaration for why.
 */
const connectionsBtn = document.getElementById("connections-toggle") as HTMLButtonElement;
const connectionsCount = connectionsBtn.querySelector<HTMLElement>(".mini-count")!;
function setRelationsOn(on: boolean) {
  relationsOn = on;
  connectionsBtn.setAttribute("aria-pressed", String(on));
  connectionsCount.textContent = on ? "on" : "off";
  connectionsCount.classList.toggle("off", !on);
}
connectionsBtn.onclick = () => setRelationsOn(!relationsOn);

/**
 * The two floating keys beside the globe: which SHAPE means what (flow/
 * bond/conflict, fixed, from index.html) and which COLOUR means what
 * (this profile's own active layers, rebuilt every time). Both shown only
 * while a full profile is actually drawing arcs -- "which line represents
 * what... on the legend side, not in the panel" is the direct reason the
 * colour key exists here instead of as a row of dots inside the panel.
 */
function updateKindLegend() {
  const kind = document.getElementById("kind-legend")!;
  const on = profile?.state()?.mode === "full";
  kind.hidden = !on;

  const src = document.getElementById("source-legend")!;
  const layers = on ? profile?.layers() : null;
  if (!layers || !layers.length) {
    src.hidden = true;
    return;
  }
  src.innerHTML = layers
    .slice(0, 12)
    .map((l) => {
      const dot = l.color ? `rgb(${l.color.join(",")})` : "currentColor";
      return `<span style="--pf:${dot}" title="${esc(l.label)}"><i></i>${esc(l.label)}</span>`;
    })
    .join("");
  src.hidden = false;
}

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

/**
 * Which headings are folded, from localStorage. A fold is a per-viewer
 * convenience; losing it on a cleared browser costs nothing.
 */
function loadCollapsed(): Set<string> {
  try {
    const raw = localStorage.getItem("geocore.collapsed");
    if (raw) return new Set(JSON.parse(raw) as string[]);
  } catch {
    /* private mode, blocked storage — start expanded */
  }
  return new Set();
}

function saveCollapsed() {
  try {
    localStorage.setItem("geocore.collapsed", JSON.stringify([...state.collapsed]));
  } catch {
    /* same */
  }
}

function renderLegend() {
  const focused = document.activeElement instanceof HTMLElement ? document.activeElement.dataset.layerFocus : undefined;
  legendEl.innerHTML = "";

  // LAYERS UNDER CATEGORY HEADINGS, in the order GROUPS declares. A heading
  // with nothing under it is not drawn, so the panel grows a section the
  // moment the first source of a new kind is registered and never before.
  for (const g of GROUPS) {
    // Gauge sources are read on the desk, not toggled here. A heading whose
    // only members are gauges — Economy, today — is not drawn at all.
    const members = state.sources.filter(
      (src) => (SYMBOLS[src] ?? DEFAULT_SYMBOL).group === g.id && !isGaugeSource(src)
        && (!activeLayersOnly || state.visible.has(src))
        && `${SYMBOLS[src]?.label ?? src} ${src} ${g.label}`.toLowerCase().includes(layerQuery),
    );
    if (!members.length) continue;

    const onCount = members.filter((src) => state.visible.has(src)).length;
    const folded = !layerQuery && state.collapsed.has(g.id);

    const head = document.createElement("div");
    head.className = `lgroup${folded ? " folded" : ""}`;

    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.className = "lgtoggle";
    toggle.setAttribute("aria-expanded", String(!folded));
    toggle.innerHTML = `<span class="lgcaret">${folded ? "▸" : "▾"}</span><span class="lgname">${esc(g.label)}</span><span class="lgcount">${onCount}/${members.length}</span>`;
    toggle.onclick = () => {
      folded ? state.collapsed.delete(g.id) : state.collapsed.add(g.id);
      saveCollapsed();
      renderLegend();
    };
    head.appendChild(toggle);

    // Whole-group switches. Turning "Hazards" on is one click, not eleven.
    const all = document.createElement("button");
    all.type = "button";
    all.className = "lgall";
    all.textContent = onCount === members.length ? "none" : "all";
    all.title = onCount === members.length ? `Hide every ${g.label} layer` : `Show every ${g.label} layer`;
    all.onclick = (e) => {
      e.stopPropagation();
      if (onCount === members.length) {
        for (const src of members) {
          state.visible.delete(src);
          if (state.detail === src) setDetail(null);
        }
      } else {
        for (const src of members) state.visible.add(src);
      }
      customView();
      render();
    };
    head.appendChild(all);
    legendEl.appendChild(head);

    if (folded) continue;
    for (const source of members) legendEl.appendChild(layerRow(source));
  }
  renderOverlays();
  if (!legendEl.childElementCount) legendEl.innerHTML = '<div class="gempty">No layers match. Try another search or show all layers.</div>';
  if (focused) [...legendEl.querySelectorAll<HTMLElement>('[data-layer-focus]')].find(el => el.dataset.layerFocus === focused)?.focus({ preventScroll: true });
  renderDesk();
}

/** One layer's row — the toggle, its count, and the disclosure for its panel. */
function layerRow(source: string): HTMLElement {
  const frag = document.createElement("div");
  frag.className = "lrowwrap";
  {
    const sym = SYMBOLS[source] ?? DEFAULT_SYMBOL;
    // Satellites are counted from their ORBITS: they never enter state.data,
    // because positions are computed in the browser rather than fetched.
    const count =
      source === "satellites"
        ? state.orbits.length
        : isGaugeSource(source)
          ? (state.gauges.get(source)?.length ?? 0)
          : (state.data.get(source)?.length ?? 0);
    const nTrails = state.trails.get(source)?.length ?? 0;
    const on = state.visible.has(source);

    const row = document.createElement("button");
    row.className = `legend-row${on ? "" : " off"}`;
    row.type = "button";
    row.dataset.layerFocus = source;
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
      em.title = st.error;
      lbl.appendChild(em);
    } else if (count === 0 && st && (st.empty_polls ?? 0) >= 3 && !expectsNoPoints(source)) {
      /**
       * THE FAILURE THAT HIDES. A source answering 200 with nothing looks
       * exactly like a quiet week, and nothing in the UI could tell them
       * apart — FIRMS served an empty CSV for days and the only symptom was
       * a globe that looked wrong.
       *
       * Three empty polls in a row is not proof of a fault; some feeds are
       * genuinely quiet. So it is reported, not judged: how long it has been
       * silent, and when it last had data.
       */
      const em = document.createElement("em");
      em.className = "tr quiet";
      em.textContent = st.last_data ? `quiet ${ageOf(st.last_data)}` : "never any data";
      em.title = st.last_data
        ? `${st.empty_polls} polls in a row returned nothing. Last data ${new Date(st.last_data).toLocaleString()}.`
        : `${st.empty_polls} polls in a row returned nothing, and this feed has never returned any.`;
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
      customView();
      // Turning a layer off also drops it out of detail — a detail view of a
      // hidden layer is a contradiction the user cannot see or undo.
      if (!state.visible.has(source) && state.detail === source) setDetail(null);
      render();
    };

    // A disclosure, not a mystery glyph. The previous control was a bare ◎
    // that gave no clue what it did or that colours were configurable at all.
    const more = document.createElement("button");
    more.type = "button";
    more.dataset.layerFocus = `${source}-options`;
    more.setAttribute("aria-label", `${sym.label} layer options`);
    more.setAttribute("aria-expanded", String(state.expanded === source));
    more.className = `more${state.expanded === source ? " open" : ""}`;
    more.textContent = state.expanded === source ? "▾" : "▸";
    more.title = "Layer options: colour by, key, load all in view";
    more.onclick = (e) => {
      e.stopPropagation();
      state.expanded = state.expanded === source ? null : source;
      renderLegend();
    };
    const controls = document.createElement("div");
    controls.className = "layer-row-controls";
    controls.append(row, more);
    frag.appendChild(controls);
    if (state.expanded === source) frag.appendChild(layerPanel(source));
  }
  return frag;
}

/* ---------------------------------------------------------------- desk */

/**
 * THE DESK. Headlines, the markets, the odds: read beside the map, never drawn
 * on it. They were rows in the layer panel first, and that was wrong — the
 * panel is "what is on the globe", and a stock index is not on the globe.
 *
 * One tab per gauge source the server publishes, so a new strip appears as a
 * tab with no client change. The open tab and the panel's open/closed state
 * are remembered per browser.
 */
const deskEl = document.getElementById("desk")!;
const deskTabsEl = document.getElementById("desktabs")!;
const deskBodyEl = document.getElementById("deskbody")!;
const deskBtn = document.getElementById("deskbtn") as HTMLButtonElement;

function deskPref(): { open: boolean; tab: string } {
  try {
    const raw = localStorage.getItem("geocore.desk");
    if (raw) {
      const value = JSON.parse(raw);
      if (value && typeof value.open === "boolean" && typeof value.tab === "string") return value;
    }
  } catch {
    /* start with defaults */
  }
  return { open: false, tab: "" };
}
const desk = deskPref();
// Keep reporting alongside the desktop map; compact screens open it on demand.
desk.open = window.innerWidth > 760;

function saveDesk() {
  try {
    localStorage.setItem("geocore.desk", JSON.stringify(desk));
  } catch {
    /* fine */
  }
}

function renderDesk() {
  const tabs = state.sources.filter(isGaugeSource);
  const inspecting = !document.getElementById("inspector")!.hidden;
  deskEl.hidden = !desk.open || inspecting;
  deskBtn.hidden = desk.open || inspecting;
  deskBtn.setAttribute("aria-expanded", String(!deskEl.hidden));
  document.body.classList.toggle("feeds-open", !deskEl.hidden);
  if (deskEl.hidden) return;

  if (!tabs.includes(desk.tab)) desk.tab = tabs.includes("headlines") ? "headlines" : tabs[0] ?? "";
  const scroll = deskBodyEl.scrollTop;
  const focus = document.activeElement instanceof HTMLElement ? document.activeElement.dataset.feed : undefined;
  if (!tabs.length) {
    deskTabsEl.replaceChildren();
    deskBodyEl.innerHTML = '<div class="gstrip"><div class="gempty">Headlines and indicators will appear as their sources connect.</div></div>';
    return;
  }

  deskTabsEl.innerHTML = "";
  for (const src of tabs) {
    const sym = SYMBOLS[src] ?? DEFAULT_SYMBOL;
    const b = document.createElement("button");
    b.type = "button";
    b.className = `desktab${src === desk.tab ? " on" : ""}`;
    b.dataset.feed = src;
    b.setAttribute("aria-pressed", String(src === desk.tab));
    const n = state.gauges.get(src)?.length ?? 0;
    b.innerHTML = `${esc(sym.desk ?? sym.label)}<span class="deskn">${n || ""}</span>`;
    b.onclick = () => {
      desk.tab = src;
      deskBodyEl.scrollTop = 0;
      saveDesk();
      renderDesk();
    };
    deskTabsEl.appendChild(b);
  }
  deskBodyEl.innerHTML = "";
  deskBodyEl.appendChild(gaugeStrip(desk.tab));
  deskBodyEl.scrollTop = scroll;
  if (focus) [...deskTabsEl.querySelectorAll<HTMLButtonElement>('button')].find(button => button.dataset.feed === focus)?.focus({ preventScroll: true });
}

deskBtn.onclick = () => {
  desk.open = !desk.open;
  if (desk.open) {
    workspace?.navigate("explore");
    clearSelection();
    if (window.innerWidth < 1100 && !document.getElementById("panel")!.hidden) document.getElementById("layers-close")!.click();
  }
  saveDesk();
  renderDesk();
};

window.matchMedia('(max-width: 760px)').addEventListener('change', event => {
  if (event.matches) { desk.open = false; renderDesk(); }
});

/**
 * The strip: one line per gauge — label, value, change — and the week as
 * bars underneath, the same bars the tooltip draws for a point's series.
 * Odds are read differently from prices: 95% is not "up 11%", it is "near
 * certain", so the change is shown in points for odds and percent otherwise.
 */
function gaugeStrip(source: string): HTMLElement {
  const box = document.createElement("div");
  box.className = "gstrip";
  const gauges = state.gauges.get(source) ?? [];
  if (source === "prediction_markets") {
    const h = document.createElement("div");
    h.className = "gnote";
    h.textContent = "Polymarket, geopolitics — the crowd's current estimate, not a forecast. Change is in points over the previous day.";
    box.appendChild(h);
  }
  if (!gauges.length) {
    box.innerHTML = `<div class="gempty">No observations available yet. Check this source in the data catalog.</div>`;
    return box;
  }
  for (const g of gauges) {
    const href = safeURL(g.link);
    const row = document.createElement(href ? "a" : "div");
    row.className = "grow";
    if (href) {
      (row as HTMLAnchorElement).href = href;
      (row as HTMLAnchorElement).target = "_blank";
      (row as HTMLAnchorElement).rel = "noopener";
    }
    // A HEADLINE has no value: title, desk, and how old it is.
    if (g.unit === "headline") {
      row.className = "grow ghead";
      row.innerHTML = `<div class="gtitle">${esc(g.label)}</div>
        <div class="gmeta">${esc(g.note ?? "")} · ${esc(ageOf(g.time))}</div>`;
      box.appendChild(row);
      continue;
    }
    const isOdds = (g.unit ?? "").includes("odds");
    const val = isOdds ? `${g.value.toFixed(g.value < 10 ? 1 : 0)}%` : fmtValue(g.value, g.unit);
    let change = "";
    let cls = "";
    if (g.change_pct != null && g.series) {
      const keys = Object.keys(g.series).sort();
      const prev = keys.length >= 2 ? g.series[keys[keys.length - 2]] : undefined;
      if (isOdds && prev != null) {
        const pts = g.value - prev;
        change = `${pts >= 0 ? "+" : ""}${pts.toFixed(1)} pt`;
        cls = pts > 0 ? "up" : pts < 0 ? "down" : "";
      } else {
        change = `${g.change_pct >= 0 ? "+" : ""}${g.change_pct.toFixed(2)}%`;
        cls = g.change_pct > 0 ? "up" : g.change_pct < 0 ? "down" : "";
      }
    }
    const bars = g.series ? sparkBars(g.series) : "";
    row.innerHTML = `
      <div class="gline"><span class="glabel" title="${esc(g.note ?? "")}">${esc(g.label)}</span>
        <b class="gval">${esc(val)}</b><span class="gchg ${cls}">${esc(change)}</span></div>
      ${bars}`;
    box.appendChild(row);
  }
  return box;
}

function ageOf(iso: string): string {
  return ageLabel(iso);
}

function fmtValue(v: number, unit?: string): string {
  const num =
    v >= 10000 ? v.toLocaleString(undefined, { maximumFractionDigits: 0 })
    : v >= 100 ? v.toFixed(1)
    : v.toFixed(2);
  return unit ? `${num} ${unit}` : num;
}

/** Bars scaled between the series' own min and max, so a 2% move is visible. */
function sparkBars(series: Record<string, number>): string {
  const keys = Object.keys(series).sort();
  const vals = keys.map((k) => series[k]);
  const lo = Math.min(...vals);
  const hi = Math.max(...vals);
  const span = hi - lo || 1;
  const cells = keys
    .map((k, i) => {
      const h = 3 + Math.round(((vals[i] - lo) / span) * 11);
      return `<i style="height:${h}px" title="${esc(k)}: ${vals[i]}"></i>`;
    })
    .join("");
  return `<div class="gspark">${cells}</div>`;
}

/**
 * Raster layers last, under a divider. They behave differently enough from
 * feeds — no count, no markers, whole-planet imagery — that mixing them into
 * the same run would misrepresent both.
 */
function renderOverlays() {
  for (const ov of state.overlays) {
    const on = state.overlaysOn.has(ov.id);
    if ((activeLayersOnly && !on) || !`${ov.label} ${ov.description} raster`.toLowerCase().includes(layerQuery)) continue;
    const row = document.createElement("button");
    row.className = `legend-row raster${on ? "" : " off"}`;
    row.type = "button";
    row.title = ov.description;
    row.setAttribute("aria-pressed", String(on));

    const chip = document.createElement("span");
    chip.className = "rchip";
    row.appendChild(chip);

    const lbl = document.createElement("span");
    lbl.className = "lbl";
    lbl.textContent = ov.label;
    const em = document.createElement("em");
    em.className = "tr";
    em.textContent = `raster · ${ov.updated}`;
    lbl.appendChild(em);
    row.appendChild(lbl);

    row.onclick = () => {
      const next = !state.overlaysOn.has(ov.id);
      if (next) state.overlaysOn.add(ov.id);
      else state.overlaysOn.delete(ov.id);
      scene.showOverlay(ov.id, next);
      renderLegend();
      writeLink();
    };
    legendEl.appendChild(row);
  }
}

// Cycles satellite -> night lights -> dark. Which globe reads best depends on
// what you are looking at, so this is a control rather than a decision.
baseBtn.onclick = () => {
  baseBtn.textContent = scene.nextBasemap().label;
};


/**
 * Switch the detail layer, then load it for the current view.
 *
 * Fetching by bounding box is what makes this affordable: the server returns
 * only what is on screen, so drawing all of it with real icons costs about what
 * one thinned global layer used to.
 */
async function setDetail(source: string | null) {
  state.detail = source;
  if (!source) {
    scene.setDetail(null, [], state.exaggerate);
    renderLegend();
    renderStats();
    return;
  }
  state.visible.add(source);
  await loadDetail();
  renderLegend();
}

let detailBusy = false;
let orbitsBusy = false;

async function loadDetail() {
  const source = state.detail;
  if (!source) return;
  // One request in flight at a time. Dragging the globe fires camera-settled
  // repeatedly, and without this the last drag wins the race unpredictably.
  if (detailBusy) return;

  const b = scene.viewBounds();
  if (!b) {
    // Whole-limb view: a rectangle does not describe it, and the answer would
    // be the entire layer. Say so rather than silently showing nothing.
    setStatus("zoom in to load full detail", "warn");
    scene.setDetail(source, [], state.exaggerate);
    renderStats();
    return;
  }

  detailBusy = true;
  try {
    const res = await getBbox(source, b);
    scene.setDetail(source, res.points ?? [], state.exaggerate);
    const sym = SYMBOLS[source] ?? DEFAULT_SYMBOL;
    setStatus(`${sym.label}: ${(res.count ?? 0).toLocaleString()} in view`, "ok");
  } catch (err) {
    console.error("[detail]", err);
    setStatus("detail load failed", "err");
  } finally {
    detailBusy = false;
  }
  renderStats();
}

// Reload the detail layer when the camera settles somewhere new.
scene.onCameraChange(() => {
  if (state.detail) void loadDetail();
});

/**
 * The per-layer options panel.
 *
 * Answers the two questions a coloured map always raises and rarely answers:
 * what do these colours mean, and can I colour by something else?
 */
function layerPanel(source: string): HTMLElement {
  const box = document.createElement("div");
  box.className = "lpanel";

  // Satellites carry no point list — see the count above — so their categories
  // come from the elements directly rather than from positions we never hold.
  // EVERY LAYER ARRIVES CATEGORISED, not just the ones somebody configured.
  // Opening a panel used to show "severity (default)" and nothing else until the
  // viewer guessed which property mattered — which made a discoverable feature
  // undiscoverable. The layer knows its own answer; apply it on first open.
  if (!getLayerStyle(source)) {
    const want = (SYMBOLS[source] ?? DEFAULT_SYMBOL).categoryProp;
    if (want) applyStyle(source, want, false);
  }

  const points = stylingPoints(source);
  const props = styleableProps(points);
  const current = getLayerStyle(source)?.prop ?? "";

  // --- altitude, satellites only -------------------------------------------
  //
  // This was a button in the top bar, next to spin and the basemap, as if it
  // were a property of the globe. It is a property of ONE layer — aircraft at
  // 10 km are invisible at either scale — and a control for one layer belongs
  // with that layer, where it is found by the person looking at satellites
  // rather than by everyone.
  if (source === "satellites") {
    const arow = document.createElement("div");
    arow.className = "lrow";
    const alab = document.createElement("span");
    alab.textContent = "altitude";
    arow.appendChild(alab);

    const asel = document.createElement("select");
    // "spread" is not a multiplier — see orbitHeight in scene.ts. The low
    // shell is lifted clear of the surface without being thickened, and the
    // outer orbits are pulled in so GPS and geostationary sit in frame.
    for (const [v, text] of [
      ["3", "spread — shells lifted, outer orbits in frame"],
      ["1", "true altitude"],
    ]) {
      const o = document.createElement("option");
      o.value = v;
      o.textContent = text;
      if ((v === "3") === state.exaggerate) o.selected = true;
      asel.appendChild(o);
    }
    asel.onchange = () => {
      state.exaggerate = asel.value === "3";
      scene.setOrbitExaggeration(state.exaggerate);
      render();
    };
    arow.appendChild(asel);
    box.appendChild(arow);
  }

  // --- period, for layers that carry a time series -------------------------
  //
  // Discovered from the data, like the categories: any layer whose points
  // carry `series` gets this row, and nothing else has to know. The chosen
  // period drives sizing and the range tiering, so picking 2022 on the
  // emissions layer redraws the globe as 2022, not as 2025 with a label.
  const periods = periodsOf(points);
  if (periods.length) {
    const prow = document.createElement("div");
    prow.className = "lrow";
    const plab = document.createElement("span");
    const unit = String(points.find((p) => p.props?.series_unit)?.props?.series_unit ?? "");
    plab.textContent = "period";
    plab.title = unit ? `Values are ${unit}` : "";
    prow.appendChild(plab);

    const psel = document.createElement("select");
    const chosen = getLayerPeriod(source) ?? "";
    const latest = document.createElement("option");
    latest.value = "";
    latest.textContent = `latest (${periods[periods.length - 1]})`;
    psel.appendChild(latest);
    for (const per of periods) {
      const o = document.createElement("option");
      o.value = per;
      o.textContent = per;
      if (per === chosen) o.selected = true;
      psel.appendChild(o);
    }
    psel.onchange = () => {
      setLayerPeriod(source, psel.value || null);
      bumpStyle(source);
    };
    prow.appendChild(psel);
    box.appendChild(prow);
  }

  // --- colour by -----------------------------------------------------------
  const row = document.createElement("div");
  row.className = "lrow";
  const lab = document.createElement("span");
  lab.textContent = "colour by";
  row.appendChild(lab);

  const sel = document.createElement("select");
  const none = document.createElement("option");
  none.value = "";
  none.textContent = "severity (default)";
  sel.appendChild(none);
  for (const pr of props) {
    const o = document.createElement("option");
    o.value = pr;
    o.textContent = pr.replace(/_/g, " ");
    if (pr === current) o.selected = true;
    sel.appendChild(o);
  }
  if (!props.length) {
    none.textContent = "no categories in this layer";
    sel.disabled = true;
  }
  sel.onchange = () => {
    applyStyle(source, sel.value);
  };
  row.appendChild(sel);
  box.appendChild(row);

  // --- the key -------------------------------------------------------------
  const style = getLayerStyle(source);
  if (style) {
    const cats = categoriesOf(points, style.prop);
    /**
     * THE KEY IS ALSO THE FILTER.
     *
     * Once a legend exists, the obvious next question is "show me only those" —
     * and making the same row do both means there is nothing extra to find. Off
     * categories are not drawn at all rather than drawn and hidden, so switching
     * one off makes the layer cheaper as well as clearer.
     */
    const hidden = style.hidden ?? new Set<string>();
    for (const c of cats) {
      const off = hidden.has(c.value);
      const item = document.createElement("button");
      item.type = "button";
      item.className = `lkey${off ? " off" : ""}`;
      item.title = off ? `Show ${c.value}` : `Hide ${c.value}`;

      const sw = document.createElement("span");
      sw.className = "lsw";
      const col = style.colors.get(c.value) ?? [120, 132, 148];
      sw.style.background = `rgb(${col.join(",")})`;
      item.appendChild(sw);

      const t = document.createElement("span");
      t.className = "lkt";
      t.textContent = c.value;
      item.appendChild(t);

      const n = document.createElement("span");
      n.className = "lkn";
      n.textContent = c.count.toLocaleString();
      item.appendChild(n);

      item.onclick = (e) => {
        e.stopPropagation();
        const next = new Set(hidden);
        if (off) next.delete(c.value);
        else next.add(c.value);
        setLayerStyle(source, { ...style, hidden: next });
        bumpStyle(source);
      };
      box.appendChild(item);
    }

    // An escape hatch, because switching six of seven categories off one at a
    // time and back on again is tedious enough that people stop using the tool.
    if (hidden.size) {
      const all = document.createElement("button");
      all.type = "button";
      all.className = "lall";
      all.textContent = `show all ${cats.length} categories`;
      all.onclick = (e) => {
        e.stopPropagation();
        setLayerStyle(source, { ...style, hidden: new Set() });
        bumpStyle(source);
      };
      box.appendChild(all);
    }
  }

  // --- full detail ---------------------------------------------------------
  const btn = document.createElement("button");
  btn.type = "button";
  btn.className = `lfull${state.detail === source ? " on" : ""}`;
  btn.textContent =
    state.detail === source ? "showing all in view — click to stop" : "show all in view";
  btn.onclick = (e) => {
    e.stopPropagation();
    void setDetail(state.detail === source ? null : source);
  };
  box.appendChild(btn);

  return box;
}

/**
 * The points a layer's categories and colours are derived from.
 *
 * SATELLITES ARE NOT IN `state.data` AND THIS IS THE ONLY PLACE THAT KNOWS IT.
 * They ship as orbital elements and are propagated in the browser, so the
 * layer holds twelve thousand objects and `state.data.get("satellites")` is
 * empty by design.
 *
 * Both callers used to derive this themselves and only one had been taught the
 * exception. renderLegend built its category list from the elements — so the
 * key listed all eleven constellations correctly — while applyStyle built the
 * colour map from `state.data`, got nothing, and produced an EMPTY palette.
 * Every satellite then fell to colorFor's grey fallback, and so did every
 * swatch in the key: a layer that looked categorised and was uniformly grey.
 *
 * One function, both callers, so the exception cannot be half-applied again.
 */
function stylingPoints(source: string): Point[] {
  if (source === "satellites") {
    return state.orbits.map(
      (e) => ({ props: { constellation: e.CONSTELLATION } }) as unknown as Point,
    );
  }
  return state.data.get(source) ?? [];
}

/** Force a rebuild of one layer after its styling or filtering changed. */
function bumpStyle(source: string) {
  state.styleRev.set(source, (state.styleRev.get(source) ?? 0) + 1);
  // Satellites are built from elements, so their rebuild is a separate path —
  // clearing the cached element list is what makes setOrbits rebuild.
  if (source === "satellites") scene.setOrbits([], state.visible.has(source));
  render();
  if (source === "satellites") scene.setOrbits(state.orbits, state.visible.has(source));
  if (state.detail === source) void loadDetail();
  renderLegend();
}

/** Assign a palette to the discovered categories and rebuild the layer. */
function applyStyle(source: string, prop: string, rebuild = true) {
  if (!prop) {
    setLayerStyle(source, null);
  } else {
    const cats = categoriesOf(stylingPoints(source), prop);
    const colors = new Map<string, [number, number, number]>();
    cats.forEach((c, i) => colors.set(c.value, CATEGORY_PALETTE[i % CATEGORY_PALETTE.length]));
    setLayerStyle(source, { prop, colors });
  }
  // Skipped when called while BUILDING the panel: bumpStyle re-renders the
  // legend, and re-entering renderLegend from inside itself loops.
  if (rebuild) bumpStyle(source);
}

function renderStats() {
  let total = 0;
  for (const s of state.visible) {
    total += s === "satellites" ? state.orbits.length : (state.data.get(s)?.length ?? 0);
  }
  // Say what is being withheld rather than quietly dropping it. "312 of 954
  // shown" is information; a silently thinned map is a lie of omission.
  const shown = scene.visibleCount();
  const drawn =
    shown < total
      ? `${shown.toLocaleString()} of ${total.toLocaleString()} shown`
      : `${total.toLocaleString()} mapped records`;
  const layers = state.sources.filter((s) => !isGaugeSource(s));
  const on = layers.filter((s) => state.visible.has(s)).length;
  statsEl.textContent = `${drawn} · ${on}/${layers.length} layers`;
}

// The count changes as you fly, not only when data arrives.
scene.onCameraChange(() => {
  renderStats();
  writeLink();
});
// Visibility settles during Cesium's render, after camera.changed. Keep the
// count current after a projection switch or initial data load as well.
let lastShownCount = -1;
scene.viewer.scene.postRender.addEventListener(() => {
  const count = scene.visibleCount();
  if (count === lastShownCount) return;
  lastShownCount = count;
  renderStats();
});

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
/**
 * Which country a mark belongs to, as ISO3, or "" when it is not a country
 * mark. Relationship layers carry the code; annual country layers carry the
 * name; anything else (a ship, a quake) carries neither.
 */
function countryOf(props: Record<string, unknown> | undefined): string {
  if (!props) return "";
  for (const k of ["iso3", "to", "recipient_iso3", "reporter_iso3"]) {
    const v = String(props[k] ?? "").toUpperCase();
    if (v.length === 3 && countryByISO3.has(v)) return v;
  }
  for (const k of ["country", "reporter", "recipient", "state", "name"]) {
    const v = String(props[k] ?? "").trim().toLowerCase();
    if (v && countryByName.has(v)) return countryByName.get(v)!.iso3;
  }
  return "";
}

function esc(v: unknown): string {
  return String(v).replace(/[&<>"]/g, (c) =>
    c === "&" ? "&amp;" : c === "<" ? "&lt;" : c === ">" ? "&gt;" : "&quot;",
  );
}

/**
 * A prop named "image" is a picture — a traffic camera's current still. Drawn
 * once, above the rows, with the point's time as a cache-buster so a camera
 * whose URL never changes still shows the current frame.
 */
function imageRow(props: Record<string, unknown> | undefined, time: string): string {
  const url = props?.image;
  if (typeof url !== "string" || !/^https?:\/\//.test(url)) return "";
  const src = url + (url.includes("?") ? "&" : "?") + "t=" + encodeURIComponent(time);
  return `<a class="timg" href="${esc(url)}" target="_blank" rel="noopener"><img src="${esc(src)}" alt="camera still" loading="lazy"></a>`;
}

function propRows(props: Record<string, unknown> | undefined, limit: number): string {
  return Object.entries(props ?? {})
    // The series is drawn by seriesRows and the image by imageRow.
    .filter(([k, v]) => v != null && v !== "" && k !== "color" && k !== "series" && k !== "series_unit" && k !== "image")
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
 * The whole series, as bars.
 *
 * A trend is the point of carrying a series at all, and a trend is not
 * visible in a column of numbers. Bars scaled to the series' own maximum
 * make "down a fifth since 2021" readable at a glance; the chosen period is
 * highlighted so the mark on the globe and the row here agree.
 */
function seriesRows(source: string, p: Point): string {
  const s = seriesOf(p);
  if (!s) return "";
  const periods = Object.keys(s).sort();
  const max = Math.max(...periods.map((k) => s[k]));
  if (!(max > 0)) return "";
  const unit = String(p.props?.series_unit ?? "");
  const chosen = getLayerPeriod(source) ?? periods[periods.length - 1];
  const fmt = (v: number) =>
    v >= 1e9 ? `${(v / 1e9).toFixed(2)} G` : v >= 1e6 ? `${(v / 1e6).toFixed(1)} M` : v >= 1e3 ? `${(v / 1e3).toFixed(0)} k` : `${v.toFixed(0)}`;
  const rows = periods
    .map((k) => {
      const v = s[k];
      const w = Math.max(2, Math.round((v / max) * 100));
      return `<div class="srow${k === chosen ? " on" : ""}"><span>${esc(k)}</span><i style="width:${w}%"></i><b>${fmt(v)}</b></div>`;
    })
    .join("");
  return `<div class="series"><div class="stitle">${esc(unit || "series")}</div>${rows}</div>`;
}

/**
 * Renders whatever was picked — a marker or a cable.
 *
 * `limit` is the only difference between hover and click: a hover is a glance
 * and should stay small, a click is a question and gets the full record.
 */
function describe(hit: Picked, limit: number): string {
  if (hit.route) {
    /**
     * A ROUTE IS NOT ALWAYS A CABLE, and for a while this said it was.
     *
     * This branch was written when submarine cables were the only line
     * geometry on the globe, and it hard-coded their name. Hovering a SIGMET
     * hazard area, a TFR ring or the Ukraine front line therefore announced
     * "Submarine cable" — confidently, in the layer's own styling, and wrong.
     * The layer knows its own name; ask it.
     */
    const r = hit.route;
    const segs = r.segments.length;
    return `
      <div class="ttitle">${esc(r.label || r.id)}</div>
      <div class="tkind">${esc(symbolFor(hit.source).label)}</div>
      <div class="tcoord">outline · ${segs} segment${segs === 1 ? "" : "s"}</div>
      ${propRows(r.props, limit)}`;
  }
  const p = hit.point;
  if (!p) return "";
  const sym = symbolFor(hit.source, p);
  // A mark that belongs to a country can open that country's profile. The
  // relationship layers say so outright (iso3 / to); the country-level layers
  // name the country, which the table turns into a code. Hover (small limit)
  // stays a glance; the button appears on the click.
  const iso3 = countryOf(p.props);
  const profileBtn =
    iso3 && limit > 8
      ? `<button type="button" class="button button-subtle pf-open" data-profile="${esc(iso3)}">${esc(countryByISO3.get(iso3)?.name ?? iso3)} profile</button>`
      : "";
  return `
    <div class="ttitle">${esc(p.label || p.id)}</div>
    <div class="tkind">${esc(sym.label)}</div>
    <div class="tcoord">${p.lat.toFixed(2)}, ${p.lon.toFixed(2)}${altText(p.alt)}</div>
    ${profileBtn}
    ${imageRow(p.props, p.time)}
    ${seriesRows(hit.source, p)}
    ${propRows(p.props, limit)}`;
}

/**
 * ISO 3166-1 alpha-2 -> a flag <img>. The Unicode Regional Indicator trick
 * (two letter-codepoints rendering as a flag) does not work on Windows —
 * no system font ships the glyph there, so it falls back to showing the
 * two letters side by side, which is exactly the "no flags, just GL DK
 * text" report. flagcdn.com serves a small SVG per ISO2 code, keyless,
 * and renders identically everywhere.
 */
function flagImg(iso2: string | undefined, name: string): string {
  if (!iso2 || iso2.length !== 2) return `<span class="arc-flag arc-flag-blank" title="${esc(name)}"></span>`;
  const code = iso2.toLowerCase();
  return `<img class="arc-flag" src="https://flagcdn.com/${code}.svg" alt="" title="${esc(name)}" loading="lazy">`;
}

const compactNum = (n: number) =>
  Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 }).format(n);

/**
 * The one number an arc card leads with, checked in priority order since
 * every relationship layer names its magnitude field differently (mirrors
 * the same priority list profile.ts's edgeWeight and scene.ts's
 * routeWeight use, so "the big number" means the same edge everywhere).
 */
const ARC_STAT_FIELDS: [string, string, (v: number) => string][] = [
  ["share_pct", "share of total", (v) => `${v.toFixed(1)}%`],
  ["amount_usd", "amount", (v) => `$${compactNum(v)}`],
  ["trade_usd", "trade value", (v) => `$${compactNum(v)}`],
  ["air_value_usd", "air trade value", (v) => `$${compactNum(v)}`],
  ["usd_millions", "amount", (v) => `$${compactNum(v * 1e6)}`],
  ["tiv_musd", "arms transfer value (TIV)", (v) => `$${compactNum(v * 1e6)}`],
  ["capacity_mw", "grid capacity", (v) => `${compactNum(v)} MW`],
  ["capacity_mcm_per_day", "pipeline capacity", (v) => `${compactNum(v)} m³/day`],
  ["agreement_pct", "voting alignment", (v) => `${v.toFixed(1)}%`],
];
function arcStat(props: Record<string, unknown> | undefined): { value: string; label: string } | null {
  if (!props) return null;
  for (const [key, label, fmt] of ARC_STAT_FIELDS) {
    const v = Number(props[key]);
    if (Number.isFinite(v) && v > 0) return { value: fmt(v), label };
  }
  return null;
}

/**
 * One relationship arc, on its own: "a small card beside the profile
 * panel, not on top of it" -- #arc-card is an independent floating box
 * (index.html), never touches #inspector at all, and deliberately stays
 * under half its width: two flags, a connector styled the same as the
 * map's own flow/bond/conflict line (.kl-flow etc, reused from the
 * legend), and the one number worth leading with. That is the collapsed
 * view -- small on purpose, so it costs little of the globe by default.
 * A click on the card (not its close button) expands it in place to add
 * the full names and the record's own fields, and a second click
 * collapses it back; arcExpanded/arcHit hold that across the toggle since
 * the card is rebuilt from scratch each time, not just shown/hidden.
 */
let arcHit: Picked | null = null;
let arcExpanded = false;

function describeArcCard(hit: Picked, expanded: boolean): string {
  const r = hit.route!;
  const fromISO = String(r.props?.from ?? "");
  const toISO = String(r.props?.to ?? "");
  const fromC = countryByISO3.get(fromISO);
  const toC = countryByISO3.get(toISO);
  const fromName = fromC?.name ?? fromISO;
  const toName = toC?.name ?? toISO;
  const kind = RELATION_KIND[hit.source] ?? "flow";
  const stat = arcStat(r.props);
  const statBlock = stat
    ? `<div class="arc-stat"><b>${esc(stat.value)}</b><small>${esc(stat.label)}</small></div>`
    : "";
  const more = expanded
    ? `<div class="arc-names"><span>${esc(fromName)}</span>${icon("arrow-right")}<span>${esc(toName)}</span></div>
       ${propRows(r.props, 10)}`
    : "";
  return `
    <div class="arc-card-head">
      <span class="eyebrow" title="${esc(symbolFor(hit.source).label)}">${esc(symbolFor(hit.source).label)}</span>
      <button type="button" class="icon-button" data-arc-close aria-label="Close">${icon("x")}</button>
    </div>
    <div class="arc-flags">
      ${flagImg(fromC?.iso2, fromName)}
      <span class="arc-connector kl-${kind}"></span>
      ${flagImg(toC?.iso2, toName)}
    </div>
    <div class="arc-codes"><span>${esc(fromC?.iso2?.toUpperCase() ?? fromISO)}</span><span>${esc(toC?.iso2?.toUpperCase() ?? toISO)}</span></div>
    ${statBlock}
    ${more}
    <div class="arc-more">${expanded ? "Less ▴" : "More ▾"}</div>`;
}

function renderArcCard() {
  if (!arcHit) return;
  const card = document.getElementById("arc-card")!;
  card.innerHTML = describeArcCard(arcHit, arcExpanded);
  card.classList.toggle("is-expanded", arcExpanded);
}

function showArcCard(hit: Picked) {
  arcHit = hit;
  arcExpanded = false;
  document.getElementById("arc-card")!.hidden = false;
  renderArcCard();
}

function hideArcCard() {
  arcHit = null;
  document.getElementById("arc-card")!.hidden = true;
  scene.clearArcHighlight();
}

// The card's own body toggles expanded/collapsed; its close button (its
// own listener, elsewhere) is what actually dismisses it.
document.getElementById("arc-card")!.addEventListener("click", (event) => {
  if ((event.target as HTMLElement).closest("[data-arc-close]")) return;
  arcExpanded = !arcExpanded;
  renderArcCard();
});

function placeTip(x: number, y: number) {
  const bounds = document.getElementById("globe-root")!.getBoundingClientRect();
  tip.style.display = "block";
  tip.style.left = `${Math.max(8, Math.min(bounds.left + x + 16, window.innerWidth - tip.offsetWidth - 12))}px`;
  tip.style.top = `${Math.max(8, Math.min(bounds.top + y + 16, window.innerHeight - tip.offsetHeight - 12))}px`;
}

/**
 * A clicked selection PINS the panel; hover only fills it while nothing is
 * pinned. Without that, moving the mouse away to read the panel would replace
 * the thing you just clicked on — which is how a hover tooltip fails the moment
 * it carries enough detail to be worth reading.
 */
let pinned: Picked | null = null;

function clearSelection() {
  pinned = null;
  scene.focusOrbit(null);
  hideArcCard();
  tip.style.display = "none";
  // NOT profile?.close() here. clearSelection() runs on every empty-space
  // click while navigating -- rotating the globe, panning, an incidental
  // click on open ocean -- and closing the profile on every one of those
  // was itself a bug: arcs vanished the moment the camera moved. Only the
  // few places below that actually REPLACE the layer set (Clear, loading a
  // saved view, a preset) close the profile explicitly; everything else
  // leaves it exactly as open as it was.
  workspace?.clearInspector();
  renderDesk();
}

scene.onSelect((hit, _x, _y, ground) => {
  pinned = hit;

  // A relationship arc gets its own small card beside the profile panel
  // instead of replacing it -- "click one arc, highlight it, dim the
  // rest, show stats for how these two countries relate" without ever
  // hiding the country profile the arc came from; both stay visible.
  if (hit?.route && RELATIONSHIP_SOURCES.has(hit.source)) {
    scene.focusOrbit(null);
    scene.highlightArc(hit.source, hit.route.id);
    tip.style.display = "none";
    showArcCard(hit);
    return;
  }
  hideArcCard();

  // A profile is a selection too; picking something else replaces it, and
  // the arcs it had narrowed come back.
  if (hit && profile?.active()) profile.close();

  // Clicking a satellite draws its orbit, and clicking away clears it. This is
  // how the path feature is discovered: the space stations show one unprompted,
  // and the obvious next move — click another satellite — does the same thing.
  scene.focusOrbit(
    hit?.source === "satellites" ? Number(hit.point?.props?.norad_id ?? NaN) || null : null,
  );

  if (!hit) {
    // Nothing under the cursor: maybe empty ocean, maybe a country with no
    // marker at that exact pixel. Resolving the ground point against the
    // loaded boundaries is what makes "click Germany, click France" work at
    // all -- the country itself has never been a pickable object before.
    // fly=false: the camera is already looking at whatever was just
    // clicked, so switching profiles here must not also relocate it.
    const iso3 = ground ? countryAt(countryIndex, ground.lon, ground.lat) : null;
    if (iso3) {
      workspace?.navigate("explore");
      profile?.open(iso3, GRAPH_SOURCES, relationsOn, false, countryByISO3.get(iso3));
      return;
    }
    clearSelection();
    return;
  }
  tip.style.display = "none";
  workspace?.inspect(describe(hit, 25));
  renderDesk();
});

// The arc card's own close button. It never touched #inspector, so
// closing it never does either -- an open profile is untouched.
document.addEventListener("click", (event) => {
  const el = (event.target as Element).closest<HTMLElement>("[data-arc-close]");
  if (!el) return;
  hideArcCard();
});

/**
 * The last feature the tooltip was built for. Moving the cursor across one
 * marker fires several picks, and rebuilding innerHTML each time re-parses
 * the HTML and, for a traffic camera, RE-REQUESTS THE IMAGE. Rebuild only
 * when the feature under the cursor actually changed; moving still
 * repositions the panel.
 */
let hoverKey = "";

scene.onHover((hit: Picked | null, x: number, y: number) => {
  if (pinned) return;
  if (!hit) {
    hoverKey = "";
    tip.style.display = "none";
    return;
  }
  const key = `${hit.source}|${hit.point?.id ?? hit.route?.id ?? ""}`;
  if (key !== hoverKey) {
    hoverKey = key;
    tip.innerHTML = describe(hit, 6);
  }
  placeTip(x, y);
});


/* ------------------------------------------------------------------ search */

/**
 * TWO KINDS OF ANSWER, AND THE LOCAL ONE COMES FIRST.
 *
 * "Etna" can mean the volcano already drawn on this globe or the mountain in
 * a gazetteer, and the first is the better answer: it is instant, it needs no
 * network, and it takes you to the thing with the data attached rather than to
 * the coordinates of a name. So loaded marks are searched first and the
 * gazetteer fills in everywhere that has no mark on it — which is most of the
 * planet, and the whole reason a search box is here.
 */
const searchEl = document.getElementById("search") as HTMLInputElement;
const resultsEl = document.getElementById("results")!;

type Hit =
  | { kind: "mark"; label: string; sub: string; lat: number; lon: number }
  | { kind: "place"; label: string; sub: string; place: Place }
  | { kind: "country"; label: string; sub: string; iso3: string };

let hits: Hit[] = [];
let cursor = -1;
let searchSeq = 0;

/** Marks whose label contains the query, best-first, capped. */
function localHits(q: string): Hit[] {
  const needle = q.toLowerCase();
  const out: Hit[] = [];
  const exact: Hit[] = [];
  // Countries first: a profile is the richest answer to a country's name,
  // and the table is small enough to scan on every keystroke.
  for (const c of countries) {
    if (c.name.toLowerCase().startsWith(needle) || c.iso3.toLowerCase() === needle) {
      exact.push({ kind: "country", label: c.name, sub: "Country profile", iso3: c.iso3 });
      if (exact.length >= 3) break;
    }
  }
  for (const src of state.visible) {
    const pts = state.data.get(src);
    if (!pts) continue;
    for (const p of pts) {
      const label = p.label ?? "";
      if (!label) continue;
      const low = label.toLowerCase();
      const at = low.indexOf(needle);
      if (at < 0) continue;
      const hit: Hit = {
        kind: "mark",
        label,
        sub: SYMBOLS[src]?.label ?? src,
        lat: p.lat,
        lon: p.lon,
      };
      // A name that STARTS with what was typed is what was meant; a name that
      // merely contains it is a maybe. Without this, typing "Etna" surfaced
      // every vessel whose name happened to contain the letters first.
      (at === 0 ? exact : out).push(hit);
      if (exact.length + out.length > 400) break;
    }
  }
  return exact.concat(out).slice(0, 6);
}

function renderResults() {
  resultsEl.innerHTML = "";
  searchEl.setAttribute("aria-expanded", String(hits.length > 0));
  if (!hits.length) {
    resultsEl.hidden = true;
    return;
  }
  hits.forEach((h, i) => {
    const b = document.createElement("button");
    b.type = "button";
    b.className = `rrow${i === cursor ? " on" : ""}`;
    const k = document.createElement("span");
    k.className = "rk";
    k.textContent = h.sub;
    b.appendChild(k);
    b.appendChild(document.createTextNode(h.label));
    b.addEventListener("click", () => go(i));
    resultsEl.appendChild(b);
  });
  resultsEl.hidden = false;
}

function go(i: number) {
  const h = hits[i];
  if (!h) return;
  workspace?.navigate("explore");
  if (h.kind === "country") {
    profile?.open(h.iso3, GRAPH_SOURCES, relationsOn, true, countryByISO3.get(h.iso3));
  } else if (h.kind === "mark") {
    scene.flyTo({ lat: h.lat, lon: h.lon });
  } else {
    const p = h.place;
    scene.flyTo({
      lat: p.lat,
      lon: p.lon,
      south: p.south,
      north: p.north,
      west: p.west,
      east: p.east,
    });
  }
  // The spin is off after a fly; keep the button honest.
  state.spinning = false;
  scene.setSpinning(false);
  spinBtn.setAttribute("aria-pressed", "false");
  spinBtn.classList.add("off");
  closeResults();
  searchEl.blur();
}

function closeResults() {
  ++searchSeq;
  clearTimeout(searchTimer);
  searchEl.setAttribute("aria-expanded", "false");
  hits = [];
  cursor = -1;
  resultsEl.hidden = true;
  resultsEl.innerHTML = "";
}

let searchTimer = 0;
searchEl.addEventListener("input", () => {
  const q = searchEl.value.trim();
  clearTimeout(searchTimer);
  if (q.length < 2) {
    closeResults();
    return;
  }
  // Local marks answer immediately; there is nothing to wait for.
  hits = localHits(q);
  cursor = hits.length ? 0 : -1;
  renderResults();

  /**
   * THE GAZETTEER IS ASKED ONCE THE TYPING STOPS, never per keystroke.
   *
   * Every request waits in a one-per-second queue shared with the feeds that
   * are geocoding warning regions, so a request per keystroke would not just
   * be wasteful — it would push those behind a backlog of prefixes nobody
   * meant to search for.
   */
  searchTimer = window.setTimeout(async () => {
    const mine = ++searchSeq;
    try {
      const res = await searchPlaces(q);
      // A slower earlier search must not overwrite a newer one's results.
      if (mine !== searchSeq || searchEl.value.trim() !== q) return;
      const places: Hit[] = res.results.map((p) => ({
        kind: "place" as const,
        label: p.name,
        sub: p.kind || "place",
        place: p,
      }));
      hits = localHits(q).concat(places).slice(0, 8);
      if (!hits.length) {
        resultsEl.innerHTML = '<div class="rnone">nothing found</div>';
        resultsEl.hidden = false;
        searchEl.setAttribute("aria-expanded", "true");
        return;
      }
      if (cursor < 0) cursor = 0;
      renderResults();
    } catch {
      // Search is a convenience; a failed lookup leaves the local hits alone.
    }
  }, 350);
});

searchEl.addEventListener("keydown", (e) => {
  if (e.key === "Escape") {
    e.stopPropagation();
    closeResults();
    searchEl.blur();
    return;
  }
  if (!hits.length) return;
  if (e.key === "ArrowDown") {
    e.preventDefault();
    cursor = (cursor + 1) % hits.length;
    renderResults();
  } else if (e.key === "ArrowUp") {
    e.preventDefault();
    cursor = (cursor - 1 + hits.length) % hits.length;
    renderResults();
  } else if (e.key === "Enter") {
    e.preventDefault();
    go(cursor < 0 ? 0 : cursor);
  }
});

document.addEventListener("pointerdown", (e) => {
  if (!resultsEl.hidden && !(e.target as Element)?.closest(".searchwrap")) closeResults();
});

/* --------------------------------------------------------------- permalink */

/**
 * THE VIEW IS IN THE URL, because "look at this" is the whole point.
 *
 * An intelligence globe whose state cannot be handed to somebody else is a
 * toy. The hash carries where the camera is and which layers are on, which is
 * everything needed to reproduce what one person is looking at. Not the data:
 * that is live by definition, and a link that pinned it would be a screenshot.
 *
 * In the HASH rather than the query string so that restoring it never costs a
 * round trip, and written with replaceState so that turning a layer on does
 * not bury the back button under a hundred entries.
 */
function writeLink() {
  const v = scene.cameraView();
  const on = [...(state.sources.length ? state.visible : linkedLayers ?? state.visible)].sort().join(",");
  const parts = [
    `v=${v.lon.toFixed(4)},${v.lat.toFixed(4)},${Math.round(v.height)},` +
      `${v.heading.toFixed(1)},${v.pitch.toFixed(1)}`,
  ];
  // An explicitly empty selection must survive sharing and reloading.
  parts.push(`l=${on}`);
  if (scene.mapMode() === "2d") parts.push("m=2d");
  if (state.overlaysOn.size) parts.push(`o=${[...state.overlaysOn].sort().join(",")}`);
  if (!state.exaggerate) parts.push("x=0");
  const pfs = profile?.state();
  if (pfs) parts.push(`c=${pfs.iso3}${pfs.exclude.length ? `-${pfs.exclude.join("-")}` : ""}`);
  const hash = "#" + parts.join("&");
  if (hash !== location.hash) history.replaceState(null, "", hash);
}

/** Read the link, if there is one. Returns true when it set the layers. */
function readLink(): boolean {
  const raw = location.hash.replace(/^#/, "");
  if (!raw) return false;
  const q = new URLSearchParams(raw);
  scene.setMapMode(q.get("m") === "2d" ? "2d" : "3d");

  const v = q.get("v");
  if (v) {
    const n = v.split(",").map(Number);
    if (n.length >= 3 && n.every((x) => Number.isFinite(x)) && Math.abs(n[1]) <= 90 && n[2] > 0) {
      scene.setCameraView({
        lon: n[0],
        lat: n[1],
        height: n[2],
        heading: n[3] ?? 0,
        pitch: n[4] ?? -90,
      });
      // Arriving by link means somebody chose this view. Do not rotate away.
      state.spinning = false;
      scene.setSpinning(false);
    }
  }
  if (q.get("x") === "0") state.exaggerate = false;
  state.overlaysOn = new Set((q.get("o") ?? "").split(",").filter(Boolean));
  const c = q.get("c");
  if (c) pendingProfile = c;

  const l = q.get("l");
  if (l !== null) {
    linkedLayers = new Set(l.split(",").filter(Boolean));
    return true;
  }
  return false;
}


// -------------------------------------------------------------- data loading
let refreshInFlight: Promise<void> | null = null;
function refresh(): Promise<void> {
  if (!refreshInFlight) refreshInFlight = refreshData().finally(() => { refreshInFlight = null; });
  return refreshInFlight;
}
async function refreshData() {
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
    workspace?.connection(true);
    state.feeds = new Map(feeds.feeds.map((f: FeedStatus) => [f.source, f]));
    for (const f of feeds.feeds) state.stamps.set(f.source, f.updated_at);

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
    /**
     * A NEW SOURCE IS ONLY VISIBLE IF THE SYMBOL TABLE SAYS SO.
     *
     * Everything used to default on, which meant every dataset added made the
     * first paint heavier — twenty thousand markers to answer "what is happening
     * right now". The default view now shows things that move and things that
     * are burning, shaking or spinning; standing infrastructure is one click
     * away and off until asked for.
     *
     * A source the user has already switched off stays off.
     */
    for (const src of state.sources) {
      if (!seen.has(src)) {
        seen.add(src);
        /**
         * A LINK OVERRULES THE DEFAULTS, INCLUDING BY OMISSION.
         *
         * Applied here rather than at startup because the defaults are applied
         * as each source is FIRST SEEN, and nothing has been seen until /feeds
         * answers. A layer the link does not name is a layer the person who
         * made the link had switched off, so silence is an instruction and not
         * a gap to fill with defaults.
         */
        if (linkedLayers) {
          if (linkedLayers.has(src)) state.visible.add(src);
        } else if (activePreset && activePreset !== "default"
          ? PRESETS[activePreset].groups.includes((SYMBOLS[src] ?? DEFAULT_SYMBOL).group)
          : (SYMBOLS[src] ?? DEFAULT_SYMBOL).defaultOn) {
          state.visible.add(src);
        }
      }
    }

    workspace?.update(state);

    // Make source controls usable before the larger geometry requests finish.
    renderLegend();
    const down = feeds.feeds.filter((f) => f.error && f.count === 0).length;
    const stale = feeds.feeds.filter((f) => f.error && f.count > 0).length;
    // Silent: answering, but with nothing, for several polls running. Counted
    // separately because it is the failure that looks like health.
    const quiet = feeds.feeds.filter(
      (f) =>
        !f.error &&
        f.count === 0 &&
        (f.empty_polls ?? 0) >= 3 &&
        // Gauges and on-demand layers are zero by design, not by failure.
        !expectsNoPoints(f.source),
    ).length;
    if (down) setStatus(`${feeds.feeds.length - down} live · ${down} down`, "err");
    else if (stale) setStatus(`${feeds.feeds.length - stale} live · ${stale} stale`, "warn");
    else if (quiet) setStatus(`${feeds.feeds.length - quiet} live · ${quiet} quiet`, "warn");

    /**
     * SATELLITES COME AS ORBITS, NOT POSITIONS.
     *
     * Refreshed on the feed's own cadence rather than the tick: the elements
     * change when CelesTrak revises them, every few hours. Fetching positions
     * instead meant 3.2 MB every ten seconds — about 19 MB a minute — to move
     * dots the browser can move itself.
     */
    if (state.sources.includes("satellites")) {
      const stale = Date.now() - state.orbitsAt > 30 * 60 * 1000;
      if (stale && !orbitsBusy) {
        orbitsBusy = true;
        try {
          state.orbits = await getElements<OrbitElement[]>("satellites");
          state.orbitsAt = Date.now();
        } catch (err) {
          console.warn("[orbits] fetch failed", err);
        } finally {
          orbitsBusy = false;
        }
      }
      scene.setOrbits(state.orbits, state.visible.has("satellites"));
    }

    // GAUGES come as elements too, on each feed's own cadence.
    for (const src of state.sources.filter(isGaugeSource)) {
      const every = Math.max(REFRESH_MS, (state.feeds.get(src)?.interval_seconds ?? 900) * 1000);
      if (Date.now() - (state.gaugesAt.get(src) ?? 0) < every) continue;
      state.gaugesAt.set(src, Date.now());
      try {
        state.gauges.set(src, await getElements<Gauge[]>(src));
        renderDesk();
      } catch (err) {
        console.warn(`[gauges] ${src} fetch failed`, err);
      }
    }

    const wanted = state.sources.filter((s) => TRAIL_SOURCES.includes(s));
    const due = dueSources();

    /**
     * ROUTES FOLLOW THEIR SOURCE'S CADENCE, like every other payload.
     *
     * They used to be fetched exactly once per page load and never again, and
     * the comment here said so approvingly. That was right while submarine
     * cables were the only line geometry on the globe: a cable catalogue is
     * static and enormous, 728 routes and 14,205 vertices, and re-pulling it
     * on a loop would be pure waste.
     *
     * It is wrong for a hazard. A SIGMET is reissued every ten minutes, a
     * flight restriction every fifteen, the front line every thirty — so
     * fetch-once pinned whatever was open when the tab loaded and kept drawing
     * it after the storm had passed and the restriction had lapsed. A stale
     * area is a worse claim than no area, and this one had no expiry at all.
     *
     * dueSources already knows each feed's interval; routes ride on the same
     * answer, so a cable layer is still pulled once and a SIGMET keeps up.
     */
    const routeWanted = state.sources.filter(
      (s) => ROUTE_SOURCES.includes(s) && (!state.routes.has(s) || due.includes(s)),
    );
    if (routeWanted.length) {
      const r = await getAllRoutes(routeWanted);
      for (const [src, list] of r) state.routes.set(src, list);
      // setRoutes compares a signature over the route ids and rebuilds only
      // when the set actually changed, so calling it on the loop costs nothing
      // for a catalogue that has not moved. render() applies the profile
      // filter on top, so nothing is drawn here that a profile would hide.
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
      changed.delete(src);
      const v = announcedVersion.get(src);
      if (v !== undefined) pulledVersion.set(src, v);
    }
    state.trails = trails;

    if (!state.sources.length) setStatus("Waiting for sources", "warn");
    else if (down + stale + quiet) setStatus(`${down + stale + quiet} sources need attention`, "warn");
    else setStatus(`${state.sources.length} sources connected`, "ok");
  } catch (err) {
    console.error(err);
    setStatus("Data connection unavailable", "err");
    workspace?.connection(false);
    workspace?.update(state);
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


function customView() {
  activePreset = null;
  // Keep future source registrations from changing a deliberate selection.
  linkedLayers = new Set(state.visible);
  (document.getElementById("map-preset") as HTMLSelectElement).value = "custom";
  document.getElementById("map-title")!.textContent = "Your map workspace";
}

document.getElementById("layer-search")!.addEventListener("input", event => {
  layerQuery = (event.target as HTMLInputElement).value.trim().toLowerCase();
  renderLegend();
});
for (const [id, active] of [["layer-filter-all", false], ["layer-filter-active", true]] as const) {
  document.getElementById(id)!.onclick = () => {
    activeLayersOnly = active;
    document.getElementById("layer-filter-all")!.setAttribute("aria-pressed", String(!active));
    document.getElementById("layer-filter-active")!.setAttribute("aria-pressed", String(active));
    document.getElementById("layer-filter-all")!.classList.toggle("active", !active);
    document.getElementById("layer-filter-active")!.classList.toggle("active", active);
    renderLegend();
  };
}
document.getElementById("layers-clear")!.onclick = () => {
  profile?.close();
  state.visible.clear();
  state.overlaysOn.clear();
  for (const overlay of state.overlays) scene.showOverlay(overlay.id, false);
  setDetail(null);
  clearSelection();
  customView();
  render();
};

workspace = createWorkspace({
  capture: () => ({ camera: scene.cameraView(), layers: [...state.visible], overlays: [...state.overlaysOn], exaggerate: state.exaggerate, mode: scene.mapMode() }),
  restore(view) {
    stopSpin();
    profile?.close();
    clearSelection();
    setDetail(null);
    activePreset = null;
    linkedLayers = new Set(view.layers);
    state.visible = new Set(view.layers);
    state.overlaysOn = new Set(view.overlays);
    state.exaggerate = view.exaggerate;
    scene.setOrbitExaggeration(view.exaggerate);
    scene.setMapMode(view.mode === "2d" ? "2d" : "3d");
    updateMapModeControls();
    scene.setCameraView(view.camera);
    for (const overlay of state.overlays) scene.showOverlay(overlay.id, state.overlaysOn.has(overlay.id));
    render();
  },
  preset(preset) {
    profile?.close();
    activePreset = preset;
    linkedLayers = null;
    state.visible.clear();
    setDetail(null);
    clearSelection();
    for (const source of state.sources) {
      const symbol = SYMBOLS[source] ?? DEFAULT_SYMBOL;
      if (preset === "default" ? symbol.defaultOn : PRESETS[preset].groups.includes(symbol.group)) state.visible.add(source);
    }
    layerQuery = "";
    (document.getElementById("layer-search") as HTMLInputElement).value = "";
    render();
  },
  openSource(source) {
    state.visible.add(source);
    state.expanded = source;
    state.collapsed.delete((SYMBOLS[source] ?? DEFAULT_SYMBOL).group);
    layerQuery = "";
    (document.getElementById("layer-search") as HTMLInputElement).value = "";
    customView();
    render();
    [...legendEl.querySelectorAll<HTMLElement>("[data-layer-focus]")].find(el => el.dataset.layerFocus === source)?.scrollIntoView({ block: "nearest" });
  },
  gauge: gaugeStrip,
  page(page) {
    const showingMap = page === "overview" || page === "explore";
    scene.viewer.useDefaultRenderLoop = showingMap;
    if (showingMap) { mapViewport?.schedule(); scene.viewer.resize(); scene.viewer.scene.requestRender(); }
  },
  refresh,
  clearSelection,
  zoom(direction) {
    stopSpin();
    const amount = Math.max(100, scene.cameraView().height * 0.3);
    if (direction > 0) scene.viewer.camera.zoomIn(amount);
    else scene.viewer.camera.zoomOut(amount);
  },
  resetMap() {
    stopSpin();
    clearSelection();
    scene.resetView();
  },
  shareURL() {
    writeLink();
    const url = new URL(location.href);
    url.searchParams.set("page", "explore");
    return url.href;
  },
});
workspace.update(state);
renderDesk();
mapViewport = observeMapViewport(scene);

profile = createProfile({
  inspect(html) {
    workspace!.inspect(html);
    // The Feeds/headlines desk and the inspector occupy the same slot.
    // workspace.inspect() unhides the inspector but has no idea the desk
    // exists; without this the desk kept covering a profile that had, in
    // fact, opened correctly underneath it.
    renderDesk();
    updateKindLegend();
  },
  clearInspector() {
    workspace!.clearInspector();
    renderDesk();
    updateKindLegend();
  },
  focus: (lat, lon) => scene.flyTo({ lat, lon, south: lat - 18, north: lat + 18, west: lon - 28, east: lon + 28 }),
  showBoundary: (rings) => scene.setCountryBoundary(rings),
  showLayers(sources) {
    // Remembered once, at the FIRST profile open in a chain -- opening a
    // second country from inside a profile (the partner buttons) must not
    // overwrite this with the already-narrowed set, or "close" would
    // restore the wrong thing.
    if (preProfileVisible === null) preProfileVisible = new Set(state.visible);
    state.visible = new Set(sources.filter((src) => state.sources.includes(src)));
    customView();
    workspace?.navigate("explore");
    render();
  },
  restoreLayers() {
    if (preProfileVisible) {
      state.visible = preProfileVisible;
      preProfileVisible = null;
      customView();
      render();
    }
  },
  isLayerOn: (source) => state.visible.has(source),
  redraw: render,
  notify: (message) => workspace!.notify(message),
});

// The country table backs search and the profile button; without it the
// globe works exactly as before, only without country profiles.
void listCountries()
  .then((list) => {
    countries = list;
    for (const c of list) {
      countryByISO3.set(c.iso3, c);
      countryByName.set(c.name.toLowerCase(), c);
    }
    if (pendingProfile) {
      const iso3AndExclude = pendingProfile;
      pendingProfile = null;
      // profile.open() decides which layers to turn on from state.sources —
      // if the first /feeds load has not landed yet that list is still
      // empty and NOTHING gets enabled, silently. listCountries() and the
      // first refresh() race each other on page load; wait for the one this
      // actually depends on.
      void whenSourcesReady().then(() => {
        const [iso3, ...exclude] = iso3AndExclude.split("-");
        // A shared link always means the full profile -- someone sent this
        // specifically to show the arcs and the what-if, regardless of
        // whatever the Connections toggle happens to default to locally.
        profile?.open(iso3, GRAPH_SOURCES, true, true, countryByISO3.get(iso3));
        // Exclusions from a shared link are re-applied once the first load has drawn.
        if (exclude.length) {
          setTimeout(() => {
            for (const x of exclude) document.querySelector<HTMLElement>(`[data-exclude="${x}"]`)?.click();
          }, 1500);
        }
      });
    }
  })
  .catch(() => {});

// Every country's outline, loaded once. Feeds both the borders basemap
// layer and the point-in-polygon index a globe click resolves against —
// a click works before this lands, it just cannot resolve to a country yet.
void getAllBoundaries()
  .then((list: CountryBoundary[]) => {
    countryIndex = buildCountryIndex(list);
    scene.setBorders(list);
  })
  .catch(() => {});

(async () => {
  // Rasterise every icon before the first frame. This is not a warm-up
  // optimisation — it is the check. Each icon reports whether it produced any
  // visible pixels, so a broken symbol is named in the status bar within a
  // second of load instead of showing up as an empty globe.
  for (const name of ICON_NAMES) billboardFor(name, [220, 230, 240]);

  // Raster layers come from the API too, so the catalogue has one home. They
  // are registered hidden — see the note in scene.addOverlay about why they are
  // toggled rather than added and removed.
  try {
    const ov = await listOverlays();
    state.overlays = ov.overlays ?? [];
    for (const o of state.overlays) {
      scene.addOverlay(o.id, o.url, o.max_zoom, o.credit);
      if (state.overlaysOn.has(o.id)) scene.showOverlay(o.id, true);
    }
  } catch (err) {
    console.warn("[overlays] unavailable", err);
  }
  const bad = blankIcons();
  if (bad.length) setStatus(`blank icons: ${bad.join(", ")}`, "err");

  await refresh();
  // The stream marks sources as changed; the loop below still runs to keep
  // the feed list and trails current, and takes over pulling if the stream
  // is down.
  startPush();
  setInterval(() => refresh(), REFRESH_MS);
})();
