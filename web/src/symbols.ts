import type { Point } from "./api";

/**
 * Which icon represents each thing, how big it is, and what colour.
 *
 * WHY LINE ICONS AGAIN, AFTER THE EMOJI DETOUR
 * Six attempts at icons died against deck.gl issue #9554 — IconLayer simply does
 * not render on GlobeView — and the emoji fallback through TextLayer failed too.
 * Cesium's BillboardCollection has neither problem: it takes an image (a canvas,
 * in our case) per marker and draws the whole collection with WebGL instancing.
 * So the Lucide icons come back, and this file is once again about meaning
 * rather than about working around a renderer.
 *
 * SIZES ARE IN PIXELS, NOT METRES. Sizing in metres is what made markers fill
 * the screen when zoomed in — a 25 km radius is invisible at world zoom and
 * enormous at city zoom. Constant screen size is how FlightRadar24 behaves.
 */

export interface Symbol {
  /**
   * Shown when the page loads.
   *
   * The default view answers "what is happening right now": things that move
   * and things that are on fire, burning, shaking or spinning. Standing
   * infrastructure — cables, plants, airports, the volcano catalogue — is
   * context you ask for, not context you get. It is also most of the point
   * count, so this doubles as the load-time budget.
   */
  defaultOn?: boolean;
  /**
   * Render as plain points rather than icons.
   *
   * Icons are billboards, and billboards are the expensive primitive: more
   * memory, heavier shaders, and a full vertex-buffer rewrite whenever the
   * collection changes. Cesium's own guidance is to use PointPrimitive for
   * anything numerous, and it measures a large difference at scale.
   *
   * The trade is real — a dot says less than a flame — so this is set only
   * where the count makes icons unreadable anyway. Eleven thousand overlapping
   * flame glyphs is not a more informative picture than eleven thousand dots.
   */
  dense?: boolean;
  /** Lucide icon name — must exist in src/icons/ and in billboards.ts SVGS. */
  icon: string;
  /** On-screen size in pixels. */
  size: number;
  color: [number, number, number];
  label: string;
  /** Rotate to the object's heading (aircraft only). */
  rotates?: boolean;
}

export const SYMBOLS: Record<string, Symbol> = {
  adsb_military: {
    defaultOn: true,
    icon: "plane",
    size: 26,
    color: [34, 211, 238],
    label: "Military aircraft",
    rotates: true,
  },
  gfw_ais_gaps: {
    defaultOn: true,
    icon: "triangle-alert",
    size: 24,
    // Amber, not the disaster red — this is suspicious, not catastrophic.
    color: [252, 211, 77],
    label: "Vessels gone dark",
  },
  gfw_encounters: {
    defaultOn: true,
    icon: "circle-dot",
    size: 20,
    color: [196, 181, 253],
    label: "Encounters at sea",
  },
  ais_vessels: {
    defaultOn: true,
    dense: true,
    icon: "ship",
    size: 16,
    color: [125, 211, 252],
    label: "Vessels (AIS)",
  },
  satellites: {
    defaultOn: true,
    icon: "satellite",
    size: 26,
    color: [251, 191, 36],
    label: "Satellites",
  },
  rocket_launches: {
    icon: "rocket",
    size: 26,
    color: [167, 139, 250],
    label: "Launch pads",
  },
  tropical_cyclones: {
    defaultOn: true,
    icon: "tornado",
    size: 38,
    color: [244, 114, 182],
    label: "Cyclones",
  },
  gdacs_disasters: {
    defaultOn: true,
    icon: "triangle-alert",
    size: 26,
    color: [251, 146, 60],
    label: "Disasters",
  },
  nws_alerts: {
    defaultOn: true,
    icon: "cloud-lightning",
    size: 26,
    color: [250, 204, 21],
    label: "US weather alerts",
  },
  usgs_quakes: {
    defaultOn: true,
    icon: "circle-dot",
    size: 22,
    color: [248, 113, 113],
    label: "Earthquakes",
  },
  emsc_quakes: {
    defaultOn: true,
    icon: "circle-dot",
    size: 22,
    // Deliberately a different hue from USGS. The two feeds overlap on large
    // events, and seeing the same quake twice in the same colour reads as a
    // duplicate bug rather than as two agencies agreeing.
    color: [251, 146, 120],
    label: "Earthquakes (EMSC)",
  },
  gvp_volcanoes: {
    dense: true,
    icon: "mountain",
    size: 24,
    color: [239, 120, 90],
    label: "Volcanoes",
  },
  firms_fires: {
    defaultOn: true,
    dense: true,
    icon: "flame",
    size: 20,
    // Hotter hue than the NIFC incident layer. The two overlap over the western
    // US and must not read as one dataset: FIRMS is a satellite pixel that was
    // warm, NIFC is an incident someone has opened a ticket for.
    color: [255, 138, 60],
    label: "Active fires (global)",
  },
  nifc_wildfires: {
    defaultOn: true,
    icon: "flame",
    size: 26,
    color: [249, 115, 22],
    label: "Wildfires (US)",
  },
  usgs_volcano_alerts: {
    defaultOn: true,
    icon: "mountain",
    size: 30,
    color: [248, 113, 113],
    label: "Volcano alerts",
  },
  submarine_cables: {
    dense: true,
    icon: "cable",
    size: 20,
    color: [125, 211, 252],
    label: "Submarine cables",
  },
  power_plants: {
    dense: true,
    icon: "zap",
    size: 18,
    color: [250, 204, 21],
    label: "Power plants",
  },
  airports: {
    dense: true,
    icon: "tower-control",
    size: 18,
    color: [148, 163, 184],
    label: "Airports",
  },
  nasa_eonet: {
    defaultOn: true,
    icon: "flame",
    size: 26,
    color: [163, 230, 53],
    label: "Natural events",
  },
};

export const DEFAULT_SYMBOL: Symbol = {
  icon: "circle-dot",
  size: 20,
  color: [148, 163, 184],
  label: "Other",
};

/**
 * EONET bundles wildfires, volcanoes, icebergs and storms into one feed, so one
 * icon for all of them throws away most of the signal. Its categories are in the
 * props, so split per event — this is where much of "instantly know what it is"
 * comes from: one feed becoming several recognisable things.
 */
const EONET_MAP: Array<[RegExp, string, [number, number, number]]> = [
  [/wildfire|fire/i, "flame", [251, 146, 60]],
  [/volcano/i, "mountain", [239, 120, 90]],
  [/sea ?ice|iceberg|snow/i, "snowflake", [147, 214, 255]],
  [/storm|cyclone/i, "tornado", [244, 114, 182]],
  [/flood|water/i, "droplets", [96, 165, 250]],
  [/dust|haze|wind/i, "wind", [200, 190, 140]],
];

/**
 * Sub-types within a layer.
 *
 * A layer is rarely one kind of thing. AIS carries cargo ships, tankers,
 * trawlers, tugs and warships under one feed; a quake feed carries everything
 * from a tremor to a disaster. Collapsing those to one symbol throws away the
 * distinction that makes the layer worth looking at.
 *
 * Keyed on a property the SOURCE already provides, never inferred from the
 * label — see the volcano-alert join for why name matching is a trap.
 */
const SUBTYPES: Record<string, { prop: string; map: Record<string, Partial<Symbol>> }> = {
  ais_vessels: {
    prop: "ship_type",
    map: {
      cargo: { color: [125, 211, 252], label: "Cargo" },
      tanker: { color: [251, 146, 60], label: "Tanker" },
      fishing: { color: [134, 239, 172], label: "Fishing" },
      passenger: { color: [244, 114, 182], label: "Passenger" },
      tug: { color: [253, 224, 71], label: "Tug" },
      military: { color: [248, 113, 113], label: "Military" },
      "law enforcement": { color: [248, 113, 113], label: "Law enforcement" },
      "search and rescue": { color: [255, 255, 255], label: "Search and rescue" },
      "high-speed craft": { color: [167, 139, 250], label: "High-speed craft" },
      "port service": { color: [148, 163, 184], label: "Port service" },
      pleasure: { color: [196, 181, 253], label: "Pleasure craft" },
    },
  },
};

/** The sub-type breakdown for a layer, for the detail legend. */
export function subtypesFor(source: string): { prop: string; keys: string[] } | null {
  const st = SUBTYPES[source];
  return st ? { prop: st.prop, keys: Object.keys(st.map) } : null;
}

export function symbolFor(source: string, p?: Point): Symbol {
  const base = SYMBOLS[source] ?? DEFAULT_SYMBOL;

  const st = SUBTYPES[source];
  if (st && p) {
    const key = String(p.props?.[st.prop] ?? "");
    const hit = st.map[key];
    if (hit) return { ...base, ...hit };
  }

  if (source !== "nasa_eonet" || !p) return base;

  const cat = String(p.props?.category ?? p.props?.categories ?? p.label ?? "");
  for (const [re, icon, color] of EONET_MAP) {
    if (re.test(cat)) return { ...base, icon, color };
  }
  return base;
}

/** Size scaled by magnitude/intensity where the feed carries one. */
export function sizeFor(source: string, p: Point, base: number): number {
  if (source === "firms_fires") {
    const frp = Number(p.props?.frp ?? 0);
    // Log scale: FRP spans roughly 0.5 to 2,000 MW, so a linear ramp would make
    // every ordinary burn invisible next to one refinery flare.
    if (frp > 0) return Math.max(13, Math.min(40, base * (1 + Math.log10(frp) * 0.55)));
  }
  if (source === "usgs_quakes") {
    const m = Number(p.props?.magnitude ?? 0);
    if (Number.isFinite(m) && m > 0) {
      // Magnitude is logarithmic; a linear scale makes every quake look alike.
      return Math.max(14, Math.min(46, base * (m / 3.2) ** 1.7));
    }
  }
  if (source === "tropical_cyclones") {
    const kt = Number(p.props?.intensity_kt ?? 0);
    if (Number.isFinite(kt) && kt > 0) return Math.max(26, Math.min(58, base * (kt / 65)));
  }
  if (source === "gdacs_disasters") {
    const lvl = String(p.props?.alert_level ?? "").toLowerCase();
    if (lvl === "red") return base * 1.5;
    if (lvl === "orange") return base * 1.2;
  }
  return base;
}

/**
 * Colour override where a point carries severity.
 *
 * Quantised on purpose: every distinct colour is a separate rasterised icon in
 * Cesium's texture atlas, so a continuous gradient would mean one texture per
 * earthquake. Six magnitude buckets read the same and cost six textures.
 */
export function colorFor(
  source: string,
  p: Point,
  base: [number, number, number],
): [number, number, number] {
  if (source === "gdacs_disasters") {
    const lvl = String(p.props?.alert_level ?? "").toLowerCase();
    if (lvl === "red") return [239, 68, 68];
    if (lvl === "orange") return [251, 146, 60];
    if (lvl === "green") return [132, 204, 22];
  }
  if (source === "usgs_quakes") {
    const m = Number(p.props?.magnitude ?? 0);
    // 0..5 buckets over magnitude 2..6.
    const step = Math.max(0, Math.min(5, Math.round(((m - 2) / 4) * 5)));
    const t = step / 5;
    return [
      Math.round(250 - 10 * t),
      Math.round(180 - 120 * t),
      Math.round(150 - 100 * t),
    ];
  }
  if (source === "usgs_volcano_alerts") {
    // USGS aviation colour codes are the actual published severity scale, so
    // use them literally rather than inventing a palette.
    switch (String(p.props?.color_code ?? "").toUpperCase()) {
      case "RED":
        return [239, 68, 68];
      case "ORANGE":
        return [249, 115, 22];
      case "YELLOW":
        return [250, 204, 21];
      case "GREEN":
        return [132, 204, 22];
    }
  }
  if (source === "power_plants") {
    // Fuel type is the thing worth reading at a glance, and these are the
    // conventional cartographic associations rather than an arbitrary ramp.
    switch (String(p.props?.fuel ?? "").toLowerCase()) {
      case "nuclear":
        return [167, 139, 250];
      case "coal":
        return [120, 113, 108];
      case "gas":
      case "oil":
      case "petcoke":
        return [251, 146, 60];
      case "hydro":
      case "wave and tidal":
        return [56, 189, 248];
      case "solar":
        return [250, 204, 21];
      case "wind":
        return [125, 211, 252];
      case "geothermal":
        return [248, 113, 113];
      case "biomass":
      case "waste":
        return [132, 204, 22];
    }
  }
  if (source === "nifc_wildfires") {
    // Containment, not size: a 90%-contained megafire is a different situation
    // from an uncontained one of the same acreage.
    const c = Number(p.props?.contained ?? 0);
    if (c >= 90) return [161, 98, 7];
    if (c >= 50) return [217, 119, 6];
    return [249, 115, 22];
  }
  if (source === "nws_alerts") {
    const sev = String(p.props?.severity ?? "").toLowerCase();
    if (sev === "extreme") return [239, 68, 68];
    if (sev === "severe") return [251, 146, 60];
  }
  return base;
}

/* -------------------------------------------------------------- decluttering */

/**
 * Camera-distance bands, in metres, past which a marker stops being drawn.
 *
 * WHY DRAWING EVERYTHING AT EVERY ZOOM IS WRONG
 * 954 markers on a whole-globe view is not a map of the world, it is a texture.
 * Europe and the continental US become solid blobs and the three cyclones —
 * the only things on screen anyone would act on — are buried under 200 routine
 * M2.5 earthquakes. Zoom Earth, FlightRadar24 and Windy all do the same thing
 * instead: the further out you are, the higher the bar for being drawn.
 *
 * Cesium enforces this per billboard through `distanceDisplayCondition`, so it
 * costs one property at build time and nothing per frame — no zoom listeners, no
 * rebuilding the scene when the camera moves.
 *
 * The numbers are camera-to-marker distances, not zoom levels:
 *   ALWAYS       beyond the maximum zoom-out, so effectively never hidden
 *   CONTINENTAL  about the point where one continent fills the view
 *   REGIONAL     a large country
 *   LOCAL        a metro area
 */
export const RANGE = {
  ALWAYS: 6e7,
  CONTINENTAL: 1.4e7,
  REGIONAL: 4e6,
  LOCAL: 1.2e6,
} as const;

/**
 * How far out a point stays worth drawing.
 *
 * The rule is significance, not source: a magnitude 6.2 quake is visible from
 * orbit and a 2.4 needs you to be looking at the region already. This is the
 * only place that judgement lives.
 */
export function rangeFor(source: string, p: Point): number {
  switch (source) {
    case "tropical_cyclones":
      // Three of them, and they are the headline. Always.
      return RANGE.ALWAYS;

    case "usgs_quakes": {
      const m = Number(p.props?.magnitude ?? 0);
      if (m >= 5.5) return RANGE.ALWAYS;
      if (m >= 4.5) return RANGE.CONTINENTAL;
      if (m >= 3.0) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "emsc_quakes": {
      // Same magnitude thresholds as USGS — the rule is significance, not who
      // reported it.
      const m = Number(p.props?.magnitude ?? 0);
      if (m >= 5.5) return RANGE.ALWAYS;
      if (m >= 4.5) return RANGE.CONTINENTAL;
      if (m >= 3.0) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "usgs_volcano_alerts":
      // A handful at a time, and every one of them is news. Always visible.
      return RANGE.ALWAYS;

    case "nifc_wildfires": {
      // Acreage spans five orders of magnitude — a 578,000-acre complex and a
      // quarter-acre spot fire are both "a wildfire" and only one is visible
      // from orbit.
      const a = Number(p.props?.acres ?? 0);
      if (a >= 100000) return RANGE.ALWAYS;
      if (a >= 10000) return RANGE.CONTINENTAL;
      if (a >= 500) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "power_plants": {
      // Nuclear at any size, then by capacity. A 3 GW station is a landmark; a
      // 500 MW gas peaker is something you notice once you are looking.
      if (String(p.props?.fuel ?? "").toLowerCase() === "nuclear") return RANGE.REGIONAL;
      const mw = Number(p.props?.capacity_mw ?? 0);
      if (mw >= 3000) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "airports":
    case "submarine_cables":
      // Standing infrastructure: context once you are looking somewhere, never
      // a headline.
      return RANGE.LOCAL;

    case "gfw_ais_gaps":
      // GFW's own judgement that the silence was deliberate is the whole
      // signal. A gap in a genuine coverage hole is housekeeping; a vessel
      // switching off where reception was known good is the story.
      return p.props?.intentional === true ? RANGE.ALWAYS : RANGE.REGIONAL;

    case "gfw_encounters":
      return p.props?.potential_risk === true ? RANGE.CONTINENTAL : RANGE.REGIONAL;

    case "firms_fires": {
      /**
       * FRP — fire radiative power, in megawatts — is the only honest way to
       * rank 11,000 thermal anomalies. Most of them are agricultural burns of a
       * few megawatts that nobody would call news; the tail is genuine.
       */
      const frp = Number(p.props?.frp ?? 0);
      if (frp >= 100) return RANGE.ALWAYS;
      if (frp >= 25) return RANGE.CONTINENTAL;
      if (frp >= 5) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "gvp_volcanoes":
      /**
       * REGIONAL, NOT ALWAYS — and this is the case that justifies the whole
       * tiering scheme.
       *
       * 1,214 volcanoes is more markers than every other feed combined. Drawn at
       * world zoom they trace the Ring of Fire as a solid band and bury the
       * handful of things that are actually happening right now. A dormant
       * volcano is context you want when you are already looking at Indonesia,
       * not a headline.
       */
      return RANGE.REGIONAL;

    case "gdacs_disasters": {
      const lvl = String(p.props?.alert_level ?? "").toLowerCase();
      if (lvl === "red" || lvl === "orange") return RANGE.ALWAYS;
      return RANGE.CONTINENTAL;
    }

    case "nws_alerts": {
      const sev = String(p.props?.severity ?? "").toLowerCase();
      if (sev === "extreme" || sev === "severe") return RANGE.ALWAYS;
      return RANGE.CONTINENTAL;
    }

    case "nasa_eonet": {
      // Volcanoes, icebergs and severe storms are rare and globally notable.
      // Wildfires are most of this feed and cluster heavily.
      const cat = String(p.props?.category ?? p.props?.categories ?? p.label ?? "");
      if (/volcano|iceberg|sea ?ice|storm|cyclone/i.test(cat)) return RANGE.ALWAYS;
      return RANGE.CONTINENTAL;
    }

    case "satellites":
      // The orbital shell IS the world view. Never thin it.
      return RANGE.ALWAYS;

    case "adsb_military":
      // Only ~70 worldwide, and they are the reason people open this.
      return RANGE.ALWAYS;

    case "rocket_launches":
      // Static infrastructure, and it piles up on a handful of capes.
      return RANGE.CONTINENTAL;

    default:
      return RANGE.CONTINENTAL;
  }
}
