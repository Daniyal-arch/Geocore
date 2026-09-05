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

const BASE = "/api";

async function get<T>(path: string): Promise<T> {
  const res = await fetch(`${BASE}${path}`);
  if (!res.ok) throw new Error(`${path} -> HTTP ${res.status}`);
  return res.json() as Promise<T>;
}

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

/** Feeds whose objects move — must match TrailSources in the Go store. */
export const TRAIL_SOURCES = ["adsb_military", "satellites"];
