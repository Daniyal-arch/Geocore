/**
 * Satellite propagation, in the browser.
 *
 * WHY THIS EXISTS RATHER THAN JUST ASKING THE SERVER
 * Propagated positions for 12,000 satellites are 3.2 MB, and all of them are
 * stale ten seconds later. The client was downloading, parsing and rebuilding
 * 3.2 MB every ten seconds — about 19 MB a minute — to keep dots moving.
 *
 * The orbits themselves are the same 12,000 objects expressed as RULES, and they
 * change only when CelesTrak revises them: every six hours, usually less. Fetch
 * those once and the browser can compute positions at frame rate, which is both
 * far cheaper and smoother than ten-second jumps.
 *
 * THIS IS A DELIBERATE PORT OF internal/feed/satellites.go propagate(). Keeping
 * the same model in both places is a real cost — two implementations to keep
 * honest — and it is paid so that the server can still answer /feeds/satellites
 * for any client that wants positions rather than orbits.
 *
 * ACCURACY: this is Keplerian two-body propagation, not SGP4. It ignores drag
 * and the Earth's oblateness, so it drifts from truth over hours and is fine
 * over the minutes between element refreshes. It is exactly what the server was
 * already doing, so nothing regressed by moving it here.
 */

export interface OrbitElement {
  CONSTELLATION?: string;
  OBJECT_NAME: string;
  OBJECT_ID: string;
  NORAD_CAT_ID: number;
  EPOCH: string;
  MEAN_MOTION: number; // revolutions per day
  ECCENTRICITY: number;
  INCLINATION: number; // degrees
  RA_OF_ASC_NODE: number; // degrees
  ARG_OF_PERICENTER: number; // degrees
  MEAN_ANOMALY: number; // degrees
}

/** A propagated satellite. Altitude is metres, to match feed.Point. */
export interface SatPosition {
  lat: number;
  lon: number;
  altM: number;
}

const MU_EARTH = 398600.4418; // km^3/s^2
const R_EARTH = 6378.137; // km
const TWO_PI = Math.PI * 2;
const DEG2RAD = Math.PI / 180;

/**
 * Epochs are parsed ONCE and cached on the element.
 *
 * Date parsing dominated the first version of this: 12,000 Date constructions
 * per frame is far more expensive than the trigonometry they feed.
 */
const epochCache = new WeakMap<OrbitElement, number>();

function epochMs(e: OrbitElement): number {
  const hit = epochCache.get(e);
  if (hit !== undefined) return hit;

  // CelesTrak emits "2026-09-07T12:34:56.789012" with NO timezone suffix, and it
  // is UTC. Passing that to Date() unqualified makes the browser read it as
  // LOCAL time — a silent error of hours that shifts every satellite around the
  // planet, and one that is invisible to anyone testing in UTC.
  const iso = e.EPOCH.endsWith("Z") ? e.EPOCH : e.EPOCH + "Z";
  const ms = Date.parse(iso);
  const val = Number.isFinite(ms) ? ms : NaN;
  epochCache.set(e, val);
  return val;
}

/** Greenwich Mean Sidereal Time, radians. */
function gmst(atMs: number): number {
  const jd = atMs / 86400000 + 2440587.5;
  const d = jd - 2451545.0;
  let g = 280.46061837 + 360.98564736629 * d;
  g %= 360;
  if (g < 0) g += 360;
  return g * DEG2RAD;
}

/**
 * Position of one satellite at a moment. Returns null when the element is
 * unusable — a bad epoch or a non-positive mean motion.
 */
export function propagate(e: OrbitElement, atMs: number): SatPosition | null {
  if (!(e.MEAN_MOTION > 0)) return null;

  const ep = epochMs(e);
  if (!Number.isFinite(ep)) return null;

  // Mean motion: revolutions/day -> radians/second.
  const n = (e.MEAN_MOTION * TWO_PI) / 86400;

  // Semi-major axis from mean motion (Kepler's third law).
  const a = Math.cbrt(MU_EARTH / (n * n));

  // Advance the mean anomaly to the requested time.
  const dt = (atMs - ep) / 1000;
  let M = e.MEAN_ANOMALY * DEG2RAD + n * dt;
  M %= TWO_PI;
  if (M < 0) M += TWO_PI;

  // Solve Kepler's equation M = E - e·sin(E) by Newton-Raphson.
  const ecc = e.ECCENTRICITY;
  let E = M;
  for (let i = 0; i < 12; i++) {
    const delta = (E - ecc * Math.sin(E) - M) / (1 - ecc * Math.cos(E));
    E -= delta;
    if (Math.abs(delta) < 1e-10) break;
  }

  const v =
    2 *
    Math.atan2(Math.sqrt(1 + ecc) * Math.sin(E / 2), Math.sqrt(1 - ecc) * Math.cos(E / 2));
  const r = a * (1 - ecc * Math.cos(E));

  const argp = e.ARG_OF_PERICENTER * DEG2RAD;
  const inc = e.INCLINATION * DEG2RAD;
  const raan = e.RA_OF_ASC_NODE * DEG2RAD;
  const u = argp + v;

  const cosR = Math.cos(raan);
  const sinR = Math.sin(raan);
  const cosU = Math.cos(u);
  const sinU = Math.sin(u);
  const cosI = Math.cos(inc);

  const xi = r * (cosR * cosU - sinR * sinU * cosI);
  const yi = r * (sinR * cosU + cosR * sinU * cosI);
  const zi = r * (sinU * Math.sin(inc));

  // Inertial -> Earth-fixed by rotating through GMST. Without this every
  // satellite appears frozen over one meridian while the planet turns beneath.
  const g = gmst(atMs);
  const cosG = Math.cos(g);
  const sinG = Math.sin(g);
  const xf = xi * cosG + yi * sinG;
  const yf = -xi * sinG + yi * cosG;

  const lat = Math.atan2(zi, Math.hypot(xf, yf)) / DEG2RAD;
  let lon = Math.atan2(yf, xf) / DEG2RAD;
  while (lon > 180) lon -= 360;
  while (lon < -180) lon += 360;

  return { lat, lon, altM: (r - R_EARTH) * 1000 };
}
