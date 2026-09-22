/**
 * Client-side "which country is this point in", built from the same
 * Natural Earth 1:110m rings the boundary highlight and the borders
 * basemap already draw. Point-in-polygon locally means a globe click
 * resolves to a country instantly, with no request per click.
 */

export interface CountryBoundary {
  iso3: string;
  rings: [number, number][][];
}

interface IndexedCountry {
  iso3: string;
  rings: [number, number][][];
  bbox: [number, number, number, number]; // minLon, minLat, maxLon, maxLat
}

function ringCrossings(lon: number, lat: number, ring: [number, number][]): number {
  let crossings = 0;
  for (let i = 0, j = ring.length - 1; i < ring.length; j = i++) {
    const [xi, yi] = ring[i];
    const [xj, yj] = ring[j];
    const straddles = yi > lat !== yj > lat;
    if (straddles && lon < ((xj - xi) * (lat - yi)) / (yj - yi) + xi) crossings++;
  }
  return crossings;
}

function bboxOf(rings: [number, number][][]): [number, number, number, number] {
  let minLon = 180, minLat = 90, maxLon = -180, maxLat = -90;
  for (const ring of rings) {
    for (const [lon, lat] of ring) {
      if (lon < minLon) minLon = lon;
      if (lon > maxLon) maxLon = lon;
      if (lat < minLat) minLat = lat;
      if (lat > maxLat) maxLat = lat;
    }
  }
  return [minLon, minLat, maxLon, maxLat];
}

export function buildCountryIndex(list: CountryBoundary[]): IndexedCountry[] {
  return list.map((cb) => ({ iso3: cb.iso3, rings: cb.rings, bbox: bboxOf(cb.rings) }));
}

/**
 * Even-odd crossing count summed across every ring of a country — this is
 * what correctly excludes an enclave (Lesotho's hole in South Africa)
 * without needing the source data to mark which ring is a hole: a point
 * inside the hole crosses the hole's own ring one extra time, flipping the
 * parity back to "outside".
 */
export function countryAt(index: IndexedCountry[], lon: number, lat: number): string | null {
  for (const c of index) {
    const [minLon, minLat, maxLon, maxLat] = c.bbox;
    if (lon < minLon || lon > maxLon || lat < minLat || lat > maxLat) continue;
    let crossings = 0;
    for (const ring of c.rings) crossings += ringCrossings(lon, lat, ring);
    if (crossings % 2 === 1) return c.iso3;
  }
  return null;
}
