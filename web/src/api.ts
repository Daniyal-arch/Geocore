// Typed client for the Go API.
//
// These mirror internal/feed.Point, store.Snapshot and store.Trail. Hand-written
// because there are only a few — if the API grows, generate from /openapi.json
// rather than maintaining this by hand.

export interface Point {
  id: string;
  lat: number;
  lon: number;
  label?: string;
  /** Metres. Optional — a satellite has one, an epicentre does not. */
  alt?: number;
  time: string;
  props?: Record<string, unknown>;
}

export interface FeedStatus {
  source: string;
  count: number;
  updated_at: string;
  error?: string;
  /** How often the server refreshes this feed upstream, in seconds. */
  interval_seconds?: number;
  /** When this feed last returned any data at all. Absent if it never has. */
  last_data?: string;
  /** Consecutive polls that came back empty. */
  empty_polls?: number;
}

export interface FeedsResponse {
  feeds: FeedStatus[];
  total: number;
}

export interface PointsResponse {
  source: string;
  count: number;
  updated_at: string;
  points: Point[];
}

export interface TrailPoint {
  lat: number;
  lon: number;
  alt?: number;
  time: string;
}

export interface Trail {
  id: string;
  label?: string;
  path: TrailPoint[];
  last_seen: string;
}

export interface TrailsResponse {
  source: string;
  count: number;
  trails: Trail[];
}

/** A [longitude, latitude] pair — GeoJSON order. */
export type Coord = [number, number];

/**
 * Line geometry: a cable, a border, a lane. Segments are SEPARATE runs and must
 * stay that way — a cable crossing the antimeridian arrives pre-split, and
 * joining the pieces draws a line back across the planet.
 */
export interface Route {
  id: string;
  label?: string;
  segments: Coord[][];
  props?: Record<string, unknown>;
}

export interface RoutesResponse {
  source: string;
  count: number;
  routes: Route[];
}

/**
 * A raster layer. The server carries the ADDRESS, not the data — deforestation
 * alerts are 10 m resolution worldwide, which is tens of millions of points a
 * day and already tiled by the publisher.
 */
export interface Overlay {
  id: string;
  label: string;
  url: string;
  max_zoom: number;
  credit: string;
  description: string;
  updated: string;
}

const BASE = "/api";

async function get<T>(path: string): Promise<T> {
  const res = await fetch(`${BASE}${path}`);
  if (!res.ok) throw new Error(`${path} -> HTTP ${res.status}`);
  return res.json() as Promise<T>;
}

export const listOverlays = () =>
  get<{ overlays: Overlay[]; total: number }>("/overlays");

export const listFeeds = () => get<FeedsResponse>("/feeds");

export const getPoints = (source: string) =>
  get<PointsResponse>(`/feeds/${encodeURIComponent(source)}`);

export const getTrails = (source: string) =>
  get<TrailsResponse>(`/feeds/${encodeURIComponent(source)}/trails`);

/**
 * Fetch every feed in parallel.
 *
 * allSettled, not all: one failing feed must not blank the map. A feed that
 * errors contributes no points and the rest still render — matching the Go
 * poller's own fail-soft behaviour.
 */
export async function getAllPoints(sources: string[]): Promise<Map<string, Point[]>> {
  const results = await Promise.allSettled(sources.map(getPoints));
  const out = new Map<string, Point[]>();
  results.forEach((r, i) => {
    if (r.status === "fulfilled") out.set(sources[i], r.value.points ?? []);
    else {
      console.warn(`feed ${sources[i]} failed:`, r.reason);
      out.set(sources[i], []);
    }
  });
  return out;
}

/**
 * Fetch trails for the feeds that have them.
 *
 * Only moving feeds record history server-side; asking for the rest returns an
 * empty list, so this is safe to call for anything but wasteful. The caller
 * passes only the sources worth requesting.
 */
export async function getAllTrails(sources: string[]): Promise<Map<string, Trail[]>> {
  const results = await Promise.allSettled(sources.map(getTrails));
  const out = new Map<string, Trail[]>();
  results.forEach((r, i) => {
    if (r.status === "fulfilled" && r.value.trails?.length) {
      out.set(sources[i], r.value.trails);
    }
  });
  return out;
}

/**
 * Points inside a bounding box, filtered SERVER-SIDE.
 *
 * This is what makes a per-layer detail view affordable. The whole-layer
 * endpoint returns 12,000 fires or 9,000 vessels regardless of where you are
 * looking; this returns only what is on screen, so the browser can afford to
 * draw all of it properly instead of a thinned sample.
 */
export const getBbox = (
  source: string,
  b: { minLon: number; minLat: number; maxLon: number; maxLat: number },
) =>
  get<PointsResponse>(
    `/feeds/${encodeURIComponent(source)}/bbox` +
      `?min_lon=${b.minLon}&min_lat=${b.minLat}&max_lon=${b.maxLon}&max_lat=${b.maxLat}`,
  );

/**
 * The MODEL behind a feed, instead of its positions.
 *
 * Only satellites publish one today. See orbits.ts for why this matters: it is
 * the difference between 3.2 MB every ten seconds and 2 MB every six hours.
 */
/**
 * A value with no place. Indices, prices, the odds on a question: real inputs,
 * none of them anywhere, so they are never points. They ship as elements and
 * draw as a strip under the Economy heading. Same series contract as a point.
 */
export interface Gauge {
  id: string;
  label: string;
  value: number;
  unit?: string;
  change_pct?: number;
  series?: Record<string, number>;
  note?: string;
  link?: string;
  time: string;
}

/** One store change, as announced on /events. Carries a version, never data. */
export interface StoreChange {
  source: string;
  kind: "points" | "routes" | "elements";
  version: number;
  count: number;
  error?: string;
  at: string;
}

/**
 * Subscribe to the server's change stream (Server-Sent Events).
 *
 * The server sends one `sync` event with the current version of every part,
 * then a `change` event whenever a part moves. EventSource reconnects on its
 * own and sends Last-Event-ID, and the next `sync` brings the client up to
 * date, so there is no resume logic here. A `resync` event means the server
 * dropped this client for falling behind; the reconnect handles it.
 *
 * Returns a function that closes the stream.
 */
export function subscribeChanges(h: {
  onSync: (changes: StoreChange[]) => void;
  onChange: (change: StoreChange) => void;
  onStatus: (open: boolean) => void;
}): () => void {
  if (typeof EventSource === "undefined") {
    h.onStatus(false);
    return () => {};
  }
  const es = new EventSource(`${BASE}/events`);
  es.addEventListener("sync", (e) => {
    try {
      h.onSync((JSON.parse((e as MessageEvent).data).changes ?? []) as StoreChange[]);
    } catch (err) {
      console.warn("[events] bad sync event", err);
    }
  });
  es.addEventListener("change", (e) => {
    try {
      h.onChange(JSON.parse((e as MessageEvent).data) as StoreChange);
    } catch (err) {
      console.warn("[events] bad change event", err);
    }
  });
  es.onopen = () => h.onStatus(true);
  es.onerror = () => h.onStatus(false); // EventSource retries by itself
  return () => es.close();
}

export const getElements = <T>(source: string) =>
  get<T>(`/feeds/${encodeURIComponent(source)}/elements`);

export const getRoutes = (source: string) =>
  get<RoutesResponse>(`/feeds/${encodeURIComponent(source)}/routes`);

/**
 * Fetch line geometry for the feeds that have it.
 *
 * allSettled for the same reason as points: a failed route fetch must not blank
 * the layers that loaded.
 */
export async function getAllRoutes(sources: string[]): Promise<Map<string, Route[]>> {
  const results = await Promise.allSettled(sources.map(getRoutes));
  const out = new Map<string, Route[]>();
  results.forEach((r, i) => {
    if (r.status === "fulfilled" && r.value.routes?.length) {
      out.set(sources[i], r.value.routes);
    }
  });
  return out;
}

/** Feeds that carry line geometry — must match the Router implementers in Go. */
/**
 * Feeds whose line geometry the client fetches.
 *
 * THIS LIST IS THE WHOLE MECHANISM, and a source implementing FetchRoutes
 * while missing from it publishes outlines nobody ever asks for. Both sigmets
 * and the Ukraine front line shipped that way: the server was serving 139 and
 * 116 outlines respectively, /feeds/<source>/routes answered correctly, and
 * the globe drew none of them, silently and with no error anywhere.
 *
 * For an area layer the shape IS the claim — a SIGMET is a region, a TFR is a
 * ring, a front line is a line — so a mark at the centre without its outline
 * is the least useful half of the answer.
 */
export const ROUTE_SOURCES = [
  "submarine_cables",
  "sigmets",
  "ukraine_frontline",
  "faa_tfr",
  "eez",
  "river_basins",
  "water_stress",
  "transboundary_basins",
  // Relationship layers: every route is a two-point arc between countries,
  // and the same arcs feed the country profile (see profile.ts).
  "china_projects",
  "donor_projects",
  "arms_transfers",
  "alliances",
  "trade_partners",
  "migrant_stock",
  "diplomatic_missions",
  "conflict_dyads",
  "fdi_positions",
  "remittance_corridors",
  "un_votes",
  "trade_by_mode",
  "shipping_lanes",
  "road_corridors",
  "grid_interconnectors",
  "gas_pipelines",
];

/**
 * The layers a country profile draws on. Kept in step with
 * internal/graph's registry; /graph reports the live list.
 */
export const GRAPH_SOURCES = [
  "china_projects",
  "arms_transfers",
  "alliances",
  "trade_partners",
  "migrant_stock",
  "donor_projects",
  "conflict_dyads",
  "diplomatic_missions",
  "fdi_positions",
  "remittance_corridors",
  "un_votes",
  // Infrastructure relations. gas_pipelines/grid_interconnectors/shipping_lanes
  // carry real geometry already (Suez-routed lanes, actual cable paths) --
  // profile.ts narrows them to this country's own edges but scene.ts's
  // RELATIONSHIP_SOURCES does NOT include them, so their existing rendering
  // is left alone rather than re-arced.
  "gas_pipelines",
  "grid_interconnectors",
  "shipping_lanes",
  "trade_by_mode",
];

/** Feeds whose objects move — must match TrailSources in the Go store. */
export const TRAIL_SOURCES = ["adsb_military", "satellites", "ais_vessels"];

/** One candidate from the place search. */
export interface Place {
  name: string;
  lat: number;
  lon: number;
  kind?: string;
  south?: number;
  north?: number;
  west?: number;
  east?: number;
}

export interface SearchResponse {
  query: string;
  results: Place[];
}

/**
 * Look a place up by name.
 *
 * Goes to our own server rather than to a gazetteer directly: Nominatim asks
 * for one request per second from an identified application, which a page full
 * of tabs cannot honour and cannot even identify itself for. The server waits
 * in that queue on our behalf and caches the answer.
 */
export const searchPlaces = (q: string) =>
  get<SearchResponse>(`/search?q=${encodeURIComponent(q)}`);

// ------------------------------------------------------------ country graph

export interface Country {
  iso3: string;
  iso2: string;
  name: string;
  capital?: string;
  lat: number;
  lon: number;
  region?: string;
  income?: string;
}

export interface GraphEdge {
  source: string;
  route_id: string;
  from: string;
  from_iso3: string;
  to: string;
  to_iso3: string;
  label?: string;
  value: number;
  unit?: string;
  share_pct?: number;
  share_after_pct?: number;
  year?: string;
  removed?: boolean;
  props?: Record<string, unknown>;
}

export interface GraphLayer {
  source: string;
  label: string;
  outbound: GraphEdge[];
  inbound: GraphEdge[];
  summary?: Record<string, unknown>;
  band_key?: string;
  band?: string;
  band_after?: string;
  coverage_pct?: number;
  removed_edges: number;
  note?: string;
}

export interface GraphProfile {
  country: Country;
  layers: GraphLayer[];
  excluded?: string[];
  closed?: string[];
  edges: number;
  note: string;
}

export const listCountries = () =>
  get<{ countries: Country[] }>("/countries").then((r) => r.countries);

/** Simplified outline for one country, for highlighting a profile's subject. */
export const getCountryBoundary = (iso3: string) =>
  get<{ iso3: string; rings: Coord[][] }>(`/countries/${encodeURIComponent(iso3)}/boundary`);

export interface CountryBoundary {
  iso3: string;
  rings: Coord[][];
}

/**
 * Every country's outline in one call — for the borders basemap layer and
 * for resolving a globe click to a country client-side (point-in-polygon
 * against these rings), rather than a network round trip per click.
 */
export const getAllBoundaries = () =>
  get<{ countries: CountryBoundary[] }>("/countries/boundaries").then((r) => r.countries);

/**
 * One country's relationships, with the what-if applied server-side.
 * `exclude` removes partner countries from every layer; `close` removes
 * single edges as "<source>:<route_id>".
 */
export const getGraph = (iso3: string, opt: { exclude?: string[]; close?: string[] } = {}) => {
  const q = new URLSearchParams();
  if (opt.exclude?.length) q.set("exclude", opt.exclude.join(","));
  if (opt.close?.length) q.set("close", opt.close.join(","));
  const qs = q.toString();
  return get<GraphProfile>(`/graph/${encodeURIComponent(iso3)}${qs ? `?${qs}` : ""}`);
};
