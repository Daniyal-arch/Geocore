import { getGraph, getCountryBoundary, type Country, type GraphEdge, type GraphLayer, type GraphProfile } from "./api";
import { SYMBOLS } from "./symbols";
import { icon, escapeHTML as esc } from "./ui";

/**
 * The country profile: one country, every relationship layer that touches it,
 * and a what-if that removes a partner and shows what the bands become.
 *
 * The map side of the profile — which arcs and marks stay visible — is decided
 * here (`filterRoutes`, `filterPoints`) and applied by main.ts, so the scene
 * itself knows nothing about countries. The panel side renders into the same
 * inspector a clicked feature uses; a profile IS a selection, just a larger
 * one.
 *
 * THE WHAT-IF IS THE SERVER'S ARITHMETIC, RESTATED HONESTLY. Removing a partner
 * re-normalises the shares the layer published (its top-N), so the remaining
 * partners look bigger than they truly are by whatever the long tail held. The
 * server says how much of the total the published edges cover; that figure is
 * shown beside every band that moves, so a reader can weigh the claim.
 */

export interface ProfileDeps {
  /** Show HTML in the inspector panel. */
  inspect(html: string): void;
  /** Close the inspector. */
  clearInspector(): void;
  /** Fly the camera somewhere. */
  focus(lat: number, lon: number, height: number): void;
  /** Replace the visible layer set with these -- a profile isolates the view. */
  showLayers(sources: string[]): void;
  /** Put back whatever was visible before the profile opened. */
  restoreLayers(): void;
  /** Whether one layer is currently visible -- profile.layers() uses this to
   * filter the floating colour key to what the map is actually drawing. */
  isLayerOn(source: string): boolean;
  /** Draw (or, with null, clear) the highlighted outline of one country. */
  showBoundary(rings: [number, number][][] | null): void;
  /** Re-run the map filter after profile state changed. */
  redraw(): void;
  notify(message: string): void;
}

export interface ProfileState {
  iso3: string;
  exclude: string[];
  close: string[];
  /**
   * The caller's already-loaded basic record (name, capital, region,
   * income — from /countries, fetched once at startup), shown immediately
   * on open rather than waiting on /graph/{iso3}. That request rebuilds a
   * country's whole relationship profile from scratch server-side and,
   * for a heavily-connected country, measurably so — a demo clicking
   * between countries felt laggy because every card sat on "Loading…"
   * for however long that took. Undefined only for a profile opened
   * before the country table itself has loaded.
   */
  country?: Country;
  /**
   * "lite" shows the country card only — capital, region, income, a
   * relationship count once loaded — with no arcs drawn and no layer set
   * replaced. "full" is the original behaviour: arcs on the map, per-layer
   * toggles, the what-if. A click or search always starts in whichever
   * mode the Connections toolbar button is set to; "Show connections" on
   * the lite card switches THIS open profile to full without a refetch.
   */
  mode: "lite" | "full";
}

const BAND_WORDS: Record<string, string> = {
  captive: "captive to one partner",
  concentrated: "concentrated",
  diversified: "diversified",
  single: "single supplier",
  dual: "two suppliers",
  none: "none",
  networked: "networked",
  few: "a few pacts",
  isolated: "no defence pact",
  corridor: "corridor",
  destination: "destination",
  origin: "origin",
  minor: "minor",
  major: "major presence",
  several: "several projects",
  aligned: "usually votes the same way",
  independent: "votes independently",
  war: "at war",
  active: "in active conflict",
  historical: "conflict in the past, not now",
  global: "embassies worldwide",
  regional: "embassies in the region",
  limited: "few embassies abroad",
};

/**
 * ONE PLAIN SENTENCE PER LAYER, for a reader who has never seen the word
 * "bilateral" — this is what the layer counts, in the words a normal
 * person would use, shown above the technical detail rather than instead
 * of it. Keyed by source so a new relationship layer without an entry
 * here just shows nothing extra, never a placeholder.
 */
const LAYER_PLAIN: Record<string, string> = {
  china_projects: "Money China lent or gave for specific projects abroad — roads, dams, power plants, ports.",
  donor_projects: "Money the United States, European countries, Japan and other donors gave or lent for development projects.",
  arms_transfers: "Weapons and military equipment bought from, or sold to, other countries.",
  alliances: "Formal defence treaties — countries that have promised to help each other militarily.",
  trade_partners: "The countries this one buys from and sells to the most.",
  migrant_stock: "Where this country's people have settled abroad, and who has settled here.",
  conflict_dyads: "Countries this one has fought, and how recently.",
  diplomatic_missions: "Embassies and consulates this country keeps in other countries.",
  fdi_positions: "Foreign companies that own stakes in this country's businesses, and vice versa.",
  remittance_corridors: "Money sent home by people working abroad.",
  un_votes: "Countries that tend to vote the same way as this one at the United Nations.",
};

const compact = (n: number) =>
  Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 }).format(n);

function money(e: GraphEdge): string {
  if (!e.value) return "";
  if (e.unit === "USD") return `$${compact(e.value)}`;
  if (e.unit === "TIV m") return `${compact(e.value)}m TIV`;
  if (e.unit === "people") return `${compact(e.value)} people`;
  return compact(e.value);
}

export function createProfile(deps: ProfileDeps) {
  let state: ProfileState | null = null;
  let current: GraphProfile | null = null;
  let loading = 0;

  /** The set of ISO3 codes a partner-of-country relation reaches, for point filtering. */
  function partners(): Set<string> {
    const out = new Set<string>();
    if (!current) return out;
    out.add(current.country.iso3);
    for (const l of current.layers) {
      for (const e of l.outbound) out.add(e.to_iso3);
      for (const e of l.inbound) out.add(e.from_iso3);
    }
    return out;
  }

  /**
   * Keep only arcs touching the profiled country, for the relationship layers.
   * Other layers pass through untouched: a profile narrows the arcs, it does
   * not blank the cables.
   */
  /**
   * A COUNTRY'S BIGGEST TIES, NOT EVERY TIE IT HAS.
   *
   * Germany alone has 118 inbound trade_partners edges (every other
   * reporter that happens to name Germany in ITS OWN top-5). Drawing all
   * of them was the whole "messy, can't tell what country this even is"
   * complaint -- a starburst of a hundred-plus lines converging on one
   * point carries no more information than the biggest dozen do, and
   * reads as noise instead of a picture. Sorted by whichever magnitude
   * prop the edge actually carries (checked in a fixed priority order,
   * since every relationship layer names its own), then capped. scene.ts
   * further splits this capped, pre-sorted list into an animated head and
   * a calm static tail -- see FLOW_ANIMATE_MAX there.
   */
  const MAP_EDGES_PER_LAYER = 30;
  const WEIGHT_KEYS = [
    "share_pct",
    "amount_usd",
    "tiv_musd",
    "capacity_mw",
    "capacity_mcm_per_day",
    "trade_usd",
    "air_value_usd",
    "agreement_pct",
    "usd_millions",
  ];
  function edgeWeight(props: Record<string, unknown> | undefined): number {
    if (!props) return 0;
    for (const k of WEIGHT_KEYS) {
      const v = Number(props[k]);
      if (Number.isFinite(v) && v > 0) return v;
    }
    return 0;
  }

  function filterRoutes<T extends { props?: Record<string, unknown> }>(
    routes: Map<string, T[]>,
    relationshipSources: string[],
  ): Map<string, T[]> {
    // A lite profile draws no arcs -- full stop. Without this check, a
    // relationship source that happened to already be visible (a prior
    // full profile's leftover state.visible, or one turned on directly
    // from the Layers panel) still got narrowed to whichever country a
    // lite click landed on and drawn, which is exactly "Connections is
    // off and arcs still appear when I click".
    if (!state || state.mode !== "full") return routes;
    const iso3 = state.iso3;
    const removed = new Set(current?.excluded ?? []);
    const closed = new Set(current?.closed ?? []);
    const out = new Map<string, T[]>();
    for (const [src, list] of routes) {
      if (!relationshipSources.includes(src)) {
        out.set(src, list);
        continue;
      }
      const kept = list.filter((r) => {
        const from = String(r.props?.from ?? "");
        const to = String(r.props?.to ?? "");
        if (from !== iso3 && to !== iso3) return false;
        const other = from === iso3 ? to : from;
        if (removed.has(other)) return false;
        const id = String((r as { id?: string }).id ?? "");
        return !closed.has(`${src}:${id}`);
      });
      kept.sort((a, b) => edgeWeight(b.props) - edgeWeight(a.props));
      out.set(src, kept.slice(0, MAP_EDGES_PER_LAYER));
    }
    return out;
  }

  /** Keep the profiled country's own mark and its partners' marks. */
  function filterPoints<T extends { props?: Record<string, unknown> }>(
    data: Map<string, T[]>,
    relationshipSources: string[],
  ): Map<string, T[]> {
    if (!state || state.mode !== "full") return data;
    const keep = partners();
    for (const x of current?.excluded ?? []) keep.delete(x);
    const out = new Map<string, T[]>();
    for (const [src, list] of data) {
      if (!relationshipSources.includes(src)) {
        out.set(src, list);
        continue;
      }
      out.set(
        src,
        list.filter((p) => {
          const iso = String(p.props?.iso3 ?? p.props?.to ?? "");
          return keep.has(iso);
        }),
      );
    }
    return out;
  }

  /**
   * A bar reads faster than a number, same reason a chord diagram's ribbon
   * width tells a trade story faster than a table — see the research this
   * page's arcs are also built on. share_pct when the layer publishes one
   * (already 0-100); otherwise the edge's own value against the biggest in
   * its list, so the bar is always relative to what is actually on screen.
   */
  function edgeRow(e: GraphEdge, side: "out" | "in", maxValue: number): string {
    const other = side === "out" ? e.to : e.from;
    const otherISO = side === "out" ? e.to_iso3 : e.from_iso3;
    const share = e.share_pct ? `${e.share_pct.toFixed(1)}%` : "";
    const barPct = Math.max(0, Math.min(100, e.share_pct ?? (maxValue > 0 ? (e.value / maxValue) * 100 : 0)));
    const after =
      e.removed
        ? `<span class="pf-removed">removed</span>`
        : e.share_after_pct && e.share_after_pct !== e.share_pct
          ? `<span class="pf-after">→ ${e.share_after_pct.toFixed(1)}%</span>`
          : "";
    const detail = [e.year, money(e), String(e.props?.direction ?? e.props?.alliance_type ?? e.props?.status ?? "")]
      .filter(Boolean)
      .join(" · ");
    return `<li class="pf-edge${e.removed ? " is-removed" : ""}">
      <button type="button" class="pf-partner" data-profile="${esc(otherISO)}" title="Open ${esc(other)}">${esc(other)}</button>
      <span class="pf-bar"><i style="width:${barPct.toFixed(1)}%"></i></span>
      <span class="pf-share">${share} ${after}</span>
      <span class="pf-detail">${esc(detail)}</span>
      <button type="button" class="pf-cut" data-exclude="${esc(otherISO)}" aria-label="What if ${esc(other)} is removed" title="Remove ${esc(other)} from every layer">${icon("x")}</button>
    </li>`;
  }

  /**
   * The single fact a layer full of rows exists to answer: who is at the
   * top, and by how much. Built from the layer's own top-ranked edge
   * (already sorted server-side) rather than restated as prose elsewhere,
   * so it can never drift out of sync with the list underneath it.
   */
  function headline(l: GraphLayer): string {
    const side = l.outbound.length ? "out" : l.inbound.length ? "in" : null;
    if (!side) return "";
    const top = (side === "out" ? l.outbound : l.inbound)[0];
    if (!top) return "";
    const name = side === "out" ? top.to : top.from;
    const verb = side === "out" ? "Most goes to" : "Most comes from";
    const amount = money(top);
    const pct = top.share_pct ? ` — ${top.share_pct.toFixed(0)}% of the total` : "";
    if (!amount && !pct) return `${verb} <b>${esc(name)}</b>.`;
    return `${verb} <b>${esc(name)}</b>${amount ? `, ${amount}` : ""}${pct}.`;
  }

  function layerBlock(l: GraphLayer, countryName: string): string {
    const sym = SYMBOLS[l.source];
    const color = sym?.color ? `rgb(${sym.color.join(",")})` : "currentColor";
    const moved = l.band_after && l.band_after !== l.band;
    const band = l.band
      ? `<span class="pf-band${moved ? " moved" : ""}">${esc(BAND_WORDS[l.band] ?? l.band)}${
          moved ? ` ${icon("arrow-right")} <b>${esc(BAND_WORDS[l.band_after!] ?? l.band_after)}</b>` : ""
        }</span>`
      : "";
    const plain = LAYER_PLAIN[l.source] ? `<p class="pf-plain">${esc(LAYER_PLAIN[l.source])}</p>` : "";
    const head = headline(l);
    const cov = l.coverage_pct
      ? `<small class="pf-cov">based on the ${l.outbound.length + l.inbound.length} biggest reported — about ${l.coverage_pct.toFixed(0)}% of the true total</small>`
      : "";
    const maxOut = l.outbound.reduce((m, e) => Math.max(m, e.value ?? 0), 0);
    const maxIn = l.inbound.reduce((m, e) => Math.max(m, e.value ?? 0), 0);
    const out = l.outbound.length
      ? `<h4>${esc(countryName)} → others <span>${l.outbound.length}</span></h4><ul class="pf-edges">${l.outbound.slice(0, 12).map((e) => edgeRow(e, "out", maxOut)).join("")}</ul>`
      : "";
    const inn = l.inbound.length
      ? `<h4>Others → ${esc(countryName)} <span>${l.inbound.length}</span></h4><ul class="pf-edges">${l.inbound.slice(0, 12).map((e) => edgeRow(e, "in", maxIn)).join("")}</ul>`
      : "";
    return `<section class="pf-layer" style="--pf:${color}">
      <header><i></i><h3>${esc(l.label)}</h3>${band}</header>
      ${plain}
      ${head ? `<p class="pf-headline">${head}</p>` : ""}
      ${cov}
      ${out}${inn}
    </section>`;
  }

  /**
   * A quick "what does this country's relationship mix look like" picture
   * — edge count per layer, biggest first, as bars. This is the chart a
   * reader actually wants before drilling into any one category: which two
   * or three relations dominate, at a glance, no scrolling required.
   */
  function categoryChart(layers: GraphLayer[], title: string): string {
    if (!layers.length) return "";
    const rows = layers
      .map((l) => ({ l, count: l.outbound.length + l.inbound.length }))
      .filter((r) => r.count > 0)
      .sort((a, b) => b.count - a.count);
    if (!rows.length) return "";
    const max = rows[0].count;
    return `<div class="pf-chart">
      <div class="pf-chart-title">${esc(title)}</div>
      ${rows
        .map(({ l, count }) => {
          const sym = SYMBOLS[l.source];
          const dot = sym?.color ? `rgb(${sym.color.join(",")})` : "currentColor";
          const pct = max > 0 ? (count / max) * 100 : 0;
          return `<div class="pf-chart-row" style="--pf:${dot}">
            <span class="pf-chart-label">${esc(l.label)}</span>
            <span class="pf-chart-bar"><i style="width:${pct.toFixed(1)}%"></i></span>
            <span class="pf-chart-count">${count}</span>
          </div>`;
        })
        .join("")}
    </div>`;
  }

  /**
   * The stats-only card: what a country IS, no relationship data drawn on
   * the map. This is the direct answer to "profile shouldn't show arcs by
   * default" — a click or a search lands here unless Connections is on,
   * and the map's own layer set is left exactly as the user had it.
   */
  function renderLite() {
    if (!state) return;
    const c = current?.country ?? state.country;
    const stats = current
      ? `<p class="pf-stat">${current.edges} relationship${current.edges === 1 ? "" : "s"} tracked across ${current.layers.length} categor${current.layers.length === 1 ? "y" : "ies"}.</p>`
      : `<p class="pf-stat">Loading…</p>`;
    const chart = current ? categoryChart(current.layers, "Relationships by category") : "";
    deps.inspect(`<div class="pf pf-lite">
      <div class="pf-head">
        <span class="eyebrow">COUNTRY</span>
        <h2>${esc(c?.name ?? state.iso3)} <small>${esc(c?.iso3 ?? state.iso3)}</small></h2>
        <p>${esc([c?.capital, c?.region, c?.income].filter(Boolean).join(" · "))}</p>
        ${stats}
        <div class="pf-actions">
          <button type="button" class="button button-subtle" data-profile-fly>${icon("globe")}Centre map</button>
          <button type="button" class="button button-subtle" data-profile-close>${icon("x")}Close</button>
        </div>
      </div>
      ${chart}
      <button type="button" class="button button-primary pf-show-connections" data-show-connections>${icon("share")}Show connections on the map</button>
    </div>`);
  }

  function render() {
    if (!state) return;
    if (state.mode === "lite") {
      renderLite();
      return;
    }
    if (!current) {
      const c = state.country;
      deps.inspect(`<div class="pf"><div class="pf-head">
        <span class="eyebrow">COUNTRY PROFILE</span>
        <h2>${esc(c?.name ?? state.iso3)} <small>${esc(c?.iso3 ?? state.iso3)}</small></h2>
        ${c ? `<p>${esc([c.capital, c.region, c.income].filter(Boolean).join(" · "))}</p>` : ""}
        <p>Loading relationships…</p>
      </div></div>`);
      return;
    }
    const c: Country = current.country;
    const excluded = current.excluded ?? [];
    const chips = excluded.length
      ? `<div class="pf-whatif"><span class="eyebrow">WHAT IF · REMOVED</span>${excluded
          .map((x) => `<button type="button" class="pf-chip" data-restore="${esc(x)}" title="Put ${esc(x)} back">${esc(x)} ${icon("x")}</button>`)
          .join("")}<button type="button" class="text-button" data-restore="*">Reset</button></div>`
      : `<p class="pf-hint">Curious what happens if a partner disappears? Click the ${icon("x")} beside any name below to remove it and see what changes.</p>`;
    // No per-layer toggle row here any more -- it was still "a lot of
    // cards" even with a count stapled on each one, and this country
    // already has both a legend (the floating flow/bond/conflict + colour
    // key on the globe itself, via profile.layers() below) and its stats
    // (this chart) without repeating either as a wall of buttons. Turning
    // one layer off for just this country, if wanted, is still the main
    // Layers panel's job -- one control surface for that, not two.
    const chart = categoryChart(current.layers, "By category");
    const layers = current.layers.length
      ? current.layers.map((l) => layerBlock(l, c.name)).join("")
      : `<p class="pf-empty">No relationship layer has an edge for ${esc(c.name)} yet. Layers fill in as their sources finish loading.</p>`;
    deps.inspect(`<div class="pf">
      <div class="pf-head">
        <span class="eyebrow">COUNTRY PROFILE</span>
        <h2>${esc(c.name)} <small>${esc(c.iso3)}</small></h2>
        <p>${esc([c.capital, c.region, c.income].filter(Boolean).join(" · "))} · ${current.edges} relationship${current.edges === 1 ? "" : "s"}</p>
        <div class="pf-actions">
          <button type="button" class="button button-subtle" data-profile-fly>${icon("globe")}Centre map</button>
          <button type="button" class="button button-subtle" data-profile-close>${icon("x")}Close profile</button>
        </div>
      </div>
      ${chart}
      ${chips}
      ${layers}
      <p class="pf-note">${esc(current.note)}</p>
    </div>`);
  }

  async function load() {
    if (!state) return;
    const my = ++loading;
    try {
      const p = await getGraph(state.iso3, { exclude: state.exclude, close: state.close });
      if (my !== loading || !state) return;
      current = p;
      render();
      deps.redraw();
    } catch (err) {
      if (my !== loading) return;
      deps.notify(`Profile unavailable: ${(err as Error).message}`);
      if (!current) close();
    }
  }

  function open(iso3: string, relationshipSources: string[], full: boolean, fly: boolean, country?: Country) {
    const code = iso3.toUpperCase();
    if (state?.iso3 === code) return;
    // A full profile isolated the view to its relationship sources; going
    // straight from that into a lite one (a different country, or the
    // same trigger with Connections now off) must put that isolation back
    // first, or the old country's narrowed sources stay "on" in
    // state.visible with nothing left narrowing them to anyone in
    // particular -- every edge on those sources, for every country.
    const wasFull = state?.mode === "full";
    state = { iso3: code, exclude: [], close: [], mode: full ? "full" : "lite", country };
    current = null;
    render();
    // Lite mode never touches the visible layer set -- that is the whole
    // point of it existing: a click or a search answers "what is this
    // country" without silently turning on fifteen arc layers.
    if (full) deps.showLayers(relationshipSources);
    else if (wasFull) deps.restoreLayers();
    // The outline is its own fetch, independent of the graph: a slow or
    // failed graph load must never keep the country from being highlighted,
    // and vice versa. Drawn in both modes -- it is a highlight, not a
    // relationship arc, and confirms which country a click landed on.
    void getCountryBoundary(code)
      .then((b) => deps.showBoundary(b.rings))
      .catch(() => deps.showBoundary(null));
    // fly=false for a click on the globe itself: the camera is already
    // looking at the right place, or the user would not have been able to
    // click it -- flying anyway is the opposite of "instant". Search still
    // flies, since the camera could be looking anywhere.
    //
    // Flies from the ALREADY-KNOWN record, not current.country, when the
    // caller has one: waiting on /graph/{iso3} before the camera even
    // starts moving was the other half of "search feels laggy" -- that
    // fetch is the slow part (up to ~500ms for a heavily-connected
    // country), and lat/lon do not depend on it, they were in /countries
    // at startup. A partner-button click inside a profile has no such
    // record handy (an edge names a partner, not its coordinates), so
    // that path still waits on the fetch, exactly as before.
    if (fly && country?.lat) {
      deps.focus(country.lat, country.lon, 9_000_000);
      void load();
    } else {
      void load().then(() => {
        if (fly && current && current.country.lat) deps.focus(current.country.lat, current.country.lon, 9_000_000);
      });
    }
  }

  /** Switch the currently open profile from lite to full, without a refetch. */
  function showConnections() {
    if (!state || state.mode === "full") return;
    state.mode = "full";
    deps.showLayers(deps_sources);
    render();
    deps.redraw();
  }

  function close() {
    if (!state) return;
    state = null;
    current = null;
    loading++;
    deps.clearInspector();
    deps.showBoundary(null);
    deps.restoreLayers();
    deps.redraw();
  }

  function exclude(iso3: string) {
    if (!state || state.exclude.includes(iso3)) return;
    state.exclude.push(iso3);
    void load();
  }

  function restore(iso3: string) {
    if (!state) return;
    state.exclude = iso3 === "*" ? [] : state.exclude.filter((x) => x !== iso3);
    void load();
  }

  // Delegated clicks inside the inspector.
  document.addEventListener("click", (event) => {
    const el = (event.target as Element).closest<HTMLElement>(
      "[data-profile], [data-exclude], [data-restore], [data-profile-close], [data-profile-fly], [data-show-connections]",
    );
    if (!el) return;
    if (el.dataset.profile !== undefined && el.dataset.profile !== "") {
      event.preventDefault();
      // A partner button inside a full profile opens the partner the same
      // way; inside a lite card there are none, since no edges are shown.
      // Always flies -- a partner is usually off-screen, that is why it is
      // interesting.
      open(el.dataset.profile, deps_sources, state?.mode === "full", true);
    } else if (el.hasAttribute("data-show-connections")) {
      showConnections();
    } else if (el.dataset.exclude) {
      exclude(el.dataset.exclude);
    } else if (el.dataset.restore) {
      restore(el.dataset.restore);
    } else if (el.hasAttribute("data-profile-close")) {
      close();
    } else if (el.hasAttribute("data-profile-fly") && current?.country.lat) {
      deps.focus(current.country.lat, current.country.lon, 9_000_000);
    }
  });

  // The relationship sources are supplied by main.ts on first open and
  // remembered for the delegated partner buttons.
  let deps_sources: string[] = [];

  return {
    open(iso3: string, relationshipSources: string[], full: boolean, fly = true, country?: Country) {
      deps_sources = relationshipSources;
      open(iso3, relationshipSources, full, fly, country);
    },
    close,
    active: () => state?.iso3 ?? null,
    state: () => state,
    filterRoutes,
    filterPoints,
    /**
     * Which layers are ON right now, with their map colour — for the
     * floating colour key beside the flow/bond/conflict legend (main.ts's
     * updateKindLegend). null when there is nothing to key (no profile, or
     * the lite card, which draws no arcs at all).
     */
    layers(): { source: string; label: string; color: [number, number, number] | null }[] | null {
      if (!current || state?.mode !== "full") return null;
      return current.layers
        .filter((l) => deps.isLayerOn(l.source))
        .map((l) => ({ source: l.source, label: l.label, color: SYMBOLS[l.source]?.color ?? null }));
    },
  };
}
