/**
 * Billboard images — one small canvas per symbol, drawn once and reused.
 *
 * WHY THIS WORKS WHERE THE DECK.GL ATLAS DID NOT
 * Cesium's BillboardCollection accepts an HTMLCanvasElement directly as a
 * billboard `image`, and renders the whole collection with WebGL instancing.
 * deck.gl's IconLayer refuses a canvas AND is broken on globe projection
 * (issue #9554) — which is why five attempts at an icon atlas produced nothing.
 *
 * Here each symbol is its own small canvas rather than a packed sheet, because
 * Cesium builds and manages its own texture atlas internally from whatever
 * images you hand it. Packing them ourselves would duplicate work it already
 * does better.
 *
 * Icons are Lucide (ISC licence) — see src/icons/LICENSE.
 */

import planeSvg from "./icons/plane.svg?raw";
import satelliteSvg from "./icons/satellite.svg?raw";
import rocketSvg from "./icons/rocket.svg?raw";
import flameSvg from "./icons/flame.svg?raw";
import tornadoSvg from "./icons/tornado.svg?raw";
import mountainSvg from "./icons/mountain.svg?raw";
import circleDotSvg from "./icons/circle-dot.svg?raw";
import triangleAlertSvg from "./icons/triangle-alert.svg?raw";
import cloudLightningSvg from "./icons/cloud-lightning.svg?raw";
import dropletsSvg from "./icons/droplets.svg?raw";
import snowflakeSvg from "./icons/snowflake.svg?raw";
import windSvg from "./icons/wind.svg?raw";
import factorySvg from "./icons/factory.svg?raw";
import wifiOffSvg from "./icons/wifi-off.svg?raw";
import satelliteDishSvg from "./icons/satellite-dish.svg?raw";
import biohazardSvg from "./icons/biohazard.svg?raw";
import usersSvg from "./icons/users.svg?raw";
import wavesSvg from "./icons/waves.svg?raw";
import shieldAlertSvg from "./icons/shield-alert.svg?raw";
import routeSvg from "./icons/route.svg?raw";
import eyeOffSvg from "./icons/eye-off.svg?raw";
import chartSvg from "./icons/chart.svg?raw";
import newspaperSvg from "./icons/newspaper.svg?raw";
import videoSvg from "./icons/video.svg?raw";
import anchorSvg from "./icons/anchor.svg?raw";
import bugSvg from "./icons/bug.svg?raw";
import lockSvg from "./icons/lock.svg?raw";
import meteorSvg from "./icons/meteor.svg?raw";
import plugSvg from "./icons/plug.svg?raw";
import cableSvg from "./icons/cable.svg?raw";
import zapSvg from "./icons/zap.svg?raw";
import towerSvg from "./icons/tower-control.svg?raw";
import vesselSvg from "./icons/vessel.svg?raw";
import vesselDarkSvg from "./icons/vessel-dark.svg?raw";
import vesselPairSvg from "./icons/vessel-pair.svg?raw";

const SVGS: Record<string, string> = {
  // Top-down hulls, not Lucide's side-view ship. A side view rotated to a
  // compass heading reads as a boat lying on its side; every real AIS display
  // uses a hull seen from above precisely because it rotates truthfully.
  vessel: vesselSvg,
  "vessel-dark": vesselDarkSvg,
  "vessel-pair": vesselPairSvg,
  plane: planeSvg,
  satellite: satelliteSvg,
  rocket: rocketSvg,
  flame: flameSvg,
  tornado: tornadoSvg,
  mountain: mountainSvg,
  "circle-dot": circleDotSvg,
  "triangle-alert": triangleAlertSvg,
  "cloud-lightning": cloudLightningSvg,
  droplets: dropletsSvg,
  snowflake: snowflakeSvg,
  wind: windSvg,
  factory: factorySvg,
  "wifi-off": wifiOffSvg,
  "satellite-dish": satelliteDishSvg,
  biohazard: biohazardSvg,
  users: usersSvg,
  waves: wavesSvg,
  "shield-alert": shieldAlertSvg,
  route: routeSvg,
  "eye-off": eyeOffSvg,
  chart: chartSvg,
  newspaper: newspaperSvg,
  video: videoSvg,
  anchor: anchorSvg,
  bug: bugSvg,
  lock: lockSvg,
  meteor: meteorSvg,
  plug: plugSvg,
  cable: cableSvg,
  zap: zapSvg,
  "tower-control": towerSvg,
};

/** Every symbol name this module can draw. */
export const ICON_NAMES = Object.keys(SVGS);

/**
 * Every icon is rasterised at this size and then scaled down by Cesium to
 * whatever the symbol asks for (typically 20-40 px). Rasterising large and
 * shrinking keeps the strokes crisp; doing the reverse would blur them.
 */
export const BILLBOARD_PX = 96;

/**
 * How far an icon's "point" is from straight up, in degrees clockwise.
 *
 * Lucide's plane is drawn flying to the upper right, not upward. Without this
 * correction every aircraft would sit 45 degrees off its real heading — which is
 * subtle enough to look like a plausible bug in the ADS-B data rather than in
 * the renderer.
 */
const NOSE_OFFSET: Record<string, number> = { plane: 45 };

export function noseOffsetDeg(icon: string): number {
  return NOSE_OFFSET[icon] ?? 0;
}

/**
 * Cache key is icon+colour: Cesium tints nothing for us, so a red warning and
 * an orange warning are genuinely different images. Caching by the pair keeps
 * the number of textures bounded (12 icons x a handful of colours) instead of
 * one per marker.
 */
const cache = new Map<string, HTMLCanvasElement>();

/** Icons that rasterised with no visible pixels. Empty is the healthy state. */
const blank = new Set<string>();

/** Names of any icons that came out blank — checked once on startup. */
export function blankIcons(): string[] {
  return [...blank];
}

function rgb(c: [number, number, number]): string {
  return `rgb(${c[0]},${c[1]},${c[2]})`;
}

/**
 * Draw one icon into a canvas, in colour, with a soft dark halo behind it.
 *
 * The halo is not decoration: a 2px coloured stroke over a dark ocean or a
 * bright continent has almost no contrast either way. Drawing the glyph twice —
 * once thick and dark, once thin and coloured — makes it legible on both.
 */
export function billboardFor(icon: string, color: [number, number, number]): HTMLCanvasElement {
  const key = `${icon}|${color.join(",")}`;
  const hit = cache.get(key);
  if (hit) return hit;

  const canvas = document.createElement("canvas");
  canvas.width = BILLBOARD_PX;
  canvas.height = BILLBOARD_PX;
  const ctx = canvas.getContext("2d")!;

  const svg = SVGS[icon] ?? SVGS["circle-dot"];

  // Lucide draws on a 24x24 grid; scale into the canvas with padding so the
  // stroke and its halo are not clipped at the edges.
  const pad = BILLBOARD_PX * 0.16;
  const s = (BILLBOARD_PX - pad * 2) / 24;

  const paths = [...svg.matchAll(/\sd="([^"]+)"/g)].map((m) => m[1]);
  const circles = [...svg.matchAll(/<circle[^>]*cx="([\d.]+)"[^>]*cy="([\d.]+)"[^>]*r="([\d.]+)"/g)];

  const draw = (stroke: string, width: number) => {
    ctx.save();
    ctx.translate(pad, pad);
    ctx.scale(s, s);
    ctx.strokeStyle = stroke;
    ctx.lineWidth = width;
    ctx.lineCap = "round";
    ctx.lineJoin = "round";
    for (const d of paths) {
      try {
        ctx.stroke(new Path2D(d));
      } catch {
        /* one bad path must not lose the icon */
      }
    }
    for (const c of circles) {
      ctx.beginPath();
      ctx.arc(parseFloat(c[1]), parseFloat(c[2]), parseFloat(c[3]), 0, Math.PI * 2);
      ctx.stroke();
    }
    ctx.restore();
  };

  draw("rgba(0,0,0,0.85)", 5.5); // halo first
  draw(rgb(color), 2.4); // then the glyph on top

  // COUNT THE INK BEFORE HANDING THIS TO THE GPU.
  // Every icon failure in this project so far has been silent: a blank texture
  // and an empty globe look exactly like a feed with no data. One getImageData
  // per icon+colour pair (a few dozen, once each) turns that into a real error
  // with the name of the symbol that failed.
  const { data } = ctx.getImageData(0, 0, BILLBOARD_PX, BILLBOARD_PX);
  let ink = 0;
  for (let i = 3; i < data.length; i += 4) if (data[i] > 8) ink++;
  if (ink === 0) {
    blank.add(icon);
    console.error(`[billboards] "${icon}" rasterised blank — it will not render`);
  }

  cache.set(key, canvas);
  return canvas;
}

/** Number of distinct textures built so far — useful for spotting cache misuse. */
export function billboardCacheSize(): number {
  return cache.size;
}

/**
 * Icon names this module can actually draw.
 *
 * WHY THIS IS EXPORTED
 * billboardFor() falls back to circle-dot for an unknown name, which is the
 * right runtime behaviour and a terrible debugging experience: a symbol table
 * naming an icon that was never registered renders as a circle and looks
 * exactly like a deliberate design choice. That mistake has cost two rounds of
 * "the ships are still circles" already. main.ts checks the symbol table
 * against this at startup so the failure announces itself.
 */
export function hasIcon(name: string): boolean {
  return name in SVGS;
}
