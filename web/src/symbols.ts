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

/**
 * THE CATEGORIES, in the order the panel shows them.
 *
 * Twenty-seven layers in one flat list is already a wall; the target is far
 * more, across air, sea, space, hazards, conflict, infrastructure, cyber,
 * economy and news. A viewer asking "what is happening at sea" should open one
 * heading, not scan for the vessel icon among forty rows. Every symbol names
 * its group; a group with no layers is simply not drawn, so adding the first
 * cyber source adds the heading with it.
 */
export type Group =
  | "air"
  | "sea"
  | "space"
  | "hazards"
  | "conflict"
  | "humanitarian"
  | "infrastructure"
  | "cyber"
  | "economy"
  | "news";

/** True for layers that draw as a strip of gauges rather than as marks. */
export function isGaugeSource(source: string): boolean {
  return SYMBOLS[source]?.gauges === true;
}

/**
 * True for layers whose empty store is normal rather than a symptom.
 *
 * Gauges publish values, not points, so their point count is zero forever by
 * construction; an on-demand layer is only fetched for a region somebody is
 * looking at. Both would otherwise trip the silent-failure badge on every
 * single poll and teach a reader to ignore it.
 */
export function expectsNoPoints(source: string): boolean {
  const sym = SYMBOLS[source];
  return sym?.gauges === true || sym?.onDemand === true;
}

export const GROUPS: Array<{ id: Group; label: string }> = [
  { id: "hazards", label: "Hazards & weather" },
  { id: "conflict", label: "Conflict & security" },
  { id: "humanitarian", label: "Health & humanitarian" },
  { id: "air", label: "Air" },
  { id: "sea", label: "Sea" },
  { id: "space", label: "Space" },
  { id: "infrastructure", label: "Infrastructure" },
  { id: "cyber", label: "Cyber" },
  { id: "economy", label: "Economy" },
  { id: "news", label: "News & social" },
];

export interface Symbol {
  /** Which heading of the layer panel this belongs under. */
  group: Group;
  /**
   * The source is GAUGES, not marks: values with no place, read on the desk
   * beside the map and never drawn on the globe or listed as a layer. Its
   * feed returns no points; its elements carry the gauges.
   */
  gauges?: boolean;
  /** Tab name on the desk, for gauge sources. */
  desk?: string;
  /**
   * The layer is fetched for a REGION when somebody looks at one, never
   * polled for the world.
   *
   * It matters to the health readout rather than to drawing. A feed that
   * answers with nothing for poll after poll is normally a broken feed — that
   * is the whole reason the store counts empty polls — but an on-demand layer
   * is EXPECTED to sit at zero indefinitely, because its scheduled poll has no
   * region to ask about. Badging it "quiet" would put a permanent warning on
   * the one layer that is behaving exactly as designed, and a warning that is
   * always on is a warning nobody reads.
   */
  onDemand?: boolean;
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
   * The property a layer is categorised by out of the box.
   *
   * Without this, every layer opened on "severity (default)" and the viewer had
   * to guess which property was worth colouring by before seeing any categories
   * at all. The layer knows its own answer; asking the viewer to find it was
   * making a discoverable feature undiscoverable.
   */
  categoryProp?: string;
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
  adsb_civil: {
    group: "air",
    categoryProp: "origin_country",
    // OFF BY DEFAULT. Seven thousand airliners flying their timetable is
    // the definition of ambient: it is the same picture every day, and it
    // buries the military traffic next door, which is the part that means
    // something.
    defaultOn: false,
    icon: "plane",
    rotates: true,
    size: 20,
    // Cooler and dimmer than the military layer. The two overlap in the same
    // airspace and must not read as one feed — a military transport and an
    // airliner are different answers to different questions.
    color: [148, 197, 224],
    label: "Aircraft (civil)",
  },
  adsb_military: {
    group: "air",
    defaultOn: true,
    icon: "plane",
    size: 26,
    color: [34, 211, 238],
    label: "Military aircraft",
    rotates: true,
  },
  gfw_ais_gaps: {
    group: "sea",
    categoryProp: "flag",
    // OFF BY DEFAULT, for the same reason as encounters beside it: this is
    // history to be interrogated, not a thing happening now.
    defaultOn: false,
    // A vessel that stopped transmitting. A warning triangle said "something is
    // wrong here" — true of half the layers on this globe. A struck-through
    // signal says WHAT is wrong, which is the whole content of the event.
    icon: "vessel-dark",
    rotates: false,
    size: 24,
    // Amber, not the disaster red — this is suspicious, not catastrophic.
    color: [252, 211, 77],
    label: "Vessels gone dark",
  },
  gfw_encounters: {
    group: "sea",
    categoryProp: "encounter_type",
    // OFF BY DEFAULT. A six-hourly analysis of meetings that already
    // happened is an investigative layer, not a live one.
    defaultOn: false,
    // Two vessels meeting. A dot cannot say "two of something came together";
    // opposed arrows can.
    icon: "vessel-pair",
    size: 20,
    color: [196, 181, 253],
    label: "Encounters at sea",
  },
  ports: {
    group: "sea",
    categoryProp: "size",
    icon: "anchor",
    size: 20,
    color: [125, 211, 252],
    label: "Ports (World Port Index)",
  },
  buoys: {
    group: "sea",
    categoryProp: "sea_state",
    dense: true,
    icon: "waves",
    size: 18,
    color: [56, 189, 248],
    label: "Sea conditions (buoys)",
  },
  ais_vessels: {
    group: "sea",
    categoryProp: "ship_type",
    defaultOn: true,
    // NOT dense any more. Ten thousand identical dots is a scatter plot of
    // where AIS receivers are, not a picture of shipping — and it threw away
    // the type and heading that make a vessel legible. Icons cost more, and the
    // per-source rebuild plus the range tiering below is what pays for them.
    icon: "vessel",
    rotates: true,
    size: 17,
    color: [125, 211, 252],
    label: "Vessels (AIS)",
  },
  satellites: {
    group: "space",
    categoryProp: "constellation",
    defaultOn: true,
    // NOT dense. These were points, because a satellite icon was ruinous at
    // 12,000 when the whole collection was REBUILT EVERY TEN SECONDS as
    // positions advanced. That rebuild is gone — elements change every six
    // hours and positions are written in place — so the reason is gone with it.
    //
    // What points cost instead was consistency: the detail view has always
    // drawn icons, so the same object was a dot on the globe and a satellite
    // when you asked to see the layer properly. See setOrbits in scene.ts —
    // this layer does not go through the dense/points path at all.
    icon: "satellite",
    size: 26,
    color: [251, 191, 36],
    label: "Satellites",
  },
  reentries: {
    group: "space",
    categoryProp: "status",
    defaultOn: true,
    icon: "meteor",
    size: 28,
    color: [251, 146, 60],
    label: "Re-entries (Space-Track)",
  },
  rocket_launches: {
    group: "space",
    icon: "rocket",
    size: 26,
    color: [167, 139, 250],
    label: "Launch pads",
  },
  satnogs_stations: {
    group: "space",
    // The other half of the satellite layer: where on the ground somebody
    // can HEAR one. Categorised by status because 3,900 of the 4,300
    // registered stations are offline — the online three hundred are the
    // network as it actually exists.
    categoryProp: "status",
    dense: true,
    icon: "satellite-dish",
    size: 14,
    color: [45, 212, 191],
    label: "SatNOGS ground stations",
  },
  tropical_cyclones: {
    group: "hazards",
    defaultOn: true,
    icon: "tornado",
    size: 38,
    color: [244, 114, 182],
    label: "Cyclones",
  },
  aurora: {
    group: "space",
    defaultOn: true,
    categoryProp: "hemisphere",
    dense: true,
    icon: "snowflake",
    size: 14,
    // Aurora green, because that is what it looks like.
    color: [110, 231, 183],
    label: "Aurora forecast",
  },
  datacenters: {
    group: "infrastructure",
    categoryProp: "country",
    dense: true,
    icon: "circle-dot",
    size: 16,
    color: [129, 140, 248],
    label: "Datacenters",
  },
  dams: {
    group: "infrastructure",
    categoryProp: "country",
    dense: true,
    icon: "droplets",
    size: 16,
    color: [96, 165, 250],
    label: "Dams",
  },
  emissions: {
    group: "infrastructure",
    categoryProp: "sector",
    icon: "factory",
    size: 22,
    // Smoke grey, warmed. This is not a fire; it is a chimney.
    color: [203, 166, 132],
    label: "Emissions",
  },
  internet_outages: {
    group: "infrastructure",
    categoryProp: "cause",
    defaultOn: true,
    icon: "wifi-off",
    size: 28,
    color: [248, 113, 113],
    label: "Internet outages",
  },
  eu_weather_alerts: {
    group: "hazards",
    categoryProp: "level",
    defaultOn: true,
    icon: "cloud-lightning",
    size: 26,
    color: [250, 204, 21],
    label: "EU weather alerts",
  },
  gps_interference: {
    group: "conflict",
    categoryProp: "level",
    defaultOn: true,
    icon: "satellite-dish",
    size: 28,
    color: [251, 146, 60],
    label: "GPS interference",
  },
  ukraine_air_alerts: {
    group: "conflict",
    categoryProp: "threat",
    defaultOn: true,
    icon: "triangle-alert",
    size: 26,
    color: [239, 68, 68],
    label: "Ukraine air-raid alerts",
  },
  disease_outbreaks: {
    group: "humanitarian",
    categoryProp: "disease",
    defaultOn: true,
    icon: "biohazard",
    size: 30,
    color: [163, 230, 53],
    label: "Disease outbreaks",
  },
  displacement_events: {
    group: "humanitarian",
    // Events, not stocks: each mark is a reported movement in the last 180
    // days, at the place it happened. The UNHCR layer beside this one is
    // the annual count of people a country hosts; this is what moved them.
    categoryProp: "displacement_type",
    defaultOn: true,
    icon: "users",
    size: 24,
    color: [251, 146, 60],
    label: "Displacement events (IDMC)",
  },
  migrant_stock: {
    group: "humanitarian",
    // Origin → destination corridors from the UN's bilateral stock table.
    // Stock, not flow: people living abroad, not people moving this year.
    categoryProp: "migration_role",
    icon: "users",
    size: 18,
    color: [250, 204, 21],
    label: "Migrant stock corridors (UN DESA)",
  },
  displacement: {
    group: "humanitarian",
    categoryProp: "country",
    icon: "users",
    size: 24,
    color: [251, 191, 36],
    label: "Displaced people",
  },
  grid: {
    group: "infrastructure",
    categoryProp: "zone",
    defaultOn: true,
    icon: "plug",
    size: 26,
    color: [163, 230, 53],
    label: "Electricity grid (ENTSO-E)",
  },
  traffic_cameras: {
    group: "infrastructure",
    categoryProp: "operator",
    dense: true,
    icon: "video",
    size: 16,
    color: [148, 163, 184],
    label: "Traffic cameras (official)",
  },
  news_events: {
    group: "news",
    categoryProp: "kind",
    defaultOn: true,
    icon: "newspaper",
    size: 20,
    color: [226, 232, 240],
    label: "News events (GDELT, machine-coded)",
  },
  headlines: {
    group: "news",
    gauges: true,
    desk: "Headlines",
    defaultOn: true,
    icon: "newspaper",
    size: 20,
    color: [226, 232, 240],
    label: "Headlines",
  },
  macro: {
    group: "economy",
    gauges: true,
    desk: "Macro",
    defaultOn: true,
    icon: "chart",
    size: 20,
    color: [134, 239, 172],
    label: "US macro (FRED)",
  },
  markets: {
    group: "economy",
    gauges: true,
    desk: "Markets",
    defaultOn: true,
    icon: "chart",
    size: 20,
    color: [134, 239, 172],
    label: "Markets",
  },
  prediction_markets: {
    group: "economy",
    gauges: true,
    desk: "Odds",
    defaultOn: true,
    icon: "chart",
    size: 20,
    color: [253, 224, 71],
    label: "Geopolitical odds (Polymarket)",
  },
  malware_c2: {
    group: "cyber",
    categoryProp: "threat",
    dense: true,
    icon: "bug",
    size: 16,
    color: [239, 68, 68],
    label: "Malware C2 servers (ThreatFox)",
  },
  ransomware: {
    group: "cyber",
    categoryProp: "country",
    defaultOn: true,
    icon: "lock",
    size: 24,
    color: [248, 113, 113],
    label: "Ransomware victims (7 days)",
  },
  bgp_hijacks: {
    group: "cyber",
    categoryProp: "level",
    defaultOn: true,
    icon: "route",
    size: 26,
    color: [248, 113, 113],
    label: "BGP hijacks",
  },
  rogue_netblocks: {
    group: "cyber",
    categoryProp: "country",
    dense: true,
    icon: "shield-alert",
    size: 16,
    color: [251, 146, 60],
    label: "Rogue netblocks (Spamhaus DROP)",
  },
  ripe_atlas: {
    group: "cyber",
    // Anchors are the network's own reference points; ordinary probes are
    // the mesh around them. Either way, absence is the finding — a country
    // with one probe is dark to independent measurement.
    categoryProp: "kind",
    dense: true,
    icon: "wifi-off",
    size: 14,
    color: [125, 211, 252],
    label: "RIPE Atlas probes",
  },
  tor_exits: {
    group: "cyber",
    categoryProp: "country",
    dense: true,
    icon: "eye-off",
    size: 16,
    color: [167, 139, 250],
    label: "Tor exit nodes",
  },
  arms_transfers: {
    group: "conflict",
    // Supplier → recipient arcs over ten years of deliveries; the recipient's
    // mark carries whether one supplier could cut it off.
    categoryProp: "dependence_band",
    icon: "shield-alert",
    size: 20,
    color: [251, 146, 60],
    label: "Arms transfers (SIPRI)",
  },
  alliances: {
    group: "conflict",
    // Formal treaty dyads, capital to capital. NATO is many bilateral arcs,
    // which is the honest picture: a treaty binds pairs.
    categoryProp: "alliance_band",
    icon: "shield-alert",
    size: 18,
    color: [129, 140, 248],
    label: "Military alliances",
  },
  conflict_dyads: {
    group: "conflict",
    // Latest year per state-vs-state dyad. War intensity is the headline;
    // an active-but-minor dyad is context; a historical one is reference.
    categoryProp: "conflict_band",
    defaultOn: true,
    icon: "shield-alert",
    size: 20,
    color: [239, 68, 68],
    label: "Conflict dyads (UCDP)",
  },
  diplomatic_missions: {
    group: "conflict",
    // One arc per embassy/consulate post. A sender with 5 posts in one host
    // draws 5 arcs — the source's own grain, not a summary.
    categoryProp: "reach_band",
    icon: "route",
    size: 14,
    color: [56, 189, 248],
    label: "Diplomatic missions (Lowy)",
  },
  fdi_positions: {
    group: "economy",
    // Top-5 inward investors and outward destinations per reporter. Arrow
    // is always the direction capital moved, investor to host.
    categoryProp: "dependence_band",
    icon: "chart",
    size: 18,
    color: [234, 179, 8],
    label: "FDI positions (IMF DIP)",
  },
  remittance_corridors: {
    group: "humanitarian",
    // Sender to receiver, World Bank/KNOMAD's bilateral matrix — modelled,
    // not observed, and frozen at its 2021 vintage since KNOMAD closed.
    categoryProp: "dependence_band",
    icon: "users",
    size: 18,
    color: [250, 204, 21],
    label: "Remittance corridors (World Bank)",
  },
  un_votes: {
    group: "conflict",
    // Top-5 closest, bottom-5 most-opposed UNGA voting partners per state,
    // latest session. High agreement is often bloc co-voting, not bilateral
    // closeness — the tooltip says which states, not why.
    categoryProp: "bloc_alignment",
    icon: "route",
    size: 16,
    color: [192, 132, 252],
    label: "UN vote alignment",
  },
  chokepoints: {
    group: "sea",
    // 28 straits/canals, daily transit and volume from AIS. A bottleneck,
    // not ordinary traffic — orange, distinct from the blues elsewhere
    // in this group.
    categoryProp: "traffic_band",
    defaultOn: true,
    icon: "anchor",
    size: 20,
    color: [251, 146, 60],
    label: "Maritime chokepoints (IMF PortWatch)",
  },
  trade_by_mode: {
    group: "economy",
    // One US point (Census has no reporter dimension beyond the US) plus
    // top-10 air-value partner arcs, major-hub great circle. No
    // categoryProp — one point, nothing to group by.
    icon: "plane",
    size: 22,
    color: [125, 211, 252],
    label: "Trade by transport mode (US Census)",
  },
  shipping_lanes: {
    group: "sea",
    // Real routed geometry through the maritime network graph — Suez,
    // Panama, Malacca, not a straight line — weighted by trade_partners'
    // top export pairs. Deeper cyan, distinct from ports/buoys/EEZ.
    icon: "route",
    size: 20,
    color: [8, 145, 178],
    label: "Shipping lanes (real routing)",
  },
  grid_interconnectors: {
    group: "infrastructure",
    // Real cable geometry, not a chord — many DC links are literal
    // undersea/underground HVDC cables (NordLink, IFA1, BritNed...).
    // Fuchsia, distinct from the yellows/blues already in this group.
    categoryProp: "kind",
    icon: "zap",
    size: 18,
    color: [217, 70, 239],
    label: "Electricity interconnectors (PyPSA-Eur)",
  },
  gas_pipelines: {
    group: "infrastructure",
    // Real digitized pipeline routes, not chords — path waypoints spliced
    // in from the source's own param block. Amber, distinct from the
    // fuchsia grid_interconnectors sits at in the same group.
    icon: "plug",
    size: 18,
    color: [245, 158, 11],
    label: "Gas pipelines (SciGRID)",
  },
  ucdp_conflict: {
    group: "conflict",
    categoryProp: "violence",
    // OFF BY DEFAULT. UCDP is a curated academic record running months
    // behind — the authoritative account of what happened, which is a
    // different question from what is happening.
    defaultOn: false,
    icon: "triangle-alert",
    size: 24,
    color: [239, 68, 68],
    label: "Armed conflict",
  },
  traffic: {
    group: "infrastructure",
    onDemand: true,
    icon: "cloud-lightning",
    size: 20,
    color: [251, 146, 60],
    label: "Traffic (on demand)",
  },
  gdacs_disasters: {
    group: "hazards",
    categoryProp: "alert_level",
    defaultOn: true,
    icon: "triangle-alert",
    size: 26,
    color: [251, 146, 60],
    label: "Disasters",
  },
  nws_alerts: {
    group: "hazards",
    categoryProp: "severity",
    defaultOn: true,
    icon: "cloud-lightning",
    size: 26,
    color: [250, 204, 21],
    label: "US weather alerts",
  },
  usgs_quakes: {
    group: "hazards",
    defaultOn: true,
    icon: "circle-dot",
    size: 22,
    color: [248, 113, 113],
    label: "Earthquakes",
  },
  emsc_quakes: {
    group: "hazards",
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
    group: "hazards",
    dense: true,
    icon: "mountain",
    size: 24,
    color: [239, 120, 90],
    label: "Volcanoes",
  },
  firms_fires: {
    group: "hazards",
    categoryProp: "confidence",
    // OFF BY DEFAULT, and this is the single biggest thing on the globe:
    // 74,631 marks, more than every other default layer combined. A FIRMS
    // detection is a satellite pixel that was warm, and most of them are
    // agricultural burning on a schedule — a real observation, and not an
    // event anybody is reacting to. Ask for it when you want it.
    defaultOn: false,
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
    group: "hazards",
    categoryProp: "kind",
    defaultOn: true,
    icon: "flame",
    size: 26,
    color: [249, 115, 22],
    label: "Wildfires (US)",
  },
  usgs_volcano_alerts: {
    group: "hazards",
    defaultOn: true,
    icon: "mountain",
    size: 30,
    color: [248, 113, 113],
    label: "Volcano alerts",
  },
  space_weather: {
    group: "space",
    gauges: true,
    desk: "Space weather",
    defaultOn: true,
    // Vestigial for a gauge source — it is read on the desk and never drawn —
    // but the Symbol interface requires an icon that exists.
    icon: "zap",
    size: 20,
    // Violet rather than aurora green. The same storm drives both, and the
    // desk strip must not be mistaken for the map layer that draws it.
    color: [216, 180, 254],
    label: "Space weather",
  },
  censorship: {
    group: "cyber",
    // Two values: confirmed blocking, and apps unreachable. That split IS the
    // legend worth having — it says what evidence each mark rests on.
    categoryProp: "kind",
    defaultOn: true,
    // Shares eye-off with tor_exits, which is unavoidable — every icon in the
    // set is already spoken for. They read apart anyway: tor_exits is a dense
    // default-off 16px purple layer, this is 24px rose and on by default.
    // wifi-off was deliberately refused: that is internet_outages, and "the
    // network is down" is the exact claim this layer is NOT making.
    icon: "eye-off",
    size: 24,
    color: [244, 63, 94],
    label: "Internet censorship",
  },
  felt_reports: {
    group: "hazards",
    categoryProp: "region",
    defaultOn: true,
    icon: "users",
    size: 24,
    // Deliberately outside the red/orange family usgs_quakes and emsc_quakes
    // use. This is testimony, not seismometry, and a third red dot on the same
    // epicentre reads as a duplicate bug rather than a different claim.
    color: [129, 212, 250],
    label: "Felt reports (EMSC)",
  },
  botnet_c2: {
    group: "cyber",
    categoryProp: "malware",
    // Off by default. cyber already opens with ransomware and bgp_hijacks, and
    // 168 small dots on top of those crowds the group rather than informing it.
    dense: true,
    icon: "biohazard",
    size: 16,
    // Pink is unused in cyber, which runs red / light red / orange / violet, so
    // this reads as its own claim instead of a third shade of ThreatFox.
    color: [244, 114, 182],
    label: "Live botnet hosts",
  },
  faa_tfr: {
    group: "air",
    categoryProp: "type",
    defaultOn: true,
    // Not dense: ~98 marks, and each is a government closing a piece of sky.
    // The tower glyph says "airspace authority", which is what a TFR is, and
    // keeps it apart from the aircraft layers above and the weather areas
    // beside it.
    icon: "tower-control",
    size: 22,
    // Amber. A restriction is a prohibition, not a disaster — it must not read
    // as a hazard red, and it must not read as an air blue either.
    color: [251, 146, 60],
    label: "Flight restrictions (US)",
  },
  water_levels: {
    group: "sea",
    categoryProp: "surge_state",
    // Not dense — 58 gauges, and the point is reading the number at one.
    // Not defaultOn — on a calm day this is 45 dots saying "near prediction".
    // It earns the globe during a landfall, and the range rule below is what
    // surfaces it then without shouting the rest of the time.
    icon: "droplets",
    size: 18,
    // Teal, away from the buoys' sky blue next door: NDBC is offshore wave
    // height, this is water level against a surveyed datum at a pier.
    color: [45, 212, 191],
    label: "Storm surge (tide gauges)",
  },
  food_dependence: {
    group: "economy",
    // Banded on the import-dependency ratio: exporter / low / medium / high /
    // critical. The band IS the legend a reader wants — who is exposed when
    // the Black Sea closes — so it is the category rather than the region.
    categoryProp: "dependence",
    icon: "factory",
    size: 22,
    color: [251, 191, 36],
    label: "Cereal import dependence",
  },
  food_insecurity: {
    group: "humanitarian",
    // A district's own current IPC classification, not a country's yearly
    // exposure — food_dependence beside this one is the slow structural
    // number; this is "in Crisis right now". PLOTTED SPARSELY AT FIRST: most
    // admin units are named livelihood zones, not gazetteer place names, so
    // the shared geocoder places only a fraction on any single run and fills
    // in gradually as the server stays up — see foodinsecurity.go.
    categoryProp: "phase_label",
    defaultOn: true,
    icon: "triangle-alert",
    size: 22,
    color: [248, 113, 113],
    label: "Food insecurity (IPC)",
  },
  sovereign_debt: {
    group: "economy",
    // Banded on debt service as a share of export earnings: low / elevated /
    // high / critical. The band is the legend — who cannot make the next
    // payment — so it is the category rather than the region.
    categoryProp: "debt_stress",
    icon: "chart",
    size: 22,
    color: [239, 68, 68],
    label: "Sovereign debt stress",
  },
  donor_projects: {
    group: "economy",
    // OECD CRS: the other 30+ major donors — USA, UK, Germany, France,
    // Japan and the rest — same sector legend as china_projects so the two
    // layers read as one comparable picture, not two unrelated ones.
    // China and Russia are absent from CRS by construction (neither
    // reports to it); China's own equivalent is china_projects beside this.
    categoryProp: "sector_group",
    icon: "factory",
    size: 18,
    color: [56, 189, 248],
    label: "Foreign development finance (OECD CRS)",
  },
  china_projects: {
    group: "economy",
    // One arc per project from Beijing to the site. Categorised by SECTOR,
    // not status — every mark used to read as "a loan", which is true and
    // says nothing; grouping by what was actually built (a railway, a dam,
    // a power plant) is what makes a highway and a nuclear plant look like
    // different things on the globe. Status still drives colour: cancelled
    // or suspended draws in the alarm colour regardless of sector, because
    // that is the "what if this closes" case already realised.
    categoryProp: "sector_group",
    icon: "factory",
    size: 18,
    color: [251, 113, 133],
    label: "Chinese overseas projects (AidData)",
  },
  trade_partners: {
    group: "economy",
    // Top-5 partners per reporter, as arcs. The band on the reporter's own
    // mark is the reason the layer exists: who can hurt this economy by
    // closing a border.
    categoryProp: "concentration_band",
    icon: "route",
    size: 20,
    color: [45, 212, 191],
    label: "Trade dependence (top partners)",
  },
  quarterly_debt: {
    group: "economy",
    // Banded on the short-term share of external debt where the reporter
    // publishes it (acute / elevated / moderate), falling back to the
    // quarter-on-quarter change in the total (rising / falling / flat) when
    // the maturity split is withheld. SDDS reporting is opt-in, so absence
    // is not debt-free: the annual IDS layer beside this one covers the
    // borrowers who do not report here.
    categoryProp: "debt_band",
    icon: "chart",
    size: 22,
    color: [251, 146, 60],
    label: "External debt, quarterly (QEDS)",
  },
  student_mobility: {
    group: "economy",
    // Banded on inbound headcount: hub (100k+) / regional (20k+) / minor. A
    // country hosting many foreign students is projecting influence, so the
    // band is who is a destination, not merely who reports.
    categoryProp: "mobility_band",
    icon: "users",
    size: 22,
    color: [96, 165, 250],
    label: "Student mobility (UNESCO)",
  },
  governance: {
    group: "conflict",
    // Banded on political stability: fragile / unstable / moderate / stable.
    // These are the ground the conflict layers' events stand on.
    categoryProp: "stability_band",
    icon: "shield-alert",
    size: 22,
    // Violet, away from the reds that ucdp_conflict, ukraine_air_alerts and
    // ukraine_frontline already use in the same group and the same places.
    color: [168, 85, 247],
    label: "Political stability (WGI)",
  },
  eez: {
    group: "sea",
    // Categorised by the claim type. A 200 NM zone is furniture; a joint
    // regime or an overlapping claim is a place two states both say is
    // theirs, which is the whole reason this layer exists.
    categoryProp: "pol_type",
    icon: "anchor",
    size: 20,
    color: [56, 189, 248],
    label: "Maritime zones (EEZ)",
  },
  state_capacity: {
    group: "economy",
    // Banded on reserves in months of imports: critical (< 3, the IMF stress
    // line) / thin (< 6) / adequate. The band is the legend — who cannot pay
    // for the next shipment — so it is the category. Half the critical band
    // is eurozone (the ECB holds their reserves); the tooltip says so.
    categoryProp: "reserve_band",
    icon: "chart",
    size: 22,
    color: [245, 158, 11],
    label: "State capacity (reserves)",
  },
  water_stress: {
    group: "hazards",
    // Only Aqueduct's top two bins are published, so the legend is "High
    // (40-80%)" vs "Extremely High (>80%)". The outline is the claim; the
    // mark is a handle at the largest ring's centre.
    categoryProp: "bws_label",
    icon: "droplets",
    size: 18,
    color: [251, 146, 60],
    label: "Water stress (basins)",
  },
  water_dependency: {
    group: "hazards",
    // Withdrawal as a share of INTERNAL renewable resources, not the
    // originates-abroad ratio AQUASTAT couldn't be reached for — the
    // point's own "note" prop says so. A country over 100% is drinking its
    // savings: fossil aquifers or desalination, not annual recharge.
    categoryProp: "dependency_band",
    icon: "droplets",
    size: 18,
    color: [56, 189, 248],
    label: "Water dependency (withdrawal)",
  },
  transboundary_basins: {
    group: "infrastructure",
    // Categorised by how many states share the basin. The basin is the
    // unit, not the river: Ethiopia is a Nile basin state via the Blue Nile
    // although the mapped Nile channel never enters it — river_basins
    // answers that other question.
    categoryProp: "n_countries",
    icon: "droplets",
    size: 20,
    color: [94, 234, 212],
    label: "Transboundary basins",
  },
  mineral_concentration: {
    group: "economy",
    // One mark per (country, commodity) holding 5% or more of world mine
    // output. The commodity is the legend — who holds the cobalt, who holds
    // the rare earths — so it is the category rather than the country.
    categoryProp: "commodity",
    icon: "factory",
    size: 22,
    color: [167, 139, 250],
    label: "Critical mineral concentration",
  },
  river_basins: {
    group: "infrastructure",
    // Categorised by how many states share the river. A river shared by
    // eight is a diplomatic fact; a river inside one country is geography.
    categoryProp: "n_countries",
    icon: "droplets",
    size: 16,
    color: [56, 189, 248],
    label: "Major rivers",
  },
  border_crossings: {
    group: "infrastructure",
    // The land gates between states — where trade and people actually
    // cross, and what closes when relations break. Categorised by access:
    // a 24-hour post is different infrastructure from one that is
    // restricted or shut.
    categoryProp: "access_band",
    dense: true,
    icon: "route",
    size: 12,
    color: [163, 230, 53],
    label: "Border crossings (OSM)",
  },
  electricity_mix: {
    group: "infrastructure",
    // Categorised by the fuel that generates the most: coal, gas, hydro,
    // nuclear, solar, wind. The global annual complement to the live ENTSO-E
    // grid layer beside it.
    categoryProp: "dominant_fuel",
    icon: "zap",
    size: 22,
    color: [250, 204, 21],
    label: "Electricity mix (Ember)",
  },
  ioda_outages: {
    group: "cyber",
    // Which instrument saw the drop: bgp, ping-slash24, merit-nt (darknet
    // telescope), gtr (Google traffic). The independent academic witness
    // beside Cloudflare's outages and OONI's censorship.
    categoryProp: "datasource",
    defaultOn: true,
    icon: "wifi-off",
    size: 24,
    color: [251, 146, 60],
    label: "Internet outages (IODA)",
  },
  ukraine_frontline: {
    group: "conflict",
    // Categorised by CATEGORY rather than status: category is on all 513
    // points, status only on the 172 that are front-line zones, so colouring
    // by status would leave two thirds of the layer uncategorised.
    categoryProp: "category",
    defaultOn: true,
    // 513 marks, 489 of them inside one country. Icons at that density over
    // one oblast are a smear; dots are readable.
    dense: true,
    icon: "shield-alert",
    size: 22,
    // Deliberately not the triangle-alert red used by ukraine_air_alerts and
    // ucdp_conflict, which overlap this layer geographically — three red
    // triangles over Donetsk would read as one dataset drawn three times.
    color: [248, 113, 113],
    label: "Ukraine front line",
  },
  tsunami: {
    group: "hazards",
    categoryProp: "level",
    defaultOn: true,
    icon: "waves",
    size: 30,
    // Deep blue rather than the hazard reds. Most of what this layer carries
    // is an information statement saying there is NO danger, and colouring
    // that like a warning would make the layer cry wolf every time a large
    // quake happens somewhere in the Pacific.
    color: [96, 165, 250],
    label: "Tsunami messages",
  },
  storm_reports: {
    group: "hazards",
    categoryProp: "kind",
    defaultOn: true,
    dense: true,
    icon: "tornado",
    size: 20,
    // Distinct from the NWS alert layer directly above it: an alert is what
    // was forecast, a report is what someone actually saw happen.
    color: [216, 180, 254],
    label: "Storm reports (US)",
  },
  sigmets: {
    group: "air",
    categoryProp: "hazard",
    defaultOn: true,
    // NOT dense. 142 areas is not a dense layer, and calling it one cost the
    // layer its whole meaning: a plain dot in the middle of an unlabelled
    // outline tells a reader nothing, whereas a storm glyph at the centre of a
    // yellow region is self-explanatory without hovering anything.
    icon: "cloud-lightning",
    size: 24,
    color: [147, 197, 253],
    label: "Aviation hazards",
  },
  submarine_cables: {
    group: "infrastructure",
    dense: true,
    icon: "cable",
    size: 20,
    color: [125, 211, 252],
    label: "Submarine cables",
  },
  road_corridors: {
    group: "infrastructure",
    // Only two categories, but that is the whole legend: which of two
    // multilateral treaty networks a route belongs to (UN ESCAP's Asian
    // Highway vs UNECE's European E-road), not a colour band on one thing.
    categoryProp: "network",
    icon: "route",
    size: 18,
    color: [234, 88, 12],
    label: "International trade highways (AH / E-road)",
  },
  power_plants: {
    group: "infrastructure",
    categoryProp: "fuel",
    dense: true,
    icon: "zap",
    size: 18,
    color: [250, 204, 21],
    label: "Power plants",
  },
  airports: {
    group: "infrastructure",
    dense: true,
    icon: "tower-control",
    size: 18,
    color: [148, 163, 184],
    label: "Airports",
  },
  nasa_eonet: {
    group: "hazards",
    categoryProp: "category",
    defaultOn: true,
    icon: "flame",
    size: 26,
    color: [163, 230, 53],
    label: "Natural events",
  },
};

export const DEFAULT_SYMBOL: Symbol = {
  group: "hazards",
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
  gps_interference: {
    // gpsjam's own scale: 2–10% of aircraft degraded is elevated, above 10%
    // is a jamming zone. Green cells are not drawn at all.
    prop: "level",
    map: {
      elevated: { color: [251, 191, 36], label: "GPS interference — elevated" },
      high: { color: [239, 68, 68], size: 34, label: "GPS interference — high" },
    },
  },
  eu_weather_alerts: {
    // Meteoalarm's own colours. They are the one thing every European
    // forecast viewer already knows how to read, so they are the default
    // rather than a palette slot.
    prop: "level",
    map: {
      yellow: { color: [250, 204, 21], label: "Yellow warning" },
      orange: { color: [249, 115, 22], size: 30, label: "Orange warning" },
      red: { color: [239, 68, 68], size: 36, label: "Red warning" },
    },
  },
  satellites: {
    prop: "constellation",
    map: {
      "space station": { color: [255, 255, 255], size: 26, label: "Space station" },
      GPS: { color: [96, 165, 250], label: "GPS" },
      Galileo: { color: [129, 140, 248], label: "Galileo" },
      GLONASS: { color: [244, 114, 182], label: "GLONASS" },
      BeiDou: { color: [248, 113, 113], label: "BeiDou" },
      Iridium: { color: [45, 212, 191], label: "Iridium" },
      Starlink: {
        // Deliberately dim. Starlink is 10,957 of the 12,000 and would otherwise
        // be the only thing anyone sees — a bright shell with the interesting
        // objects buried inside it.
        color: [120, 140, 165],
        size: 14,
        label: "Starlink",
      },
      geostationary: { color: [251, 191, 36], label: "Geostationary" },
      weather: { color: [163, 230, 53], label: "Weather" },
      science: { color: [167, 139, 250], label: "Science" },
      visible: { color: [226, 232, 240], label: "Visible to the eye" },
    },
  },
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
  if (source === "emissions") {
    // Log scale across 1 Mt to 300 Mt, in the chosen period. A facility with
    // no figure for that period draws small rather than borrowing another
    // year's.
    const t = valueAt(source, p, Number(p.props?.co2e_t ?? 0));
    if (t == null || t <= 0) return Math.max(10, base * 0.5);
    const mt = t / 1e6;
    return Math.max(12, Math.min(40, base * (0.7 + Math.log10(Math.max(1, mt)) * 0.55)));
  }
  if (source === "news_events") {
    const m = Number(p.props?.mentions ?? 1);
    return Math.max(12, Math.min(30, base * (0.7 + Math.log10(m) * 0.5)));
  }
  if (source === "grid") {
    // Load in GW: Germany at 64 is the largest in Europe, Ireland at 4 the
    // smallest carried. Log keeps the small grids legible.
    const gw = Number(p.props?.load_mw ?? 0) / 1000;
    if (gw > 0) return Math.max(16, Math.min(40, base * (0.7 + Math.log10(Math.max(1, gw)) * 0.7)));
  }
  if (source === "ransomware") {
    const n = Number(p.props?.victims_7d ?? 1);
    return Math.max(14, Math.min(34, base * (0.7 + Math.log10(n) * 0.6)));
  }
  if (source === "malware_c2") {
    const n = Number(p.props?.servers ?? 1);
    return Math.max(10, Math.min(26, base * (0.7 + Math.log10(n) * 0.6)));
  }
  if (source === "tor_exits" || source === "rogue_netblocks") {
    const n = Number(p.props?.count ?? p.props?.netblocks ?? 1);
    return Math.max(10, Math.min(30, base * (0.6 + Math.log10(n) * 0.5)));
  }
  if (source === "displacement") {
    // Log scale from 50 k to 10 M, in the chosen year.
    const n = valueAt(source, p, Number(p.props?.displaced_total ?? 0));
    if (n == null || n <= 0) return Math.max(10, base * 0.5);
    return Math.max(14, Math.min(40, base * (0.6 + Math.log10(Math.max(1, n / 50e3)) * 0.45)));
  }
  if (source === "aurora") {
    // Probability drives the dot size, so the oval reads as a gradient rather
    // than a wall of identical marks.
    const pr = Number(p.props?.probability ?? 0);
    if (pr > 0) return Math.max(10, Math.min(30, base * (0.6 + pr / 40)));
  }
  if (source === "datacenters") {
    const nets = Number(p.props?.networks ?? 0);
    if (nets > 0) return Math.max(12, Math.min(34, base * (1 + Math.log10(nets) * 0.5)));
  }
  if (source === "ucdp_conflict") {
    const d = Number(p.props?.deaths ?? 0);
    // Log scale: fatality counts span 1 to several hundred, and a linear ramp
    // makes every ordinary incident invisible beside one massacre.
    if (d > 0) return Math.max(16, Math.min(46, base * (1 + Math.log10(d) * 0.7)));
  }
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
/**
 * User-chosen categorical styling, per layer.
 *
 * WHY THIS IS NOT A FIXED TABLE
 * Every layer carries properties the designer did not anticipate: vessels have
 * flag, destination and status as well as type; quakes have magnitude bands and
 * a reporting agency; gaps have flag and whether the silence was deliberate.
 * Pre-deciding one of those is guessing which question the viewer has.
 *
 * So the categories are DISCOVERED from the data that actually arrived, and the
 * viewer picks the property. This registry is what colorFor consults; an empty
 * entry means fall back to the layer's own severity rules.
 */
export interface LayerStyle {
  prop: string;
  colors: Map<string, [number, number, number]>;
  /**
   * Categories the viewer has switched OFF.
   *
   * Empty means show everything. Held as an exclusion set rather than an
   * inclusion set so that a category appearing for the first time — a ship type
   * nobody had broadcast yet, a new alert level — is visible by default instead
   * of silently missing.
   */
  hidden?: Set<string>;
}

/* ------------------------------------------------------------ time series */

/**
 * THE TIME-SERIES CONTRACT, for any source that has one.
 *
 * A point that carries `props.series` — an object of period -> number, such as
 * { "2021": 3.2e7, ..., "2025": 2.6e7 } — is a series, and `props.series_unit`
 * says what the numbers are. Nothing else is required. A layer whose points
 * carry a series gets, for free: a period selector in its panel, sizing that
 * follows the chosen period, and the whole series drawn in the tooltip.
 *
 * The period is per SOURCE, not global. "Show me 2022" means 2022 emissions;
 * it says nothing about which year of anything else you want.
 */
const activePeriods = new Map<string, string>();

export function setLayerPeriod(source: string, period: string | null) {
  if (period) activePeriods.set(source, period);
  else activePeriods.delete(source);
}

export function getLayerPeriod(source: string): string | undefined {
  return activePeriods.get(source);
}

/** The point's series, if it carries one. */
export function seriesOf(p: Point): Record<string, number> | null {
  const s = p.props?.series;
  if (!s || typeof s !== "object" || Array.isArray(s)) return null;
  return s as Record<string, number>;
}

/** Every period present across a layer, oldest first. */
export function periodsOf(points: Point[]): string[] {
  const set = new Set<string>();
  const sample = points.length > 3000 ? points.slice(0, 3000) : points;
  for (const p of sample) {
    const s = seriesOf(p);
    if (s) for (const k of Object.keys(s)) set.add(k);
  }
  return [...set].sort();
}

/**
 * The value a point should be sized by: the chosen period's, if the viewer
 * picked one and this point has it; otherwise the point's own current figure.
 *
 * A point with no value for the chosen period returns undefined rather than
 * falling back to its latest — a 2022 view must not draw a 2025 number and
 * call it 2022.
 */
export function valueAt(source: string, p: Point, current: number): number | undefined {
  const period = activePeriods.get(source);
  if (!period) return current;
  const s = seriesOf(p);
  if (!s) return current;
  const v = s[period];
  return typeof v === "number" ? v : undefined;
}

/** True when this point's category has been switched off by the viewer. */
export function isFiltered(source: string, p: Point): boolean {
  const style = activeStyles.get(source);
  if (!style?.hidden?.size) return false;
  return style.hidden.has(String(p.props?.[style.prop] ?? ""));
}

const activeStyles = new Map<string, LayerStyle>();

export function setLayerStyle(source: string, style: LayerStyle | null) {
  if (style) activeStyles.set(source, style);
  else activeStyles.delete(source);
}

export function getLayerStyle(source: string): LayerStyle | undefined {
  return activeStyles.get(source);
}

/**
 * A categorical palette that stays distinguishable on satellite imagery.
 *
 * Chosen for separation at small size against blue-green-brown, which rules out
 * mid-greens and navies however pretty they look on white.
 */
export const CATEGORY_PALETTE: Array<[number, number, number]> = [
  [56, 189, 248],
  [251, 146, 60],
  [163, 230, 53],
  [244, 114, 182],
  [253, 224, 71],
  [167, 139, 250],
  [45, 212, 191],
  [248, 113, 113],
  [226, 232, 240],
  [251, 191, 36],
  [129, 140, 248],
  [134, 239, 172],
];

export function colorFor(
  source: string,
  p: Point,
  base: [number, number, number],
): [number, number, number] {
  // A viewer-chosen category wins over every built-in severity rule. They asked
  // a specific question; answering a different one would be worse than useless.
  const style = activeStyles.get(source);
  if (style) {
    const v = p.props?.[style.prop];
    const hit = style.colors.get(String(v ?? ""));
    if (hit) return hit;
    // Values outside the shown categories are greyed rather than recoloured, so
    // "other" reads as other instead of impersonating a category.
    return [120, 132, 148];
  }

  if (source === "sigmets") {
    /**
     * COLOUR IS WHAT MAKES AN AREA LEGIBLE TO SOMEONE WHO IS NOT A PILOT.
     *
     * Every hazard area was drawn in the same pale blue, so eight volcanic ash
     * clouds closing airspace over Indonesia and Sicily looked exactly like
     * thirty-one patches of turbulence. The shape carried no meaning at all,
     * and the only way to learn what one was was to hover it.
     *
     * These are the conventional associations rather than a ramp: ash is the
     * one that grounds fleets, so it takes the alarm colour; a cyclone is the
     * other one that closes a region; thunderstorms are the yellow of every
     * weather radar; ice and turbulence are cold blues because they are
     * conditions to route around rather than walls.
     */
    switch (String(p.props?.hazard ?? "").toUpperCase()) {
      case "VA":
        return [239, 68, 68];
      case "TC":
        return [217, 70, 239];
      case "TS":
      case "TSGR":
      case "CONVECTIVE":
        return [250, 204, 21];
      case "ICE":
        return [103, 232, 249];
      case "TURB":
        return [129, 140, 248];
      case "MTW":
        return [148, 163, 184];
      case "DS":
      case "SS":
        return [217, 158, 96];
      case "RDOACT":
        return [190, 242, 100];
    }
  }
  if (source === "faa_tfr") {
    // A VIP ring means a head of state is moving; a security ring is standing
    // policy. Those are not the same event and must not be the same colour.
    switch (String(p.props?.type ?? "").toLowerCase()) {
      case "vip":
        return [244, 63, 94];
      case "space":
        return [167, 139, 250];
      case "hazards":
        return [249, 115, 22];
      case "security":
        return [148, 163, 184];
      case "air_show":
      case "uas":
        return [56, 189, 248];
    }
  }
  if (source === "donor_projects") {
    switch (String(p.props?.sector_group ?? "")) {
      case "Transport":
        return [56, 189, 248];
      case "Energy":
        return [251, 146, 60];
      case "Water & Sanitation":
        return [45, 212, 191];
      case "Mining & Industry":
        return [168, 162, 158];
      case "Communications":
        return [167, 139, 250];
      case "Social & Public Services":
        return [244, 114, 182];
      case "Finance & Budget":
        return [148, 163, 184];
      default:
        return [56, 189, 248];
    }
  }
  if (source === "china_projects") {
    // A cancelled or suspended project is drawn in the alarm colour first,
    // regardless of sector: it is the "what if this closes" case already
    // realised. Everything live is coloured by what it actually built.
    const status = String(p.props?.status ?? "").toLowerCase();
    if (status === "cancelled" || status === "suspended") return [239, 68, 68];
    switch (String(p.props?.sector_group ?? "")) {
      case "Transport":
        return [56, 189, 248];
      case "Energy":
        return [251, 146, 60];
      case "Water & Sanitation":
        return [45, 212, 191];
      case "Mining & Industry":
        return [168, 162, 158];
      case "Communications":
        return [167, 139, 250];
      case "Social & Public Services":
        return [244, 114, 182];
      case "Finance & Budget":
        return [148, 163, 184];
      default:
        return [251, 113, 133];
    }
  }
  if (source === "trade_partners") {
    // Exports and imports are opposite claims about the same pair.
    if (String(p.props?.direction ?? "") === "import") return [96, 165, 250];
  }
  if (source === "ukraine_frontline") {
    // Occupied and liberated are opposite claims about the same ground, so
    // they get opposite colours. Anything uncertain stays grey rather than
    // being coloured into one camp or the other.
    switch (String(p.props?.status ?? "").toLowerCase()) {
      case "occupied":
        return [239, 68, 68];
      case "liberated":
        return [56, 189, 248];
      case "attack_direction":
        return [251, 146, 60];
      case "unknown":
        return [148, 163, 184];
    }
    if (String(p.props?.category ?? "") === "airbase") return [167, 139, 250];
  }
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

    case "censorship": {
      // SIGNIFICANCE IS THE RATE, NOT THE COUNT. Spain logs 606 confirmed
      // blocks and Cuba 8 — but that is 0.46 per thousand measurements against
      // 8.96, because a raw count mostly measures how many volunteers ran a
      // probe there. Apps outrank both: a country where Signal and Telegram
      // simply do not answer is the headline from anywhere.
      if (p.props?.apps_unreachable) return RANGE.ALWAYS;
      const rate = Number(p.props?.confirmed_per_1k ?? 0);
      if (rate >= 5) return RANGE.ALWAYS;
      if (rate >= 1) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "felt_reports": {
      // NOT magnitude. The layer's claim is how many people felt it, so that is
      // what decides whether it is worth drawing from orbit. Over a live week:
      // 88 events, most with one or two reports, five with 50+.
      //
      // Reach promotes as well as count. The M6.5 off Java drew only 48 reports
      // but from 855 km away — few people bothered, yet it was felt across a
      // region, and the count alone would have hidden it.
      const n = Number(p.props?.testimonies ?? 0);
      const km = Number(p.props?.felt_radius_km ?? 0);
      if (n >= 200 || km >= 400) return RANGE.ALWAYS;
      if (n >= 50 || km >= 150) return RANGE.CONTINENTAL;
      if (n >= 10) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "botnet_c2": {
      // 130 of 168 marks are a single host; the tail runs to 79 in Shenyang,
      // 45 in Zhengzhou, 24 in Amsterdam. Only the concentrations say anything
      // from orbit — the singletons are texture you zoom in for.
      const hosts = Number(p.props?.hosts ?? 0);
      if (hosts >= 10) return RANGE.ALWAYS;
      if (hosts >= 3) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "faa_tfr": {
      // A 30 NM ring around a head of state is the highest-signal mark on this
      // globe, and it appears in public data BEFORE the movement happens. A
      // launch corridor is the same kind of announcement.
      const kind = String(p.props?.type ?? "");
      if (kind === "vip" || kind === "space") return RANGE.ALWAYS;
      // Firefighting airspace is a live wildfire operation, not a formality.
      if (kind === "hazards") return RANGE.CONTINENTAL;
      // The rest by size: a 30 NM ring is a place, a 1 NM ring over a stadium
      // is context once you are already looking at the city.
      if (Number(p.props?.extent_nm ?? 0) >= 10) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "water_levels": {
      // SIGNED BOTH WAYS. A metre of missing water grounds ships at the dock
      // just as surely as a metre of extra water floods the street behind
      // them, so the magnitude is what matters and the sign is not.
      const surge = Math.abs(Number(p.props?.surge_m ?? 0));
      if (surge >= 1.0) return RANGE.ALWAYS;
      if (surge >= 0.5) return RANGE.CONTINENTAL;
      if (surge >= 0.25) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "food_dependence": {
      // A country importing most of what it eats is the headline; one that
      // grows its own is context. Exporters are drawn small — they are the
      // other end of the dependence, not the exposure.
      const pct = Number(p.props?.cereal_import_dependency_pct ?? 0);
      if (pct >= 75) return RANGE.ALWAYS;
      if (pct >= 50) return RANGE.CONTINENTAL;
      if (pct >= 25) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "food_insecurity": {
      // Emergency or Famine is the headline from anywhere; Crisis is
      // regional; Stressed is local detail.
      const phase = Number(p.props?.phase ?? 0);
      if (phase >= 4) return RANGE.ALWAYS;
      if (phase === 3) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "sovereign_debt": {
      // A country paying a third of its export earnings to creditors is the
      // headline; one paying a tenth is context.
      const pct = Number(p.props?.debt_service_pct_exports ?? 0);
      if (pct >= 35) return RANGE.ALWAYS;
      if (pct >= 20) return RANGE.CONTINENTAL;
      if (pct >= 10) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "donor_projects": {
      const usd = Number(p.props?.amount_usd ?? 0);
      if (usd >= 1e9) return RANGE.ALWAYS;
      if (usd >= 1e8) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "china_projects": {
      // A billion-dollar project is visible from orbit; a small one is local.
      const usd = Number(p.props?.amount_usd ?? 0);
      if (usd >= 1e9) return RANGE.ALWAYS;
      if (usd >= 1e8) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "trade_partners": {
      const band = String(p.props?.concentration_band ?? "");
      if (band === "captive") return RANGE.ALWAYS;
      if (band === "concentrated") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "quarterly_debt": {
      // Acute short-term exposure or a fast-rising stock is the headline;
      // a moderate or flat print is the base rate you zoom in for.
      const band = String(p.props?.debt_band ?? "");
      if (band === "acute" || band === "rising") return RANGE.ALWAYS;
      if (band === "elevated") return RANGE.CONTINENTAL;
      if (band === "moderate" || band === "falling") return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "student_mobility": {
      // A hub of foreign students is the headline from anywhere; a regional
      // draw is context once a continent fills the view.
      const band = String(p.props?.mobility_band ?? "");
      if (band === "hub") return RANGE.ALWAYS;
      if (band === "regional") return RANGE.CONTINENTAL;
      return RANGE.LOCAL;
    }

    case "governance": {
      // A fragile state is the headline; a stable one is context.
      const band = String(p.props?.stability_band ?? "");
      if (band === "fragile") return RANGE.ALWAYS;
      if (band === "unstable") return RANGE.CONTINENTAL;
      if (band === "moderate") return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "eez": {
      // A disputed or jointly-managed zone is the headline from anywhere; an
      // ordinary 200 NM zone is reference you zoom in for.
      const pt = String(p.props?.pol_type ?? "");
      if (p.props?.disputed === true || pt === "Joint regime" || pt === "Overlapping claim") {
        return RANGE.ALWAYS;
      }
      return RANGE.REGIONAL;
    }

    case "state_capacity": {
      // A country under three months of import cover is the headline; one
      // with half a year is context.
      const band = String(p.props?.reserve_band ?? "");
      if (band === "critical") return RANGE.ALWAYS;
      if (band === "thin") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "water_stress": {
      // A basin drawing more than 80% of its renewable supply is the
      // headline from anywhere; 40-80% is context once a continent fills
      // the view.
      if (Number(p.props?.bws_cat) === 4) return RANGE.ALWAYS;
      return RANGE.CONTINENTAL;
    }

    case "water_dependency": {
      // Over 100% of internal resources is the headline: nothing renews
      // that fast, so it is fossil water or desalination underwriting the
      // gap. "high" is context; "moderate" is the base rate.
      const band = String(p.props?.dependency_band ?? "");
      if (band === "critical") return RANGE.ALWAYS;
      if (band === "high") return RANGE.CONTINENTAL;
      return RANGE.LOCAL;
    }

    case "transboundary_basins": {
      // A basin shared by eight or more states is the headline; a bilateral
      // one is context.
      const n = Number(p.props?.n_countries ?? 0);
      if (n >= 8) return RANGE.ALWAYS;
      if (n >= 4) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "mineral_concentration": {
      // A country mining most of the world's supply of something is the
      // headline; a fifth of it is context.
      const pct = Number(p.props?.share_pct ?? 0);
      if (pct >= 50) return RANGE.ALWAYS;
      if (pct >= 25) return RANGE.CONTINENTAL;
      if (pct >= 10) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "river_basins": {
      // Riparian count is the intelligence: a river shared by many states is
      // visible from orbit; a single-country river needs you there.
      const n = Number(p.props?.n_countries ?? 0);
      if (n >= 5) return RANGE.ALWAYS;
      if (n >= 3) return RANGE.CONTINENTAL;
      if (n >= 2) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "border_crossings": {
      // A restricted or 24-hour post is worth noting from a distance; an
      // ordinary crossing is local detail.
      const band = String(p.props?.access_band ?? "");
      return band === "open" ? RANGE.LOCAL : RANGE.REGIONAL;
    }

    case "electricity_mix": {
      // Import dependence is the headline; a big fossil grid is continental
      // context; the rest is reference you zoom in for.
      const imp = Number(p.props?.import_share_pct ?? 0);
      const twh = Number(p.props?.generation_twh ?? 0);
      if (imp >= 25) return RANGE.ALWAYS;
      if (twh >= 200 || imp >= 10) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "ioda_outages":
      // A country going dark is the headline from anywhere; a region is
      // continental — that sub-national resolution is what this layer adds.
      return p.props?.entity_type === "country" ? RANGE.ALWAYS : RANGE.CONTINENTAL;

    case "ukraine_frontline": {
      // THE LINE IS THE LAYER. 276 of the 513 points are unit markers, and
      // drawn from orbit they bury the zones they sit along — they are context
      // once you have zoomed to the oblast, not a headline. Attack directions
      // are the part that changed today, so they arrive a step before the
      // zones do.
      const c = String(p.props?.category ?? "");
      if (c === "frontline") {
        return String(p.props?.status ?? "") === "attack_direction"
          ? RANGE.ALWAYS
          : RANGE.CONTINENTAL;
      }
      if (c === "occupied_territory") return RANGE.ALWAYS;
      if (c === "airbase") return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "tsunami": {
      // Two marks in the world, and when one of them says warning it is the
      // most important thing on the globe. An information statement is still
      // worth seeing from orbit — it is the answer to "was that quake a
      // tsunami?" — but it does not need to outrank a continent.
      const lvl = String(p.props?.level ?? "");
      if (lvl === "warning" || lvl === "advisory" || lvl === "watch") return RANGE.ALWAYS;
      return RANGE.CONTINENTAL;
    }

    case "storm_reports": {
      // Hundreds on an active day, clustered along one squall line. A tornado
      // is news anywhere; a 60 mph gust is context once you are looking at the
      // state it happened in.
      const kind = String(p.props?.kind ?? "");
      if (kind === "tornado") return RANGE.CONTINENTAL;
      if (Number(p.props?.hail_in ?? 0) >= 2) return RANGE.REGIONAL;
      if (Number(p.props?.speed_mph ?? 0) >= 75) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "sigmets": {
      // Volcanic ash closes airspace and is the one a reader wants to see from
      // orbit; a tropical cyclone SIGMET likewise. Turbulence and icing are
      // real but constant — roughly forty of them are open at any moment.
      const h = String(p.props?.hazard ?? "");
      if (h === "VA" || h === "TC") return RANGE.ALWAYS;
      if (h === "TS" || h === "CONVECTIVE" || h === "TSGR") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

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

    case "road_corridors":
      // Long, low-count, international routes — relevant the moment a
      // region is in view, unlike a single airport or cable landing, but
      // never the from-orbit headline a quake or a storm is.
      return RANGE.REGIONAL;

    case "satellites": {
      /**
       * Ten thousand satellites cannot all be drawn at globe view, and unlike
       * vessels there is no size to rank by — so rank by what the object IS.
       *
       * Stations and navigation constellations are landmarks: a few dozen
       * objects people actively look for. Starlink is roughly eight thousand of
       * the total, and drawing all of it from orbit produces a shell that hides
       * the planet — it belongs at regional zoom, where its density is the
       * interesting part rather than an obstruction.
       */
      const c = String(p.props?.constellation ?? "");
      /**
       * Everything EXCEPT Starlink is visible from orbit.
       *
       * The previous thresholds were measured against the wrong distance: at a
       * whole-globe view the camera is ~26,000 km out, which is already past
       * CONTINENTAL, so the geostationary and naked-eye sets were culled before
       * they could be seen and the layer looked empty at exactly the zoom people
       * open it at. Satellites are points and points are cheap; roughly a
       * thousand of them is a shell you can read.
       *
       * Starlink stays back because it is 10,957 of the 12,000 and drowns
       * everything else — it appears as you come in.
       */
      if (c === "Starlink") return RANGE.CONTINENTAL;
      return RANGE.ALWAYS;
    }

    case "emissions": {
      /**
       * Tonnes in the chosen period. Ten megatonnes is a large coal plant or
       * a mid-sized oil field; a hundred is a national-scale basin. The tail
       * of a sector's top 300 is real but only legible up close.
       */
      const t = valueAt(source, p, Number(p.props?.co2e_t ?? 0)) ?? 0;
      if (t >= 30e6) return RANGE.ALWAYS;
      if (t >= 5e6) return RANGE.CONTINENTAL;
      if (t >= 1e6) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "bgp_hijacks":
      // A day's worth, already filtered by confidence. Small, and current.
      return RANGE.ALWAYS;

    case "reentries":
      // Two dozen objects at most, each one a thing coming down. All visible.
      return RANGE.ALWAYS;

    case "satnogs_stations":
      // A station actually listening is worth seeing from further out than
      // one that is offline or still being commissioned.
      return p.props?.status === "Online" ? RANGE.REGIONAL : RANGE.LOCAL;

    case "ripe_atlas": {
      // An anchor is worth seeing from further out than an ordinary probe.
      return p.props?.kind === "anchor" ? RANGE.CONTINENTAL : RANGE.LOCAL;
    }

    case "malware_c2": {
      const n = Number(p.props?.servers ?? 0);
      if (n >= 4) return RANGE.ALWAYS;
      if (n >= 2) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "ransomware": {
      const n = Number(p.props?.victims_7d ?? 0);
      if (n >= 5) return RANGE.ALWAYS;
      if (n >= 2) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "grid":
      // Twenty zones, each a national grid. All worth seeing from orbit.
      return RANGE.ALWAYS;

    case "traffic_cameras":
      // Five hundred cameras on one island are a texture from orbit and a
      // tool from a hundred kilometres.
      return RANGE.REGIONAL;

    case "news_events": {
      /**
       * Mentions across outlets, and whether anyone was hurt. Material
       * conflict with wide coverage is worth seeing from orbit; a single
       * outlet's coding of a verbal spat is worth seeing when you are there.
       */
      const m = Number(p.props?.mentions ?? 0);
      const material = String(p.props?.class ?? "") === "material conflict";
      if (material && m >= 20) return RANGE.ALWAYS;
      if (m >= 10) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "tor_exits":
    case "rogue_netblocks": {
      // Sized and tiered by how much sits at a place: a hundred exits in one
      // datacentre is a landmark; three is local colour.
      const n = Number(p.props?.count ?? p.props?.netblocks ?? 0);
      if (n >= 40) return RANGE.ALWAYS;
      if (n >= 10) return RANGE.CONTINENTAL;
      if (n >= 3) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "ports": {
      // NGA's own size classes. The 135 large ports are the world's trade
      // map; the 1,784 very small ones are fishing harbours, seen up close.
      switch (String(p.props?.size ?? "")) {
        case "large":
          return RANGE.ALWAYS;
        case "medium":
          return RANGE.CONTINENTAL;
        case "small":
          return RANGE.REGIONAL;
      }
      return RANGE.LOCAL;
    }

    case "buoys": {
      /**
       * Wave height. A four-metre sea is worth seeing from orbit; a calm
       * coastal station reporting wind only is worth seeing when you are
       * looking at that coast.
       */
      const h = Number(p.props?.wave_height_m ?? 0);
      if (h >= 4 || p.props?.gale === true) return RANGE.ALWAYS;
      if (h >= 2.5) return RANGE.CONTINENTAL;
      if (h >= 1.25) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "ukraine_air_alerts":
      // Every active alert is current, and the layer is small.
      return RANGE.ALWAYS;

    case "disease_outbreaks":
      // WHO only publishes what matters; a handful of marks worldwide.
      return RANGE.ALWAYS;

    case "displacement_events": {
      // Ten thousand people moved is a crisis visible from orbit; four
      // figures is a regional fact; below that it is local detail.
      const n = Number(p.props?.figure ?? 0);
      if (n >= 10000) return RANGE.ALWAYS;
      if (n >= 1000) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "migrant_stock": {
      const role = String(p.props?.migration_role ?? "");
      if (role === "corridor") return RANGE.ALWAYS;
      if (role === "destination" || role === "origin") return RANGE.CONTINENTAL;
      return RANGE.LOCAL;
    }

    case "displacement": {
      // People hosted, log-ish tiers. A million is a crisis you can see from
      // orbit; fifty thousand is a regional fact.
      const n = Number(p.props?.displaced_total ?? 0);
      if (n >= 1e6) return RANGE.ALWAYS;
      if (n >= 250e3) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "gps_interference": {
      // A jamming zone is a strategic fact; an elevated cell is worth a look
      // once you are near it.
      return String(p.props?.level ?? "") === "high" ? RANGE.ALWAYS : RANGE.CONTINENTAL;
    }

    case "internet_outages": {
      /**
       * A curated outage — a shutdown, a cable cut, a grid failure — is the
       * thing to know about from anywhere. An automatically detected drop
       * that nobody has verified is a lead, not a finding.
       */
      const cause = String(p.props?.cause ?? "");
      const ongoing = Number(p.props?.ongoing ?? 0) > 0;
      if (cause !== "TRAFFIC_ANOMALY" || ongoing) return RANGE.ALWAYS;
      if (Number(p.props?.verified_anomalies ?? 0) > 0) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "eu_weather_alerts": {
      // Red is the thing to know about from anywhere; yellow is local advice.
      const n = Number(p.props?.level_num ?? 2);
      if (n >= 4) return RANGE.ALWAYS;
      if (n === 3) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "aurora": {
      /**
       * Probability as significance. A 40% cell is a band you could photograph
       * from a city; a 10% cell is a smudge on a dark-sky camera. The whole oval
       * would otherwise read as one uniform ring.
       */
      const pr = Number(p.props?.probability ?? 0);
      if (pr >= 40) return RANGE.ALWAYS;
      if (pr >= 20) return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "datacenters": {
      /**
       * Networks present, not floor space. A building where 500 networks meet is
       * a piece of the internet's skeleton; one with two is a regional facility.
       * This is the number PeeringDB exists to record and the only honest
       * measure of importance it gives us.
       */
      const nets = Number(p.props?.networks ?? 0);
      if (nets >= 100) return RANGE.ALWAYS;
      if (nets >= 20) return RANGE.CONTINENTAL;
      if (nets >= 5) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "dams": {
      // Height, the one comparable figure Wikidata carries for these. Many have
      // no usable value — Wikidata models "unknown" as a blank node — and those
      // fall to LOCAL rather than being hidden.
      const h = Number(p.props?.height_m ?? 0);
      if (h >= 150) return RANGE.ALWAYS;
      if (h >= 60) return RANGE.CONTINENTAL;
      if (h >= 20) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "arms_transfers": {
      const band = String(p.props?.dependence_band ?? "");
      if (band === "single") return RANGE.ALWAYS;
      if (band === "dual") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "alliances": {
      const band = String(p.props?.alliance_band ?? "");
      if (band === "networked") return RANGE.ALWAYS;
      if (band === "few") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "conflict_dyads": {
      const band = String(p.props?.conflict_band ?? "");
      if (band === "war") return RANGE.ALWAYS;
      if (band === "active") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "diplomatic_missions": {
      const band = String(p.props?.reach_band ?? "");
      if (band === "global") return RANGE.ALWAYS;
      if (band === "regional") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "fdi_positions": {
      const band = String(p.props?.dependence_band ?? "");
      if (band === "captive") return RANGE.ALWAYS;
      if (band === "concentrated") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "trade_by_mode":
      return RANGE.ALWAYS;

    case "grid_interconnectors":
      return p.props?.kind === "DC" ? RANGE.ALWAYS : RANGE.REGIONAL;

    case "gas_pipelines":
      return RANGE.REGIONAL;

    case "chokepoints": {
      const band = String(p.props?.traffic_band ?? "");
      if (band === "critical" || band === "high") return RANGE.ALWAYS;
      return RANGE.CONTINENTAL;
    }

    case "remittance_corridors": {
      const band = String(p.props?.dependence_band ?? "");
      if (band === "captive") return RANGE.ALWAYS;
      if (band === "concentrated") return RANGE.CONTINENTAL;
      return RANGE.REGIONAL;
    }

    case "ucdp_conflict": {
      /**
       * Fatalities as significance, which is UCDP's own unit. An event with a
       * hundred deaths is visible from orbit; a single-casualty incident needs
       * you to be looking at that country already.
       */
      const d = Number(p.props?.deaths ?? 0);
      if (d >= 50) return RANGE.ALWAYS;
      if (d >= 10) return RANGE.CONTINENTAL;
      if (d >= 1) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "adsb_civil": {
      /**
       * Altitude as significance. A cruising airliner is visible from a long way
       * out and is what "air traffic" means at a glance; something below 3,000
       * feet is on approach or taxiing and only matters when you are looking at
       * that airport.
       */
      const alt = Number(p.alt ?? 0);
      if (p.props?.emergency) return RANGE.ALWAYS;
      if (alt >= 9000) return RANGE.CONTINENTAL;
      if (alt >= 1000) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

    case "ais_vessels": {
      /**
       * Ten thousand vessels cannot all be drawn at globe view, so the question
       * is which ones earn the distance — and tonnage is the honest answer.
       * A 300 m tanker is infrastructure; a 12 m pleasure craft is not.
       *
       * Length is only known once a vessel's six-minute static broadcast has
       * been heard, so untyped vessels fall to LOCAL rather than being hidden
       * outright. They surface as soon as they identify themselves.
       */
      const len = Number(p.props?.length_m ?? 0);
      const type = String(p.props?.ship_type ?? "");
      if (type === "military" || type === "law enforcement") return RANGE.CONTINENTAL;
      if (len >= 200) return RANGE.CONTINENTAL;
      if (len >= 100) return RANGE.REGIONAL;
      return RANGE.LOCAL;
    }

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

/**
 * Which properties of a layer are worth colouring by, found from the data.
 *
 * A property qualifies if it is present on a reasonable share of points and has
 * FEW ENOUGH DISTINCT VALUES to be a legend rather than a list — colouring by
 * vessel name would produce ten thousand categories and no information.
 */
export function styleableProps(points: Point[]): string[] {
  if (!points.length) return [];
  const sample = points.length > 2000 ? points.slice(0, 2000) : points;
  const seen = new Map<string, Set<string>>();

  for (const p of sample) {
    for (const [k, v] of Object.entries(p.props ?? {})) {
      if (v == null || typeof v === "object") continue;
      let set = seen.get(k);
      if (!set) seen.set(k, (set = new Set()));
      // Stop counting past the useful ceiling — a high-cardinality field like a
      // vessel name would otherwise build a ten-thousand-entry set per refresh.
      if (set.size <= 40) set.add(String(v));
    }
  }

  return [...seen.entries()]
    .filter(([, set]) => set.size >= 2 && set.size <= 20)
    .map(([k]) => k)
    .sort();
}

/** Distinct values of a property, most common first, with counts. */
export function categoriesOf(
  points: Point[],
  prop: string,
  limit = 12,
): Array<{ value: string; count: number }> {
  const counts = new Map<string, number>();
  for (const p of points) {
    const v = p.props?.[prop];
    if (v == null || v === "") continue;
    const key = String(v);
    counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  return [...counts.entries()]
    .map(([value, count]) => ({ value, count }))
    .sort((a, b) => b.count - a.count)
    .slice(0, limit);
}
