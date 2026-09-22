/**
 * The 3D globe, rendered with CesiumJS.
 *
 * WHY CESIUM AND NOT DECK.GL
 * deck.gl's GlobeView is experimental, and IconLayer does not work on it at all
 * (deck.gl issue #9554, still open against v9.1.0). Six attempts at an icon
 * atlas produced nothing visible, and the TextLayer/emoji fallback failed too —
 * only geometry layers draw on that projection, which is why everything ended up
 * as circles no matter what was asked for.
 *
 * Cesium was built for exactly this: a real perspective camera on a real
 * ellipsoid, with BillboardCollection drawing thousands of textured markers in
 * one instanced call. It is also what gods-eye-view uses, which is a reasonable
 * signal given the same requirements.
 *
 * The trade is bundle size — Cesium is several megabytes — paid once and cached
 * by the browser. In a production build vite-plugin-cesium keeps it out of our
 * bundle entirely and loads the prebuilt library from a script tag, so our own
 * code stays around 17 kB.
 */

import {
  ArcType,
  BillboardCollection,
  Cartesian2,
  CameraEventType,
  Cartesian3,
  Rectangle,
  Cartographic,
  Math as CesiumMath,
  Color,
  ColorGeometryInstanceAttribute,
  Credit,
  BoundingSphere,
  GeometryInstance,
  DistanceDisplayCondition,
  Ellipsoid,
  HeightReference,
  HorizontalOrigin,
  ImageryLayer,
  Ion,
  Material,
  NearFarScalar,
  Occluder,
  PointPrimitiveCollection,
  PolylineCollection,
  EllipsoidGeodesic,
  PolygonGeometry,
  PolygonHierarchy,
  PerInstanceColorAppearance,
  PolylineColorAppearance,
  PolylineGeometry,
  PerspectiveFrustum,
  Primitive,
  SceneMode,
  UrlTemplateImageryProvider,
  SingleTileImageryProvider,
  VerticalOrigin,
  Viewer,
} from "cesium";
// NOTE: widgets.css is injected by vite-plugin-cesium in both dev and build.
// Importing it here as well shipped the same 30 kB twice.

import type { Billboard, PointPrimitive, Polyline, OrthographicOffCenterFrustum } from "cesium";
import type { Point, Route, Trail } from "./api";
import { propagate, type OrbitElement } from "./orbits";
import { symbolFor, sizeFor, colorFor, rangeFor, isFiltered, RANGE } from "./symbols";
import { billboardFor, BILLBOARD_PX, noseOffsetDeg, billboardCacheSize } from "./billboards";

/**
 * No Cesium Ion account is used anywhere in this app: imagery is CARTO, terrain
 * is the plain ellipsoid, and the star field ships with the package. Blanking
 * the token is deliberate — if some future change starts pulling an Ion asset it
 * will fail loudly here rather than quietly burning someone else's demo quota.
 */
Ion.defaultAccessToken = "";

/**
 * Ground markers are CLAMPED, not lifted.
 *
 * The obvious fix for markers z-fighting with the globe is to nudge them a few
 * kilometres up. It works at world zoom and falls apart the moment you zoom into
 * a country: a 12 km lift seen at an angle puts an earthquake visibly off its
 * own epicentre, and at city zoom it is a quarter of the screen. CLAMP_TO_GROUND
 * is Cesium's own mechanism for this — it pins the billboard to the surface and
 * handles the depth offset itself, at every zoom.
 */
const CLAMPED = HeightReference.CLAMP_TO_GROUND;

/**
 * Altitude exaggeration for aircraft and the detail view — a plain multiplier
 * with a hard ceiling, because an uncapped one once threw orbits out to five
 * Earth radii. Satellites do NOT use this; see orbitHeight, which is a designed
 * view rather than a scale factor.
 */
export const ALT_EXAGGERATION = 3;
const MAX_VISUAL_ALT = 2_400_000;

/**
 * The satellite "spread" view, in three numbers.
 *
 * WHY NOT A MULTIPLIER
 * x1 is true and looks painted on: at globe range Starlink is 8% of an Earth
 * radius up, a few pixels off the limb. x3 was tried and failed in two
 * unrelated ways at once, which is the tell that a single factor is the wrong
 * tool:
 *
 *   - The LEO shell went fuzzy. Starlink spans 340–570 km, a shell ~230 km
 *     thick; tripling the altitude triples the thickness too, and a 700 km
 *     band reads as a cloud rather than a ring.
 *   - The outer orbits landed near the camera. Even compressed, GEO came out
 *     at ~3.8 Earth radii while the globe-view camera sits at ~5, so the GEO
 *     ring and the GPS shell were scattered across the viewport IN FRONT of
 *     the planet — confetti in the corners.
 *
 * So: LIFT the low shell by a constant, which moves it off the surface without
 * changing its thickness, and PULL IN everything above it so all three
 * populations sit inside the frame, in order.
 *
 *   Starlink     550 km  ->   1,150 km   (1.18 R)   tight shell, clear of the limb
 *   ISS          420 km  ->   1,020 km   (1.16 R)
 *   Iridium      780 km  ->   1,380 km   (1.22 R)
 *   GPS       20,200 km  ->   4,690 km   (1.74 R)   a distinct outer shell
 *   Galileo   23,220 km  ->   5,040 km   (1.79 R)
 *   GEO       35,786 km  ->   6,490 km   (2.02 R)   a ring, and in frame
 *
 * Continuous at the knee, monotonic throughout — nothing overtakes anything.
 * The tooltip carries the true altitude; this is only where the mark is drawn.
 */
const ORBIT_LIFT = 600_000; // added to everything below the knee
const ORBIT_KNEE = 2_000_000; // true altitude at which compression begins
const ORBIT_SQUEEZE = 0.115; // slope above the knee

const DEG = Math.PI / 180;

/** Interleave a flat [lon, lat, ...] list with a constant height. */
function withHeight(flat: number[], h: number): number[] {
  const out: number[] = [];
  for (let i = 0; i < flat.length; i += 2) out.push(flat[i], flat[i + 1], h);
  return out;
}

/**
 * Cables sit just above the ellipsoid, not on it.
 *
 * At exactly zero a polyline shares a plane with the globe surface and z-fights
 * into a dashed, shimmering mess. Six hundred metres is invisible at any zoom
 * this layer is read at and puts the line cleanly in front.
 */
const ROUTE_HEIGHT = 600;

/**
 * The eleven "who sends what to whom" layers a country profile is built
 * around — arms, trade, aid, alliances and the rest — drawn as rising arcs
 * rather than the flat line every other Route gets. Exported so main.ts can
 * tell a relationship arc apart from a cable or a hazard outline when a
 * click lands on one, without scene.ts having to know what main.ts does
 * with that answer.
 */
export const RELATIONSHIP_SOURCES = new Set([
  "china_projects",
  "donor_projects",
  "arms_transfers",
  "alliances",
  "trade_partners",
  "migrant_stock",
  "conflict_dyads",
  "diplomatic_missions",
  "fdi_positions",
  "remittance_corridors",
  "un_votes",
]);

/**
 * Which of the three visual/narrative shapes (see the legend) each
 * relationship layer draws as. Exported alongside RELATIONSHIP_SOURCES so
 * a detail card built outside scene.ts can carry the same "Flow"/"Bond"/
 * "Conflict" badge the map's own line style already shows.
 */
export type RelationKind = "flow" | "bond" | "conflict";
export const RELATION_KIND: Record<string, RelationKind> = {
  china_projects: "flow",
  donor_projects: "flow",
  trade_partners: "flow",
  fdi_positions: "flow",
  remittance_corridors: "flow",
  alliances: "bond",
  diplomatic_missions: "bond",
  un_votes: "bond",
  migrant_stock: "bond",
  arms_transfers: "conflict",
  conflict_dyads: "conflict",
};


export interface Picked {
  source: string;
  /** Set when a marker was picked. */
  point?: Point;
  /** Set when line geometry was picked. */
  route?: Route;
}

/** Everything needed to put the camera back exactly where it was. */
export interface CameraView {
  lon: number;
  lat: number;
  height: number;
  heading: number;
  pitch: number;
}

export type MapMode = "3d" | "2d";

export interface Scene {
  viewer: Viewer;
  /** Replace every marker and line. Called on each refresh. */
  /**
   * Rebuild changed layers. `stamps` is each source's updated_at from the API —
   * a source whose stamp has not moved is skipped entirely.
   */
  sync(
    data: Map<string, Point[]>,
    trails: Map<string, Trail[]>,
    visible: Set<string>,
    exaggerate: boolean,
    stamps: Map<string, string>,
    styleRevs: Map<string, number>,
  ): void;
  /**
   * Fires on click: the thing under the cursor, or null for empty space.
   * `ground` is the clicked lon/lat on the globe surface itself, whether or
   * not anything was also picked there — the caller uses it to resolve
   * which country an empty-space click landed in.
   */
  onSelect(cb: (hit: Picked | null, x: number, y: number, ground: { lon: number; lat: number } | null) => void): void;
  /** Build line geometry. Called once per source; cheap to call again. */
  setRoutes(routes: Map<string, Route[]>): void;
  /** Highlight (or, with null, clear) one country's outline. */
  setCountryBoundary(rings: number[][][] | null): void;
  /** Load every country's outline, for the borders basemap layer. */
  setBorders(countries: { iso3: string; rings: number[][][] }[]): void;
  showBorders(on: boolean): void;
  /** Fade every relationship arc except the one clicked; clearArcHighlight puts them all back. */
  highlightArc(source: string, routeId: string): void;
  clearArcHighlight(): void;
  setSpinning(on: boolean): void;
  /** How many markers the current camera distance actually lets through. */
  /**
   * Fly somewhere named. A box frames it; a bare point needs a height.
   *
   * Nominatim gives a box for almost everything, and it is the better input:
   * flying to the centroid of the Taiwan Strait at a fixed altitude either
   * buries you in water or leaves you in orbit, depending on the constant
   * picked, whereas the box is the right size by construction.
   */
  flyTo(to: {
    lat: number;
    lon: number;
    south?: number;
    north?: number;
    west?: number;
    east?: number;
  }): void;
  /** Where the camera is, for the URL. */
  cameraView(): CameraView;
  /** Put the camera back, without animating — used when restoring a link. */
  setCameraView(v: CameraView): void;
  mapMode(): MapMode;
  setMapMode(mode: MapMode): void;
  /** Resize to the available workspace, fitting distant globe views. */
  resizeView(): void;
  resetView(): void;
  visibleCount(): number;
  /**
   * How many primitives actually EXIST right now.
   *
   * Separate from visibleCount because the gap between them is the thing worth
   * watching: marks drawn is a property of the view, marks built is a cost
   * paid every frame whether or not anything is on screen.
   */
  builtCount(): number;
  /** Fires (throttled) whenever the camera settles somewhere new. */
  onCameraChange(cb: () => void): void;
  /** Fires when the user takes the camera — the caller stops the idle spin. */
  onInteract(cb: () => void): void;
  onHover(cb: (hit: Picked | null, x: number, y: number) => void): void;
  /** Fires if the render loop throws. Cesium stops drawing when this happens. */
  onError(cb: (message: string) => void): void;
  /** Switch to the next basemap; returns the one now showing. */
  nextBasemap(): Basemap;
  /**
   * Draw one layer in full detail, with icons and no distance tiering.
   * Pass an empty array to clear. Only one layer is ever in detail at a time.
   */
  setDetail(source: string | null, points: Point[], exaggerate: boolean): void;
  /** The camera's current view bounds, for a bbox request. */
  viewBounds(): { minLon: number; minLat: number; maxLon: number; maxLat: number } | null;
  /**
   * Drive the satellite layer from ORBITS rather than positions.
   *
   * Built once, then advanced in place — no rebuild, no refetch.
   */
  setOrbits(els: OrbitElement[], visible: boolean): void;
  /**
   * Draw the orbit path of one satellite, by NORAD id. null clears it.
   *
   * Space stations always have one; this is for whichever else was clicked.
   */
  focusOrbit(noradId: number | null): void;
  /** Draw satellites in the spread view, or at true altitude. */
  setOrbitExaggeration(on: boolean): void;
  /** Register a raster overlay. Added hidden; toggle with showOverlay. */
  addOverlay(id: string, url: string, maxZoom: number, credit: string): void;
  showOverlay(id: string, on: boolean): void;
}

export interface Basemap {
  id: string;
  label: string;
  url: string;
  maximumLevel: number;
  credit: string;
  /** Shown under tiles that have not loaded yet. Match the imagery or it flashes. */
  base: [number, number, number];
  /**
   * true: `base` IS the whole basemap, not just its loading colour — one
   * flat tile stretched over the globe, no network request ever made. Used
   * for the "black" option: a pure-black data canvas is a real, common
   * request for a globe whose content is arcs and points, and needs no
   * imagery provider at all to deliver, which is also the cheapest and
   * most keyless basemap this app can offer.
   */
  solid?: boolean;
}

/**
 * Basemaps, best first. All keyless — no Cesium Ion, no Esri key, no CARTO key.
 *
 * CARTO USED TO BE HERE AND CANNOT COME BACK: it now stamps "API KEY REQUIRED"
 * diagonally across every anonymous tile. The tiles still return HTTP 200, so no
 * amount of error handling detects it — it is only visible by looking at one.
 *
 * Satellite leads because a real-Earth globe is what makes this read as a view
 * of the planet rather than a diagram of it, and because saturated markers need
 * something with tonal range underneath them. The grey canvas that was here
 * before is technically fine and visually flat: pale blue-grey at world zoom,
 * which is what "dull" meant.
 */
export const BASEMAPS: Basemap[] = [
  {
    id: "satellite",
    label: "satellite",
    url:
      "https://services.arcgisonline.com/ArcGIS/rest/services/" +
      "World_Imagery/MapServer/tile/{z}/{y}/{x}",
    maximumLevel: 19,
    credit: "Esri, Maxar, Earthstar Geographics",
    base: [10, 22, 38],
  },
  {
    id: "night",
    label: "night lights",
    // NASA Black Marble. Deep navy oceans, gold city lights — the actual
    // "god's eye view" look, and the closest match to this UI.
    //
    // CAPPED AT LEVEL 8: that is all GIBS publishes for this layer, so zooming
    // past a large region gives you blurry upscaling. It is a planet-scale mood
    // layer, not a street map, and it is listed second for that reason.
    url:
      "https://gibs.earthdata.nasa.gov/wmts/epsg3857/best/VIIRS_CityLights_2012/" +
      "default/default/GoogleMapsCompatible_Level8/{z}/{y}/{x}.jpeg",
    maximumLevel: 8,
    credit: "NASA EOSDIS GIBS",
    base: [6, 12, 26],
  },
  {
    id: "dark",
    label: "dark",
    url:
      "https://services.arcgisonline.com/ArcGIS/rest/services/Canvas/" +
      "World_Dark_Gray_Base/MapServer/tile/{z}/{y}/{x}",
    maximumLevel: 16,
    credit: "Esri, HERE, Garmin, © OpenStreetMap contributors",
    base: [18, 24, 30],
  },
  {
    id: "black",
    label: "black (data)",
    url: "",
    maximumLevel: 0,
    credit: "",
    base: [0, 0, 0],
    solid: true,
  },
];

/**
 * Mapbox — the one basemap here that DOES need a key, added only if
 * VITE_MAPBOX_TOKEN is set (web/.env, gitignored — see web/.env.example).
 * No key, no entries: BASEMAPS stays exactly the keyless three above and
 * nothing about the cycle breaks. Mapbox's own public ("pk.") tokens are
 * MEANT to ship in client code — that is the point of the public/secret
 * split — so embedding it in the browser bundle is the intended use, not
 * a leak; a secret ("sk.") token should never go here.
 *
 * satellite-streets: the existing satellite view's own coastlines and
 * cities with none of the labels roads/borders/place names Esri's tiles
 * lack — the more legible "better basemap" a vector-tile provider gets
 * over a raster-only one. light: a clean, low-chroma cartographic base
 * built for data layered on top of it, which is exactly what every arc
 * and marker on this globe is.
 */
const mapboxToken = String(import.meta.env.VITE_MAPBOX_TOKEN ?? "").trim();
if (mapboxToken) {
  const mapboxURL = (style: string) =>
    `https://api.mapbox.com/styles/v1/mapbox/${style}/tiles/256/{z}/{x}/{y}?access_token=${mapboxToken}`;
  BASEMAPS.push(
    {
      id: "mapbox-satellite-streets",
      label: "satellite + streets",
      url: mapboxURL("satellite-streets-v12"),
      maximumLevel: 19,
      credit: "© Mapbox © OpenStreetMap",
      base: [10, 22, 38],
    },
    {
      id: "mapbox-light",
      label: "light (data)",
      url: mapboxURL("light-v11"),
      maximumLevel: 19,
      credit: "© Mapbox © OpenStreetMap",
      base: [214, 219, 226],
    },
    {
      id: "mapbox-dark",
      label: "dark (data)",
      url: mapboxURL("dark-v11"),
      maximumLevel: 19,
      credit: "© Mapbox © OpenStreetMap",
      base: [22, 24, 28],
    },
  );
}

/**
 * A single 1×1 tile of `rgb`, stretched over the whole globe by Cesium as
 * one texture — built on a canvas rather than a memorised base64 PNG, so
 * its correctness does not depend on transcribing bytes right. No network
 * request, at any zoom, ever.
 */
function solidTileURL(rgb: [number, number, number]): string {
  const c = document.createElement("canvas");
  c.width = c.height = 1;
  const ctx = c.getContext("2d")!;
  ctx.fillStyle = `rgb(${rgb.join(",")})`;
  ctx.fillRect(0, 0, 1, 1);
  return c.toDataURL("image/png");
}

/**
 * NOTE THE {z}/{y}/{x} ORDER on the Esri services — row before column, unlike
 * almost every other XYZ service. Swapping them yields a plausible-looking map
 * of entirely the wrong places.
 */
function makeBasemap(b: Basemap): ImageryLayer {
  if (b.solid) {
    return new ImageryLayer(new SingleTileImageryProvider({ url: solidTileURL(b.base) }));
  }
  return new ImageryLayer(
    new UrlTemplateImageryProvider({
      url: b.url,
      maximumLevel: b.maximumLevel,
      // Attribution is a licence condition, not a nicety. The stylesheet keeps
      // it small; it does not remove it.
      credit: new Credit(b.credit, false),
    }),
  );
}

export function createScene(container: HTMLElement): Scene {
  const viewer = new Viewer(container, {
    baseLayer: makeBasemap(BASEMAPS[0]),
    // Every widget we do not want. Left on, these add a search box, a layer
    // picker that queries Ion, a clock and a timeline across the bottom.
    baseLayerPicker: false,
    geocoder: false,
    homeButton: false,
    sceneModePicker: false,
    navigationHelpButton: false,
    animation: false,
    timeline: false,
    fullscreenButton: false,
    // Cesium's own info panel and green selection box would fight our HUD.
    infoBox: false,
    selectionIndicator: false,
    // Cesium's built-in crash dialog shows the message and hides the stack
    // behind a "See more..." link, which is the one part worth having. The
    // renderError handler below prints the whole thing instead.
    showRenderLoopErrors: false,
  });

  const scene = viewer.scene;
  const globe = scene.globe;
  // Keep a quiet backdrop around the research map.
  if (scene.skyBox) scene.skyBox.show = false;
  scene.backgroundColor = Color.fromCssColorString("#080e17");

  /**
   * FRAME TIME, ON SCREEN, IN DEV.
   *
   * Three rounds of performance work on this file were done by reading the
   * code and reasoning about what ought to be expensive. Each round found a
   * real defect and none of them settled the question, because nobody — not
   * the person using it and not the person changing it — could see a number.
   * "Still not smooth" and "that should be faster now" are not commensurable.
   *
   * Cesium will draw its own counter. It costs nothing to switch on and it
   * turns the next round of this into a measurement instead of an argument.
   * Dev only: it is a debug overlay, not part of the product.
   */
  scene.debugShowFramesPerSecond = import.meta.env.DEV && new URLSearchParams(location.search).has("debug");

  // NO DAY/NIGHT TERMINATOR.
  // It looks superb on a marketing screenshot and it is wrong for this: half the
  // planet goes black, and the markers over it become unreadable through no
  // fault of the data. A monitoring globe should be lit evenly — you are not
  // looking at a photograph of Earth, you are looking at what is happening on
  // it. The atmosphere stays, because that is limb glow rather than shading.
  globe.enableLighting = false;
  globe.showGroundAtmosphere = true;
  // Ocean colour while tiles are still loading — without it new tiles flash
  // against Cesium's default pale blue.
  globe.baseColor = Color.fromBytes(
    BASEMAPS[0].base[0], BASEMAPS[0].base[1], BASEMAPS[0].base[2],
  );

  // WITHOUT THIS, MARKERS ON THE FAR SIDE OF THE PLANET DRAW THROUGH IT.
  // Cesium's default is to let billboards float above terrain so map pins are
  // never hidden by a mountain; on a whole-globe view that means seeing every
  // aircraft over Australia while looking at Europe.
  globe.depthTestAgainstTerrain = true;

  let basemapIndex = 0;
  function setBasemap(index: number) {
    basemapIndex = ((index % BASEMAPS.length) + BASEMAPS.length) % BASEMAPS.length;
    const b = BASEMAPS[basemapIndex];
    // Drop the old layer before adding the new one, or tiles from both blend.
    viewer.imageryLayers.removeAll();
    viewer.imageryLayers.add(makeBasemap(b));
    globe.baseColor = Color.fromBytes(b.base[0], b.base[1], b.base[2]);
  }

  scene.fog.enabled = true;
  // Optional in Cesium's types because a viewer can be built without a sky box.
  if (scene.skyAtmosphere) scene.skyAtmosphere.show = true;

  // Start on roughly the framing the deck.gl version used.
  viewer.camera.setView({
    destination: Cartesian3.fromDegrees(12, 22, 26_000_000),
  });
  /**
   * ZOOM LIMITS ARE DELIBERATELY LEFT AT CESIUM'S DEFAULTS.
   *
   * The first version set a 300 km floor, which made zooming in on a country
   * impossible by construction. Raising it to 800 m did not fix the reported
   * problem, which means the limits were never the whole story — so they are
   * gone entirely rather than replaced with another guess. Cesium's defaults
   * (1 m to unbounded) are known-good; anything we impose has to earn its place
   * against an actual observed problem.
   *
   * enableZoom is set explicitly for the same reason: to take it off the list of
   * things that could be false.
   */
  const camCtl = scene.screenSpaceCameraController;
  camCtl.enableZoom = true;
  camCtl.enableRotate = true;
  camCtl.enableTilt = true;

  /**
   * ONE SET OF COLLECTIONS PER SOURCE, NOT ONE FOR EVERYTHING.
   *
   * This is the single most important performance decision in this file, and it
   * replaces a design that rebuilt every marker on the planet every ten seconds.
   *
   * Cesium rewrites a collection's whole vertex buffer when its contents change,
   * and pushes it to the GPU. With one shared collection, a new aircraft
   * position — 44 points, arriving every fifteen seconds — rewrote all twenty
   * thousand markers including a volcano catalogue that changes once a year.
   *
   * Split per source, three things become free:
   *   - a layer whose data has not changed is never touched
   *   - a hidden layer is never BUILT at all, not merely skipped when drawing
   *   - toggling a layer is `collection.show = false`, not a rebuild
   */
  /**
   * One marker, and everything needed to decide whether it still belongs and
   * whether anything about it has to be written to the GPU.
   *
   * Kept per marker rather than rebuilt per refresh because the moving layers
   * are mostly the SAME OBJECTS in new places — see the diff in sync().
   */
  type Mark = {
    prim: Billboard | PointPrimitive;
    pos: Cartesian3;
    far: number;
    /**
     * The texture-atlas key this billboard currently shows.
     *
     * setImage against an unchanged key still costs an atlas lookup per
     * marker, and the icon almost never changes between refreshes, so it is
     * compared rather than rewritten.
     */
    icon: string;
  };

  type Layer = {
    billboards?: BillboardCollection;
    points?: PointPrimitiveCollection;
    polylines?: PolylineCollection;
    /** Horizon-cull targets: anything with a `show` flag and a position. */
    culls: Mark[];
    /** Every live marker by point id, so a refresh can find and move it. */
    marks: Map<string, Mark>;
    /** Signature of the STYLE this layer was built with — colours, filters, heights. */
    structStamp: string;
    /** Signature of the DATA it was built from. */
    dataStamp: string;
    /**
     * Camera altitude when this layer was last built, in metres.
     *
     * The build skips marks that cannot be seen from here at all, so the
     * result is only valid for roughly the altitude it was built at — see
     * buildFloor and the tier watcher.
     */
    builtAt: number;
  };

  const layers = new Map<string, Layer>();

  function layerFor(source: string, dense: boolean): Layer {
    let l = layers.get(source);
    if (l) return l;

    l = { culls: [], marks: new Map(), structStamp: "", dataStamp: "", builtAt: 0 };
    if (dense) {
      l.points = scene.primitives.add(new PointPrimitiveCollection()) as PointPrimitiveCollection;
    } else {
      l.billboards = scene.primitives.add(
        new BillboardCollection({ scene }),
      ) as BillboardCollection;
    }
    l.polylines = scene.primitives.add(new PolylineCollection()) as PolylineCollection;
    layers.set(source, l);
    return l;
  }

  function setLayerShow(l: Layer, on: boolean) {
    if (l.billboards) l.billboards.show = on;
    if (l.points) l.points.show = on;
    if (l.polylines) l.polylines.show = on;
  }


  /**
   * A FRESH Material per polyline. Never cache and reuse one.
   *
   * The first version of this cached Materials by colour to "preserve batching".
   * Both halves of that were wrong, and it crashed the renderer ten seconds
   * after the first frame:
   *
   *  - Batching does not work that way. PolylineCollection keys its buckets on
   *    `material.type` — the STRING "Color" — not on the instance, so a hundred
   *    separate Color materials already land in one bucket. Caching bought
   *    nothing.
   *  - `PolylineCollection.removeAll()` DESTROYS the material of every polyline
   *    it drops (`Polyline._destroy` does `this._material.destroy()`). A cached
   *    instance therefore comes back destroyed on the next sync, and in a
   *    release build Cesium's destroyed-object methods are silent no-ops that
   *    return undefined rather than throwing — so the failure surfaces much
   *    later, as `Cannot read properties of undefined (reading 'type')` deep
   *    inside the render loop.
   *
   * Handing every polyline its own Material means Cesium owns it outright and
   * can destroy it whenever it likes, which is the only safe arrangement.
   */
  function lineMaterial(c: [number, number, number], alpha: number): Material {
    return Material.fromType("Color", {
      color: Color.fromBytes(c[0], c[1], c[2], Math.round(alpha * 255)),
    });
  }

  /**
   * NEGATIVE ALTITUDE IS CLAMPED TO THE SURFACE.
   *
   * An earthquake's "altitude" is its focal depth: a magnitude 4.9 at 77 km came
   * back as alt = -77000. Taking that literally buried the marker 77 km inside
   * the planet (231 km with exaggeration on), where it is both invisible from
   * outside and impossible to occlude correctly — a point below the surface is
   * behind the horizon from everywhere.
   *
   * An epicentre marker belongs ON the surface at its epicentre. The depth is
   * still carried in the properties and shown in the tooltip, which is where a
   * number like that is actually readable.
   */
  function heightOf(alt: number | null | undefined, exaggerate: boolean): number {
    if (alt == null || alt <= 0) return 0;
    const a = exaggerate ? alt * ALT_EXAGGERATION : alt;
    return Math.min(a, MAX_VISUAL_ALT);
  }

  /**
   * The local "north" direction at a point, as a unit vector in Earth-fixed
   * coordinates.
   *
   * This is what makes aircraft point the right way. Cesium's `rotation` alone
   * is a screen-space angle, and on a globe "up on screen" is only north at the
   * centre of the view — a plane over Greenland would be rotated by however much
   * the projection happens to twist there. Handing Cesium the real north vector
   * as `alignedAxis` makes rotation mean "degrees from north", everywhere.
   */
  function northAt(lat: number, lon: number): Cartesian3 {
    if (scene.mode === SceneMode.SCENE2D) return Cartesian3.clone(Cartesian3.UNIT_Z);
    const la = lat * DEG;
    const lo = lon * DEG;
    return new Cartesian3(
      -Math.sin(la) * Math.cos(lo),
      -Math.sin(la) * Math.sin(lo),
      Math.cos(la),
    );
  }


  /**
   * Every marker's position and cut-off distance, kept so the HUD can answer
   * "how much am I not seeing right now".
   *
   * Cesium evaluates distanceDisplayCondition on the GPU and never tells you the
   * count, and the honest answer to "should I be worried about what is hidden"
   * is a number, not a promise.
   */
  let logged = false;

  /**
   * Rebuild only what changed.
   *
   * `stamps` carries each source's updated_at from the API. A source whose
   * stamp is unchanged is skipped entirely — the volcano catalogue is built once
   * and then never touched again, while aircraft rebuild every fifteen seconds.
   * A hidden source is not built at all until it is first switched on.
   */
  /**
   * DON'T BUILD WHAT THE CAMERA CANNOT SEE.
   *
   * rangeFor already decides how far out each mark is worth drawing, and the
   * cull applies it every pass — but it applied it to primitives that had
   * already been created, uploaded to the GPU and added to a collection. The
   * default view built 63,025 marks, 38,013 of them textured billboards, to
   * put about 3,900 on screen. Sixteen times more than it drew.
   *
   * A billboard that is `show = false` is not free. It holds its slot in the
   * vertex buffer and its entry in the texture atlas, the collection still
   * walks it, and the cull still tests it. The cheapest marker is the one that
   * was never made.
   *
   * THE FLOOR IS EXACT, NOT A GUESS. The cull compares |eye - marker| against
   * the mark's range. The smallest that distance can ever be is the camera's
   * height above the surface, so a mark whose range is below the camera
   * altitude cannot pass the cull from anywhere in this view. Skipping those
   * removes nothing a viewer could have seen.
   *
   * TIER_SLACK buys the headroom for zooming in without a rebuild, and it is
   * the reciprocal of TIER_REBUILD_RATIO on purpose: the layer is rebuilt at
   * exactly the altitude where the marks it skipped would first have mattered.
   */
  const TIER_SLACK = 0.5;
  const TIER_REBUILD_RATIO = 2;

  /**
   * Camera height above the surface, erring LOW.
   *
   * maximumRadius rather than minimumRadius: it makes the altitude come out
   * smaller than the truth, so the floor is conservative and errs toward
   * building a mark that turns out not to be needed rather than skipping one
   * that was.
   */
  function cameraAltitude(): number {
    // In 2D the camera's reported height is the orthographic map width.
    if (scene.mode === SceneMode.SCENE2D) return Math.max(1, scene.camera.positionCartographic.height * 0.5);
    return Math.max(
      1,
      Cartesian3.magnitude(scene.camera.positionWC) - Ellipsoid.WGS84.maximumRadius,
    );
  }

  /** The last arguments sync was called with, so a zoom can rebuild without the caller. */
  let lastSync: {
    data: Map<string, Point[]>;
    trails: Map<string, Trail[]>;
    visible: Set<string>;
    exaggerate: boolean;
    stamps: Map<string, string>;
    styleRevs: Map<string, number>;
  } | null = null;

  function sync(
    data: Map<string, Point[]>,
    trails: Map<string, Trail[]>,
    visible: Set<string>,
    exaggerate: boolean,
    stamps: Map<string, string>,
    styleRevs: Map<string, number>,
  ) {
    lastSync = { data, trails, visible, exaggerate, stamps, styleRevs };
    const altitude = cameraAltitude();
    const buildFloor = altitude * TIER_SLACK;

    for (const [source, routePrims] of routePrimitives) {
      const on = visible.has(source);
      for (const prim of routePrims) prim.show = on;
    }
    // Relationship arcs are a SEPARATE PolylineCollection from routePrimitives
    // (see the WHY NOT PolylineCollection note on flat cables) and were never
    // wired into this same visibility pass -- built once, they stayed drawn
    // no matter what state.visible said afterwards, which is why turning
    // Connections off or closing a profile left arcs stuck on the globe.
    for (const [source, lines] of flowLinesBySource) {
      const on = visible.has(source);
      for (const line of lines) line.show = on;
    }

    for (const [source, points] of data) {
      // Satellites are drawn by setOrbits from orbital elements, not from
      // positions. If they ever appear in `data` as well they would be drawn
      // twice, in two collections, at two different ages.
      if (source === "satellites") continue;

      const base = symbolFor(source);
      const on = visible.has(source);
      const l = layerFor(source, base.dense === true);

      setLayerShow(l, on);
      if (!on) continue;

      /**
       * TWO STAMPS, BECAUSE NEW DATA AND NEW STYLING ARE DIFFERENT PROBLEMS.
       *
       * The structural stamp covers everything that decides what a marker
       * LOOKS like or whether it exists at all — the viewer's colour-by choice,
       * the category filter, the altitude exaggeration. Any of those changing
       * invalidates every marker, so the layer is torn down and rebuilt.
       *
       * The data stamp is just the upstream refresh. That one almost never
       * needs a rebuild, and rebuilding for it was the single most expensive
       * thing this file did — see below.
       */
      const structStamp = `s${styleRevs.get(source) ?? 0}|${exaggerate}|${scene.mode}`;
      const dataStamp = `${stamps.get(source) ?? ""}|${points.length}`;
      // A layer built for a different altitude has the wrong marks in it, so
      // the zoom counts as a change even when nothing upstream moved.
      const tierMoved =
        l.builtAt > 0 &&
        (altitude < l.builtAt / TIER_REBUILD_RATIO || altitude > l.builtAt * TIER_REBUILD_RATIO);
      if (l.structStamp === structStamp && l.dataStamp === dataStamp && !tierMoved) continue;
      let restyle = l.structStamp !== structStamp;
      l.structStamp = structStamp;
      l.dataStamp = dataStamp;
      l.builtAt = altitude;

      cullDirty = true;

      // ---- trails ----------------------------------------------------------
      const tr = trails.get(source);
      if (tr && l.polylines) {
        for (const t of tr) {
          if (t.path.length < 2) continue;
          l.polylines.add({
            positions: t.path.map((tp) =>
              Cartesian3.fromDegrees(tp.lon, tp.lat, heightOf(tp.alt, exaggerate)),
            ),
            width: 1.5,
            // A FRESH MATERIAL PER POLYLINE — never hoisted out of this loop.
            // Cesium destroys a polyline's material when the polyline is
            // removed, so one Material shared across a collection is dead for
            // every other holder the moment the first is destroyed.
            material: lineMaterial(base.color, 0.28),
          });
        }
      }


      // ---- markers ----------------------------------------------------------
      const rotates = base.rotates === true;

      /**
       * MOVING A MARKER INSTEAD OF REPLACING IT.
       *
       * Every refresh used to removeAll() the collection and add() every point
       * back. For the standing layers that is free, because their stamp never
       * moves. For the layers that actually matter it was the worst thing in
       * the frame budget: AIS republishes about nine thousand vessels EVERY
       * FIFTEEN SECONDS, so nine thousand Billboard objects were destroyed and
       * nine thousand allocated, and Cesium rewrote and re-uploaded the entire
       * vertex buffer, on the main thread, four times a minute. That is a
       * periodic stall nothing else in the app could hide.
       *
       * But it is the same ships. A vessel between two polls is the same MMSI
       * a few hundred metres further on, and writing one position onto an
       * existing billboard marks a single attribute dirty instead of rebuilding
       * everything. So the refresh is a DIFF keyed on point id: move what
       * stayed, add what arrived, remove what left.
       *
       * Colour, size and range are refreshed too, because they can be
       * functions of the data rather than of the style — a buoy's sea state
       * changes with its own reading, not with anything the viewer did.
       */
      const live: Point[] = [];
      const ranges: number[] = [];
      for (const p of points) {
        if (!Number.isFinite(p.lat) || !Number.isFinite(p.lon)) continue;
        // A category the viewer switched off is not built at all, rather than
        // built and hidden — the point of the control is to make the layer
        // cheaper as well as clearer.
        if (isFiltered(source, p)) continue;
        // Nor is one the camera is too far away to ever see: see buildFloor.
        const far = rangeFor(source, p);
        if (far < buildFloor) continue;
        live.push(p);
        ranges.push(far);
      }

      const keyOf = (p: Point, i: number) => p.id || `${i}@${p.lat},${p.lon}`;

      /**
       * A diff is only worth doing when most of the markers survive it.
       *
       * Layers whose ids are minted per observation rather than per object —
       * a fire detection is a new id every pass — overlap barely at all, and
       * for them the diff is a wasted lookup per point followed by a removal
       * per point, which is slower than clearing the collection outright.
       * Measure the overlap and pick.
       */
      if (!restyle && l.marks.size > 0) {
        let kept = 0;
        for (let i = 0; i < live.length; i++) {
          if (l.marks.has(keyOf(live[i], i))) kept++;
        }
        if (kept * 2 < Math.max(live.length, l.marks.size)) restyle = true;
      }

      if (restyle || l.marks.size === 0) {
        l.billboards?.removeAll();
        l.points?.removeAll();
        l.marks.clear();
        restyle = true;
      }
      // Trails are few and short; they are rebuilt either way.
      l.polylines?.removeAll();

      const seen = new Set<string>();

      for (let i = 0; i < live.length; i++) {
        const p = live[i];
        const key = keyOf(p, i);
        seen.add(key);

        const sym = symbolFor(source, p);
        const color = colorFor(source, p, sym.color);
        const px = sizeFor(source, p, sym.size);
        const far = ranges[i];
        const position = Cartesian3.fromDegrees(p.lon, p.lat, heightOf(p.alt, exaggerate));

        const had = restyle ? undefined : l.marks.get(key);
        if (had) {
          const prim = had.prim;
          prim.position = position;
          // The card reads its contents off this id, so it has to carry the
          // FRESH point — otherwise a vessel moves on screen while its tooltip
          // still reports the speed it had a minute ago.
          prim.id = { source, point: p } as Picked;
          if (had.far !== far) {
            prim.distanceDisplayCondition = new DistanceDisplayCondition(0, far);
            had.far = far;
          }
          had.pos = position;

          if (l.billboards) {
            const bb = prim as Billboard;
            const icon = `${sym.icon}|${color.join(",")}`;
            if (had.icon !== icon) {
              bb.setImage(icon, billboardFor(sym.icon, color));
              had.icon = icon;
            }
            bb.scale = px / BILLBOARD_PX;
            if (rotates) {
              const t = Number(p.props?.track ?? p.props?.heading ?? NaN);
              if (Number.isFinite(t)) {
                bb.alignedAxis = northAt(p.lat, p.lon);
                bb.rotation = -(t - noseOffsetDeg(sym.icon)) * DEG;
              }
            }
          } else {
            const pp = prim as PointPrimitive;
            pp.pixelSize = Math.max(4, Math.min(9, px * 0.32));
            // A DOT carries its colour as a property; an ICON carries it baked
            // into the texture atlas, which is why only this branch sets it.
            // Tinting a billboard whose glyph is already the right colour would
            // multiply the two together and darken every marker on refresh.
            pp.color = Color.fromBytes(color[0], color[1], color[2], 235);
          }
          continue;
        }

        const ddc = new DistanceDisplayCondition(0, far);

        if (l.points) {
          // Dense layers: a coloured dot, no texture, no rotation.
          //
          // pixelSize is kept small deliberately. Cesium's own measurements put
          // fill rate at the centre of point performance — the same two million
          // points run at 14 fps at 32 px and 58 fps at 4 px — so this is the
          // one number that most decides whether a dense layer is usable.
          const pp = l.points.add({
            position,
            color: Color.fromBytes(color[0], color[1], color[2], 235),
            pixelSize: Math.max(4, Math.min(9, px * 0.32)),
            outlineColor: Color.fromBytes(0, 0, 0, 140),
            outlineWidth: 1,
            distanceDisplayCondition: ddc,
            scaleByDistance: new NearFarScalar(1e6, 1.25, 3.2e7, 0.6),
            id: { source, point: p } as Picked,
          });
          l.marks.set(key, { prim: pp, pos: position, far, icon: "" });
          continue;
        }

        const bb = l.billboards!.add({
          position,
          // Anything without an altitude of its own belongs on the surface.
          // Depth counts as ground: see heightOf.
          // Flat-map coordinates must be projected by the collection. Ground
          // clamping caches Earth-fixed positions and can misplace 2D pins.
          heightReference: scene.mode !== SceneMode.SCENE2D && (p.alt ?? 0) <= 0 ? CLAMPED : HeightReference.NONE,
          disableDepthTestDistance: scene.mode === SceneMode.SCENE2D ? Number.POSITIVE_INFINITY : 0,
          scale: px / BILLBOARD_PX,
          horizontalOrigin: HorizontalOrigin.CENTER,
          verticalOrigin: VerticalOrigin.CENTER,
          distanceDisplayCondition: ddc,
          scaleByDistance: new NearFarScalar(1e6, 1, 3e7, 0.7),
          id: { source, point: p } as Picked,
        });

        // setImage(id, canvas) RATHER THAN passing `image` to add().
        // Cesium keys its internal texture atlas on the image id. Handing it a
        // canvas with no id makes it mint a fresh GUID per billboard, so the
        // same icons would be uploaded once per marker.
        bb.setImage(`${sym.icon}|${color.join(",")}`, billboardFor(sym.icon, color));

        if (rotates) {
          const t = Number(p.props?.track ?? p.props?.heading ?? NaN);
          if (Number.isFinite(t)) {
            bb.alignedAxis = northAt(p.lat, p.lon);
            bb.rotation = -(t - noseOffsetDeg(sym.icon)) * DEG;
          }
        }
        l.marks.set(key, {
          prim: bb,
          pos: position,
          far,
          icon: `${sym.icon}|${color.join(",")}`,
        });
      }

      // Anything that did not come back in this refresh has left the feed.
      if (!restyle) {
        for (const [key, m] of l.marks) {
          if (seen.has(key)) continue;
          if (l.billboards) l.billboards.remove(m.prim as Billboard);
          else l.points?.remove(m.prim as PointPrimitive);
          l.marks.delete(key);
        }
      }

      // The cull walks an array rather than the map: it runs far more often
      // than this does, and iterating a Map allocates an iterator per pass.
      l.culls.length = 0;
      for (const m of l.marks.values()) l.culls.push(m);
    }

    if (!logged) {
      logged = true;
      let bbs = 0;
      let pts = 0;
      for (const l of layers.values()) {
        bbs += l.billboards?.length ?? 0;
        pts += l.points?.length ?? 0;
      }
      console.info(
        `[scene] ${bbs} billboards, ${pts} points across ${layers.size} layers, ` +
          `${billboardCacheSize()} icon textures`,
      );
    }
  }

  /* ---------------------------------------------------------------- camera */

  let spinning = true;

  /**
   * RADIANS PER SECOND, NOT PER FRAME — and that distinction was reported as a
   * bug in the shape of "the rotation feels slow".
   *
   * The rate used to be applied once per preRender, which ties the speed of the
   * world to the speed of the renderer. At sixty frames a second the globe took
   * two minutes to turn; at twenty it took six. So the spin was quietly
   * reporting the frame rate back to the viewer as apparent speed, and every
   * layer added to the globe slowed the planet down. Two complaints — "it is
   * not smooth" and "the rotation is slow" — were one measurement.
   *
   * Driven by elapsed time, the globe turns at the same rate whatever the
   * renderer manages, and a dropped frame costs a frame rather than a fraction
   * of a degree.
   */
  const SPIN_RATE_PER_SEC = 0.054; // ~2 minutes for a full lap
  let lastSpinAt = 0;

  scene.preRender.addEventListener(() => {
    const now = performance.now();
    // Clamped: a tab returning from the background reports a delta of minutes,
    // and honouring it would snap the globe to a random longitude.
    const dt = lastSpinAt ? Math.min((now - lastSpinAt) / 1000, 0.1) : 0;
    lastSpinAt = now;
    if (spinning && dt > 0 && scene.mode === SceneMode.SCENE3D) {
      viewer.camera.rotate(Cartesian3.UNIT_Z, -SPIN_RATE_PER_SEC * dt);
    }
  });

  /**
   * A render-loop crash stops Cesium dead and leaves a black canvas.
   *
   * Printing the full stack matters more here than anywhere else in the app: the
   * throw happens deep inside Cesium's own frame code, so the message alone
   * ("Cannot read properties of undefined") names neither the primitive nor the
   * property that was wrong. The stack does.
   */
  const errorCbs: Array<(m: string) => void> = [];
  scene.renderError.addEventListener((_scene: unknown, error: unknown) => {
    const err = error as Error;
    console.error("[scene] render loop stopped:", err?.stack ?? err);
    const msg = String(err?.message ?? err).slice(0, 90);
    errorCbs.forEach((cb) => cb(msg));
  });

  /**
   * Count the markers the current camera distance lets through.
   *
   * Walked on demand rather than every frame: ~950 distance comparisons is
   * trivial once after the camera settles and wasteful sixty times a second.
   */
  /**
   * HIDE MARKERS ON THE FAR SIDE OF THE PLANET.
   *
   * A quake south of Fiji was drawing over the Alps. That is not a coordinate
   * bug — Fiji is very nearly antipodal to central Europe, and the antipode sits
   * dead on the view axis, so far-side markers project into the middle of the
   * screen and then slide toward their true position as you rotate.
   *
   * Depth testing was supposed to prevent this and structurally cannot here.
   * Cesium culls by DRAW COMMAND, and a single BillboardCollection holding
   * markers spread across the whole globe has a bounding sphere enclosing the
   * entire Earth — so the collection is never occluded and every billboard in it
   * gets drawn, wherever it is.
   *
   * Occluder answers the question directly, per marker: with the Earth as the
   * occluding sphere and the camera where it is, can this point be seen? It
   * accounts for the point's own height, so a satellite at 500 km still shows
   * while it is over the horizon — which a naive "is it facing us" dot product
   * against the surface normal would get wrong.
   *
   * The sphere uses the POLAR radius. The real ellipsoid bulges about 21 km
   * further at the equator, so a sphere of that radius occludes very slightly
   * less than the true Earth. That errs toward showing a marker that is a
   * hair over the horizon, which is the right way to be wrong here: briefly
   * showing a real marker beats hiding one.
   */
  const occluder = new Occluder(
    new BoundingSphere(Cartesian3.ZERO, Ellipsoid.WGS84.minimumRadius),
    scene.camera.positionWC,
  );
  let shown = 0;
  let lastEye = Cartesian3.clone(scene.camera.positionWC, new Cartesian3());
  let cullDirty = true;
  let lastCullHeight = 0;
  const flatCartographic = new Cartographic();

  function viewRectangle(): Rectangle | undefined {
    if (scene.mode !== SceneMode.SCENE2D) return scene.camera.computeViewRectangle(Ellipsoid.WGS84);
    // A flat camera has no ellipsoid horizon. Derive its extent from the
    // orthographic frame so regional views and dateline crossings stay valid.
    const projection = scene.mapProjection;
    const center = projection.project(scene.camera.positionCartographic);
    const frame = scene.camera.frustum as OrthographicOffCenterFrustum;
    const { left, right, bottom, top } = frame;
    if (left === undefined || right === undefined || bottom === undefined || top === undefined) return undefined;
    const sw = projection.unproject(new Cartesian3(center.x + left, center.y + bottom, 0));
    const ne = projection.unproject(new Cartesian3(center.x + right, center.y + top, 0));
    const fullWidth = ne.longitude - sw.longitude >= CesiumMath.TWO_PI;
    return new Rectangle(
      fullWidth ? -Math.PI : CesiumMath.negativePiToPi(sw.longitude),
      CesiumMath.clamp(sw.latitude, -Math.PI / 2, Math.PI / 2),
      fullWidth ? Math.PI : CesiumMath.negativePiToPi(ne.longitude),
      CesiumMath.clamp(ne.latitude, -Math.PI / 2, Math.PI / 2),
    );
  }

  function cull() {
    const eye = scene.camera.positionWC;
    const flat = scene.mode === SceneMode.SCENE2D;
    const altitude = cameraAltitude();
    const bounds = flat ? viewRectangle() : undefined;
    occluder.cameraPosition = eye;
    shown = 0;
    for (const l of layers.values()) {
      // A hidden layer is skipped wholesale. Its collection is already invisible,
      // so testing its markers one by one would be work with no output.
      const layerOn = l.billboards?.show ?? l.points?.show ?? false;
      if (!layerOn) continue;

      for (const r of l.culls) {
        // Both tests must pass: over the horizon, and within the significance
        // range the tiering assigned it.
        //
        // SQUARED distance, so this does not take 36,000 square roots per
        // pass. The comparison is identical and sqrt is the expensive half.
        const dx = eye.x - r.pos.x;
        const dy = eye.y - r.pos.y;
        const dz = eye.z - r.pos.z;
        const vis = flat
          ? altitude <= r.far && (!bounds || Rectangle.contains(bounds, Ellipsoid.WGS84.cartesianToCartographic(r.pos, flatCartographic)))
          : dx * dx + dy * dy + dz * dz <= r.far * r.far && occluder.isPointVisible(r.pos);
        // Cesium's show setter no-ops when the value is unchanged, so this does
        // not dirty the vertex buffer on a camera move that changes nothing.
        r.prim.show = vis;
        if (vis) shown++;
      }
    }
    Cartesian3.clone(eye, lastEye);
    lastCullHeight = altitude;
    cullDirty = false;
  }

  /**
   * THE CULL IS THROTTLED WHILE THE CAMERA IS MOVING, and that is the whole
   * difference between a smooth zoom and a stuck one.
   *
   * A pass is O(number of markers): with every layer on that is tens of
   * thousands of horizon-and-range tests. Running it on every frame of a zoom
   * — sixty times a second, while Cesium is also re-rendering — is what made
   * the globe lock up under the cursor.
   *
   * Nothing is lost by running it less often. The test decides whether a mark
   * is over the horizon or out of range, and a mark appearing a tenth of a
   * second late during a zoom is imperceptible; the camera has not finished
   * moving yet either way. A layer change still culls IMMEDIATELY, because
   * that one is visible: new markers must not wait to appear.
   */
  const CULL_INTERVAL_MS = 120;
  /**
   * THE IDLE SPIN IS NOT NAVIGATION, AND PAYING NAVIGATION PRICES FOR IT BURNS
   * THE FRAME BUDGET ON A VIEW NOBODY IS TOUCHING.
   *
   * The interval above exists because a cull is O(number of markers) and
   * running it on every frame of a zoom locks the globe up. But the test that
   * gates it — has the camera moved since the last pass? — is TRUE ON EVERY
   * SINGLE FRAME while the globe is spinning, because spinning IS a camera
   * move. So a completely untouched scene still culled eight times a second
   * across every marker in every visible layer: with sixty thousand loaded
   * that is the better part of half a million horizon tests per second, for a
   * picture that was not changing in any way a viewer could see.
   *
   * The spin is slow on purpose — a full lap takes two minutes — so half a
   * second of it turns the globe about three degrees. Marks do not cross the
   * horizon meaningfully faster than that, and one arriving a few hundred
   * milliseconds late during an idle rotation is imperceptible. Somebody
   * actually driving the camera still gets the responsive cadence.
   */
  const CULL_IDLE_MS = 600;
  let lastCullAt = 0;
  let wasNavigating = false;

  scene.preRender.addEventListener(() => {
    if (cullDirty) {
      cull(); // a layer changed — no delay
      lastCullAt = performance.now();
      return;
    }
    const nav = isNavigating();
    // The frame a drag or a zoom ENDS is the one whose result gets looked at,
    // so it culls at once rather than waiting out the idle interval.
    if (wasNavigating && !nav) {
      wasNavigating = false;
      lastCullAt = performance.now();
      cull();
      return;
    }
    wasNavigating = nav;
    if (Cartesian3.equals(scene.camera.positionWC, lastEye) && cameraAltitude() === lastCullHeight) return;
    const now = performance.now();
    if (now - lastCullAt < (nav ? CULL_INTERVAL_MS : CULL_IDLE_MS)) return;
    lastCullAt = now;
    cull();
  });

  /**
   * BRING IN THE NEXT TIER WHEN THE CAMERA COMES DOWN.
   *
   * sync() only runs on a refresh or a restyle, so without this a layer built
   * for orbit would stay built for orbit however far you zoomed in, and the
   * marks it skipped as unseeable would never appear. This watches the
   * altitude and re-syncs when it has moved far enough to matter; sync itself
   * decides which layers were actually affected.
   *
   * AFTER NAVIGATION SETTLES, NEVER DURING IT. Rebuilding a layer mid-zoom is
   * the one thing guaranteed to be felt, and the altitude is still changing
   * anyway — waiting costs a moment and saves the stutter.
   */
  let tierAt = 0;
  scene.preRender.addEventListener(() => {
    if (!lastSync || isNavigating()) return;
    const alt = cameraAltitude();
    if (tierAt && alt < tierAt * TIER_REBUILD_RATIO && alt > tierAt / TIER_REBUILD_RATIO) return;
    tierAt = alt;
    sync(
      lastSync.data,
      lastSync.trails,
      lastSync.visible,
      lastSync.exaggerate,
      lastSync.stamps,
      lastSync.styleRevs,
    );
  });

  /**
   * Whether the viewer is NAVIGATING right now. The hover pick uses it to stay
   * out of the way — see onHover.
   *
   * Measured from INPUT, not from camera position, and that distinction is
   * load-bearing: the idle spin moves the camera on every single frame, so a
   * position check would report "moving" forever and hover would never fire
   * on a freshly loaded globe. A wheel, a drag or a pinch is navigation; a
   * slow automatic rotation is not.
   */
  let navigatingUntil = 0;
  const NAV_QUIET_MS = 220;
  const markNavigating = () => {
    navigatingUntil = performance.now() + NAV_QUIET_MS;
  };
  for (const evt of ["wheel", "pointerdown", "touchstart", "touchmove"]) {
    scene.canvas.addEventListener(evt, markNavigating, { passive: true });
  }
  // A drag is a pointermove with a button held; a hover is not.
  scene.canvas.addEventListener(
    "pointermove",
    (e) => {
      if ((e as PointerEvent).buttons !== 0) markNavigating();
    },
    { passive: true },
  );
  function isNavigating(): boolean {
    return performance.now() < navigatingUntil;
  }

  /**
   * A box small enough to be a point gets padded.
   *
   * Nominatim returns a DEGENERATE box for anything it holds as a single node
   * — Etna comes back with south exactly equal to north. Handing Cesium a
   * zero-height rectangle puts the camera on the deck of the volcano.
   */
  const MIN_SPAN_DEG = 0.15;

  function flyTo(to: {
    lat: number;
    lon: number;
    south?: number;
    north?: number;
    west?: number;
    east?: number;
  }) {
    // Arriving somewhere should stop the globe turning under you.
    spinning = false;

    let { south, north, west, east } = to;
    const haveBox =
      south !== undefined && north !== undefined && west !== undefined && east !== undefined;

    if (!haveBox) {
      south = to.lat;
      north = to.lat;
      west = to.lon;
      east = to.lon;
    }
    let s0 = south as number;
    let n0 = north as number;
    let w0 = west as number;
    let e0 = east as number;

    if (n0 - s0 < MIN_SPAN_DEG) {
      const mid = (n0 + s0) / 2;
      s0 = mid - MIN_SPAN_DEG / 2;
      n0 = mid + MIN_SPAN_DEG / 2;
    }
    if (e0 - w0 < MIN_SPAN_DEG) {
      const mid = (e0 + w0) / 2;
      w0 = mid - MIN_SPAN_DEG / 2;
      e0 = mid + MIN_SPAN_DEG / 2;
    }

    viewer.camera.flyTo({
      destination: Rectangle.fromDegrees(w0, s0, e0, n0),
      duration: 1.6,
      complete: () => {
        // New ground: the tier build wants a pass at this altitude.
        cullDirty = true;
      },
    });
  }

  function cameraView(): CameraView {
    const c = scene.camera.positionCartographic;
    return {
      lon: CesiumMath.toDegrees(CesiumMath.negativePiToPi(c.longitude)),
      lat: CesiumMath.clamp(CesiumMath.toDegrees(c.latitude), -90, 90),
      height: c.height,
      heading: CesiumMath.toDegrees(scene.camera.heading),
      pitch: CesiumMath.toDegrees(scene.camera.pitch),
    };
  }

  function setCameraView(v: CameraView) {
    viewer.camera.setView({
      destination: Cartesian3.fromDegrees(v.lon, v.lat, v.height),
      orientation: {
        heading: CesiumMath.toRadians(v.heading),
        pitch: CesiumMath.toRadians(v.pitch),
        roll: 0,
      },
    });
    cullDirty = true;
  }

  function mapMode(): MapMode {
    return scene.mode === SceneMode.SCENE2D ? "2d" : "3d";
  }

  const GLOBAL_VIEW_HEIGHT = 6_000_000;
  const WORLD_WIDTH = 2 * Math.PI * Ellipsoid.WGS84.maximumRadius;
  function fitFlatWorld(lon = 0) {
    const aspect = Math.max(0.1, container.clientWidth / Math.max(1, container.clientHeight));
    setCameraView({ lon, lat: 0, height: Math.max(WORLD_WIDTH, WORLD_WIDTH * 0.5 * aspect) * 1.025, heading: 0, pitch: -90 });
  }

  function resizeView() {
    if (!container.clientWidth || !container.clientHeight) return;
    const before = cameraView();
    viewer.resize();
    if (mapMode() === "2d") {
      // A world view stays complete as side panels change its aspect ratio.
      if (before.height >= WORLD_WIDTH * 0.98) fitFlatWorld(before.lon);
      else setCameraView(before);
    } else if (before.height >= GLOBAL_VIEW_HEIGHT && before.pitch < -65 && scene.camera.frustum instanceof PerspectiveFrustum) {
      const frustum = scene.camera.frustum;
      const vertical = (frustum.fovy ?? Math.PI / 3) * 0.5;
      const aspect = frustum.aspectRatio ?? container.clientWidth / container.clientHeight;
      const horizontal = Math.atan(Math.tan(vertical) * aspect);
      // Fit the planet into 86% of the limiting viewport dimension. Regional
      // and street-level views keep their position and zoom instead.
      const halfAngle = Math.atan(Math.tan(Math.min(vertical, horizontal)) * 0.86);
      const radius = Ellipsoid.WGS84.maximumRadius;
      setCameraView({ ...before, height: radius / Math.sin(halfAngle) - radius, pitch: -90 });
    }
    cullDirty = true;
    viewer.scene.requestRender();
  }

  function setMapMode(mode: MapMode) {
    if (mode === mapMode()) return;
    spinning = false;
    const before = cameraView();
    const bounds = scene.camera.computeViewRectangle(Ellipsoid.WGS84);
    if (mode === "2d") {
      scene.morphTo2D(0);
      viewer.resize();
      if (before.height >= GLOBAL_VIEW_HEIGHT || !bounds) fitFlatWorld();
      else viewer.camera.setView({ destination: bounds });
    } else {
      scene.morphTo3D(0);
      setCameraView({ ...before, height: Math.min(16_000_000, before.height * 0.6), heading: 0, pitch: -90 });
      resizeView();
    }
    cullDirty = true;
    tierAt = 0;
    scene.requestRender();
  }

  function resetView() {
    spinning = false;
    if (mapMode() === "2d") fitFlatWorld();
    else {
      setCameraView({ lon: 40, lat: 20, height: 16_000_000, heading: 0, pitch: -90 });
      resizeView();
    }
  }

  function builtCount(): number {
    let n = 0;
    for (const l of layers.values()) {
      if (!(l.billboards?.show ?? l.points?.show ?? false)) continue;
      n += l.marks.size;
    }
    return n + orbitBillboards.length;
  }

  function visibleCount(): number {
    return shown;
  }

  /* --------------------------------------------------- country boundary */

  /**
   * The one outline a profile highlights, independent of the route layers:
   * a country boundary is not a relationship arc and has no source of its
   * own, so it gets its own primitive rather than living in routePrimitives
   * (which setRoutes tears down and rebuilds on every catalogue change —
   * this must survive that untouched).
   */
  let boundaryPrimitive: Primitive | null = null;
  // The fill: "the full country should be highlighted, not just borders" —
  // a translucent wash under the crisp outline, same two-primitive split
  // setRoutes already uses for a hazard area (solid outline, translucent
  // fill, separate Primitives so only one of them is translucent). One
  // ring is filled independently of the next: a handful of countries have
  // an enclave (Lesotho inside South Africa) whose ring is not marked as a
  // hole in the source data, so that ring's own small area over-fills by
  // exactly the enclave's footprint — accepted here for the same reason
  // countryboundaries.go gives for shipping outline-only in the first
  // place, sorting winding order out is not worth it for a highlight.
  let boundaryFillPrimitive: Primitive | null = null;

  function setCountryBoundary(rings: number[][][] | null) {
    if (boundaryPrimitive) {
      scene.primitives.remove(boundaryPrimitive);
      boundaryPrimitive = null;
    }
    if (boundaryFillPrimitive) {
      scene.primitives.remove(boundaryFillPrimitive);
      boundaryFillPrimitive = null;
    }
    if (!rings || !rings.length) {
      scene.requestRender();
      return;
    }
    const color = Color.fromCssColorString("#facc15");
    const core: GeometryInstance[] = [];
    const fills: GeometryInstance[] = [];
    for (const ring of rings) {
      if (ring.length < 2) continue;
      const flat: number[] = [];
      for (const [lon, lat] of ring) flat.push(lon, lat);
      core.push(
        new GeometryInstance({
          geometry: new PolylineGeometry({
            // Just under ROUTE_HEIGHT, so a boundary and a relationship arc
            // over the same coastline do not z-fight.
            positions: Cartesian3.fromDegreesArrayHeights(withHeight(flat, ROUTE_HEIGHT - 100)),
            width: 2.5,
            arcType: ArcType.GEODESIC,
            vertexFormat: PolylineColorAppearance.VERTEX_FORMAT,
          }),
          attributes: { color: ColorGeometryInstanceAttribute.fromColor(color) },
        }),
      );
      if (ring.length >= 4) {
        // PolygonGeometry closes itself; a duplicate final point (the
        // rings from the API are pre-closed) makes it degenerate.
        const open = flat.slice(0, -2);
        fills.push(
          new GeometryInstance({
            geometry: new PolygonGeometry({
              polygonHierarchy: new PolygonHierarchy(Cartesian3.fromDegreesArray(open)),
              height: ROUTE_HEIGHT - 250, // well under the outline, well under any arc
              vertexFormat: PerInstanceColorAppearance.FLAT_VERTEX_FORMAT,
            }),
            attributes: { color: ColorGeometryInstanceAttribute.fromColor(Color.fromAlpha(color, 0.16)) },
          }),
        );
      }
    }
    if (!core.length) return;
    boundaryPrimitive = scene.primitives.add(
      new Primitive({
        geometryInstances: core,
        appearance: new PolylineColorAppearance({ translucent: false }),
        asynchronous: true,
      }),
    );
    if (fills.length) {
      boundaryFillPrimitive = scene.primitives.add(
        new Primitive({
          geometryInstances: fills,
          appearance: new PerInstanceColorAppearance({ translucent: true, closed: false, flat: true }),
          asynchronous: true,
        }),
      );
    }
    scene.requestRender();
  }

  /**
   * Every country's outline at once — a political-map layer, independent of
   * imagery basemap choice. Off by default (the "Borders" button), and one
   * Primitive for all ~180 countries rather than one each: this is scenery,
   * not a pickable layer, so there is nothing an id per-country would buy.
   */
  let bordersPrimitive: Primitive | null = null;
  let bordersOn = false;
  let bordersData: { iso3: string; rings: number[][][] }[] = [];
  const BORDER_HEIGHT = 250; // below the profile highlight (ROUTE_HEIGHT-100) and every arc

  function rebuildBorders() {
    if (bordersPrimitive) {
      scene.primitives.remove(bordersPrimitive);
      bordersPrimitive = null;
    }
    if (!bordersData.length) return;
    const color = Color.fromCssColorString("#7dd3fc").withAlpha(0.3);
    const core: GeometryInstance[] = [];
    for (const cb of bordersData) {
      for (const ring of cb.rings) {
        if (ring.length < 2) continue;
        const flat: number[] = [];
        for (const [lon, lat] of ring) flat.push(lon, lat);
        core.push(
          new GeometryInstance({
            geometry: new PolylineGeometry({
              positions: Cartesian3.fromDegreesArrayHeights(withHeight(flat, BORDER_HEIGHT)),
              width: 1,
              arcType: ArcType.GEODESIC,
              vertexFormat: PolylineColorAppearance.VERTEX_FORMAT,
            }),
            attributes: { color: ColorGeometryInstanceAttribute.fromColor(color) },
          }),
        );
      }
    }
    if (!core.length) return;
    bordersPrimitive = scene.primitives.add(
      new Primitive({
        geometryInstances: core,
        appearance: new PolylineColorAppearance({ translucent: true }),
        asynchronous: true,
        show: bordersOn,
      }),
    );
    scene.requestRender();
  }

  function setBorders(countries: { iso3: string; rings: number[][][] }[]) {
    bordersData = countries;
    rebuildBorders();
  }

  function showBorders(on: boolean) {
    bordersOn = on;
    if (bordersPrimitive) bordersPrimitive.show = on;
    scene.requestRender();
  }

  /* ----------------------------------------------------------------- routes */

  const routePrimitives = new Map<string, Primitive[]>();

  /**
   * What each source's routes looked like when they were last built.
   *
   * Line geometry used to be built once per source and never again, which is
   * right for the layer it was written for — submarine cables do not move. It
   * is WRONG for a hazard area. A SIGMET polygon is amended as the storm
   * travels and withdrawn when it expires, so a build-once layer would pin the
   * first outlines it ever saw to the globe and keep drawing them after the
   * hazard had gone: precisely the stale-area claim the server takes care not
   * to make.
   *
   * So the signature below decides. Same routes, same ids, nothing rebuilt and
   * the cable layer costs exactly what it did before; a changed set is torn
   * down and rebuilt once.
   */
  const routeSignatures = new Map<string, string>();

  function routeSignature(list: Route[]): string {
    // Ids encode source, issuing office and validity start, so a reissued
    // message changes the signature even when the polygon is identical.
    return list.length + ":" + list.map((r) => r.id).join(",");
  }

  /**
   * Build line geometry once, as batched primitives.
   *
   * WHY NOT PolylineCollection, WHICH IS ALREADY HERE
   * PolylineCollection joins consecutive vertices with a STRAIGHT LINE THROUGH
   * 3D SPACE, not along the surface. Cable vertices are often hundreds of
   * kilometres apart, and the chord between two points 500 km apart sags about
   * 5 km below the ellipsoid at its midpoint — 1,000 km apart sags 20 km. Those
   * mid-segments sink underground, fail the depth test against the globe, and
   * the line appears chopped into disconnected pieces. That is exactly the
   * "cuts and uneven" look, and no amount of raising the height fixes it,
   * because the sag scales with segment length.
   *
   * PolylineGeometry with arcType GEODESIC interpolates along the surface and
   * densifies to a granularity, so a 1,000 km leg becomes a smooth arc that
   * stays above ground for its whole length.
   *
   * Everything batches into two primitives — a dark casing and the coloured core
   * — rather than one per cable, so 728 cables cost two draw calls. The casing
   * is what makes a flat line read as a rounded tube against busy imagery; it is
   * the difference between "lines drawn on a map" and something with depth.
   */
  /**
   * The vertical extent of an area, in metres, as [floor, roof].
   *
   * WHICH LAYERS GET A VOLUME AND WHY. An aviation hazard genuinely occupies a
   * slab of air — a SIGMET is filed with a base and a top, and "thunderstorms
   * to FL450" means the storm tops out at 45,000 ft and an airliner cannot
   * simply climb over it. Drawing that as a solid is not decoration, it is the
   * filed data. A flight restriction is the same shape of claim: closed sky up
   * to a stated ceiling.
   *
   * TERRITORY IS NOT A VOLUME. The Ukraine front line is a claim about ground,
   * and extruding it into a wall would invent a dimension the source never
   * reported. It stays flat, which is also what makes the two read as
   * different kinds of thing at a glance — the point of the exercise.
   *
   * THE HEIGHT IS EXAGGERATED, AND THAT IS A CHOICE WORTH STATING. 45,000 ft
   * is 13.7 km against an Earth radius of 6,378 km — two tenths of one percent,
   * invisible from any distance you would view a continent at. The satellite
   * layer already faced this exact problem and solved it the same way (see
   * orbitHeight): show the real ordering and the real proportions, at a scale
   * you can actually see. The tooltip always carries the true flight level, so
   * nothing here is the only account of the number.
   */
  const HAZARD_VOLUME_SCALE = 22;
  const FT_TO_M = 0.3048;

  function hazardVolume(route: Route): [number, number] {
    const ft = (v: unknown) => {
      const n = Number(v);
      return Number.isFinite(n) && n > 0 ? n : 0;
    };
    // SIGMETs file a base and a top; a TFR files a ceiling from the surface.
    const topFt = ft(route.props?.top_ft) || ft(route.props?.ceiling_ft);
    if (!topFt) {
      // No filed vertical extent: a flat wash at the usual height.
      return [ROUTE_HEIGHT - 50, ROUTE_HEIGHT - 49];
    }
    const baseFt = ft(route.props?.base_ft);
    const floor = ROUTE_HEIGHT - 50 + baseFt * FT_TO_M * HAZARD_VOLUME_SCALE;
    const roof = ROUTE_HEIGHT - 50 + topFt * FT_TO_M * HAZARD_VOLUME_SCALE;
    // Never let a rounding case produce a zero-height solid, which Cesium
    // draws as an invisible degenerate rather than as the cap you meant.
    return [floor, Math.max(roof, floor + 1)];
  }

  /**
   * RELATIONSHIP ARCS GET A DIFFERENT TREATMENT FROM EVERY OTHER LINE ON THIS
   * GLOBE, AND ONLY WHEN THERE ARE FEW OF THEM.
   *
   * A cable or a hazard outline is infrastructure or a fact about the
   * ground; the eleven relationship layers (arms, trade, aid, alliances...)
   * are the "who sends what to whom" arcs a country profile is built
   * around, and a normal reader has to be able to tell "money moving from
   * China to Kenya" apart from "a submarine cable" at a glance. So instead
   * of the flat, ground-hugging line every other Route gets, a relationship
   * arc RISES — a real height-varying curve peaking at its midpoint, the
   * same visual language flight-path globes use — with a soft glow and a
   * flowing dashed core that marches from origin to destination.
   *
   * THIS IS TIER-GATED ON COUNT, NOT ON WHETHER A PROFILE IS OPEN. Scene.ts
   * has no idea what a country profile is — profile.ts already narrows a
   * relationship source down to one country's arcs before calling
   * setRoutes, so "few enough to arc nicely" and "a profile is open" are
   * the same condition in practice. Browsing china_projects unfiltered
   * (5,775 arcs) falls back to the cheap flat rendering automatically; open
   * a profile and its dozen-or-so arcs get the full treatment. No source in
   * this codebase needs to know which situation it is in.
   */
  /**
   * ELEVEN LAYERS DRAWN THE SAME WAY IS ITS OWN CONFUSION.
   *
   * Colour alone (each layer's own symbol colour) is not enough to tell a
   * weapons transfer from a remittance from a UN vote once several are on
   * at once — they were all "a glowing arc with a moving dash", which
   * reads as one undifferentiated thing. Three shapes of relationship get
   * three shapes of line instead:
   *
   *  - FLOW  money and people actually moving: aid, investment, trade,
   *    remittances. Glowing, animated, dashed core marching toward the
   *    destination — motion is the honest visual for something that flows.
   *  - BOND  a standing tie that is true on a given day, not a flow: a
   *    treaty, an embassy, a UN voting pattern, where people have settled.
   *    Thin, static, no glow — present, not moving.
   *  - CONFLICT  an adversarial fact: an arms transfer, a fought war. Bold
   *    and solid, no glow, no motion — a line that states something
   *    starkly rather than showing it happening.
   */
  /**
   * THE SAME MAGNITUDE THAT DECIDES RANK ALSO DECIDES WIDTH.
   *
   * flowmap.gl (deck.gl's own flow-map layer) and UNHCR's own published
   * data-visualisation guidelines both single this out: width proportional
   * to the flow's actual size is what lets a reader compare two arcs
   * without opening the panel. Every arc used to draw at one of three
   * fixed widths regardless of whether it was $200m or $2m — this fixes
   * that. Mirrors profile.ts's own edgeWeight (same priority list, so
   * "biggest" means the same thing in both places), but scene.ts does not
   * import from profile.ts, so it is a second, small copy rather than a
   * cross-module dependency for one function.
   */
  const WEIGHT_KEYS = [
    "share_pct", "amount_usd", "tiv_musd", "capacity_mw",
    "capacity_mcm_per_day", "trade_usd", "air_value_usd",
    "agreement_pct", "usd_millions",
  ];
  function routeWeight(route: Route): number {
    const props = route.props;
    if (!props) return 0;
    for (const k of WEIGHT_KEYS) {
      const v = Number(props[k]);
      if (Number.isFinite(v) && v > 0) return v;
    }
    return 0;
  }

  // Above this many arcs for one source, the per-polyline glow+dash
  // materials would cost more draw calls than the view is worth — fall
  // back to the batched flat rendering every other Route uses.
  const ARC_TIER_MAX = 400;

  const flowLines = scene.primitives.add(new PolylineCollection()) as PolylineCollection;
  const flowLinesBySource = new Map<string, Polyline[]>();
  // Every flowing polyline in one flat list, so the animation loop below
  // does not have to walk the by-source map every frame.
  const flowAnimated: { line: Polyline; speed: number }[] = [];
  /**
   * Each line's own alpha at creation, so highlightArc can dim every OTHER
   * arc and later put them back at exactly what they were — a glow line
   * and a calm line were never the same brightness to begin with, and
   * "restore" has to mean that, not "set to 1".
   */
  const flowLineBaseAlpha = new Map<Polyline, number>();
  function trackBaseAlpha(line: Polyline) {
    const a = (line.material?.uniforms?.color as Color | undefined)?.alpha;
    flowLineBaseAlpha.set(line, typeof a === "number" ? a : 1);
  }

  /**
   * A real height-varying curve between two points, not a flat line.
   *
   * EllipsoidGeodesic gives the correct surface path (so the arc still
   * follows the shortest route over the globe, same as arcType GEODESIC
   * would); the height at each sample follows a sine curve peaking at the
   * midpoint, scaled by the route's own distance — a hop across a border
   * arcs gently, a hop across the planet arcs dramatically, the same
   * proportion a real flight-path visualisation uses. Sampled densely
   * enough (48 points) that PolylineCollection's straight chords between
   * consecutive points are visually indistinguishable from the curve —
   * see the "WHY NOT PolylineCollection" note above on flat cables, which
   * this deliberately does not apply to: that problem is chords sagging
   * BELOW the surface on a near-ground line, and every point here is
   * already tens to hundreds of kilometres up.
   */
  const ARC_SAMPLES = 48;
  const ARC_HEIGHT_RATIO = 0.14;
  const ARC_MIN_PEAK_M = 60_000;
  const ARC_MAX_PEAK_M = 900_000;

  function arcedPositions(fromLon: number, fromLat: number, toLon: number, toLat: number): Cartesian3[] {
    const start = Cartographic.fromDegrees(fromLon, fromLat);
    const end = Cartographic.fromDegrees(toLon, toLat);
    const geodesic = new EllipsoidGeodesic(start, end);
    const distanceM = geodesic.surfaceDistance;
    const peak = CesiumMath.clamp(distanceM * ARC_HEIGHT_RATIO, ARC_MIN_PEAK_M, ARC_MAX_PEAK_M);
    const positions: Cartesian3[] = [];
    for (let i = 0; i <= ARC_SAMPLES; i++) {
      const t = i / ARC_SAMPLES;
      const carto = geodesic.interpolateUsingFraction(t);
      const height = ROUTE_HEIGHT + peak * Math.sin(t * Math.PI);
      positions.push(Cartesian3.fromRadians(carto.longitude, carto.latitude, height));
    }
    return positions;
  }

  /**
   * One relationship arc, as two polylines sharing the same curve: a wide,
   * soft, steady glow underneath and a bright, flowing dashed core on top.
   * The dash is what makes a reader's eye follow it from one country to
   * the other without being told to — the direction of flow IS the claim.
   *
   * FRESH Material every time, never shared — see the note above on why a
   * cached Material gets destroyed out from under a polyline.
   */
  // Only the biggest few edges per source get the full glow+flow treatment
  // — animating every polyline's material every frame is real per-frame
  // cost, and a hundred marching dashes converging on one country reads as
  // static anyway once there are that many. profile.ts hands this function
  // an already-weight-sorted list (biggest first), so "first N" IS "biggest
  // N" — no re-ranking needed here.
  const FLOW_ANIMATE_MAX = 10;

  function addFlowArc(source: string, route: Route, positions: Cartesian3[], color: Color, rank: number, weight01: number, into: Polyline[]) {
    const id = { source, route };
    const kind: RelationKind = RELATION_KIND[source] ?? "flow";
    // 0.4..1.6 — a zero-weight edge (no magnitude prop at all) still reads
    // as a real line, a maximal one stands out without swallowing its
    // neighbours. Same idea flowmap.gl and UNHCR's own flow-map guidance
    // both call for: width proportional to size, not one fixed width for
    // everything.
    const scale = 0.4 + weight01 * 1.2;

    if (kind === "bond") {
      // A standing tie, not a flow: PolylineArrow is Cesium's own built-in
      // "which way" material — a static, cheap, unambiguous direction cue
      // now that this kind carries no motion at all.
      const bond = flowLines.add({
        positions,
        width: 5 * scale,
        material: Material.fromType("PolylineArrow", {
          color: Color.fromAlpha(color, 0.85),
        }),
        id,
      }) as Polyline;
      trackBaseAlpha(bond);
      into.push(bond);
      return;
    }

    if (kind === "conflict") {
      // An adversarial fact, stated rather than shown happening: bold,
      // arrow-shaped, no glow, no motion.
      const line = flowLines.add({
        positions,
        width: 5 * scale,
        material: Material.fromType("PolylineArrow", {
          color: Color.fromAlpha(color, 0.9),
        }),
        id,
      }) as Polyline;
      trackBaseAlpha(line);
      into.push(line);
      return;
    }

    // kind === "flow": money or people actually moving. Only the biggest
    // few edges per source get the full glow+dash treatment — animating
    // every polyline's material every frame is real per-frame cost, and a
    // hundred marching dashes converging on one country reads as static
    // anyway once there are that many. profile.ts hands this function an
    // already-weight-sorted list (biggest first), so "first N" IS
    // "biggest N" — no re-ranking needed here.
    if (rank < FLOW_ANIMATE_MAX) {
      const glow = flowLines.add({
        positions,
        width: 9 * scale,
        material: Material.fromType("PolylineGlow", {
          color: Color.fromAlpha(color, 0.55),
          glowPower: 0.18,
        }),
        id,
      }) as Polyline;
      const flow = flowLines.add({
        positions,
        width: 3 * scale,
        material: Material.fromType("PolylineDash", {
          color,
          gapColor: Color.fromAlpha(color, 0.05),
          dashLength: 14.0,
        }),
        id,
      }) as Polyline;
      trackBaseAlpha(glow);
      trackBaseAlpha(flow);
      into.push(glow, flow);
      // A longer arc's dash should not crawl at the same apparent speed as
      // a short one, or a hop next door looks frantic next to one across
      // the planet — scale by the number of dash cycles the path spans.
      const speed = 0.6 + Math.min(positions.length / ARC_SAMPLES, 3) * 0.15;
      flowAnimated.push({ line: flow, speed });
      return;
    }
    // Past the animated head: one plain, calm, still-arced line. Same
    // curve, no glow shader, no per-frame material write — visible and
    // pickable, not competing for attention with the top edges.
    const calm = flowLines.add({
      positions,
      width: 2 * scale,
      material: Material.fromType("Color", { color: Color.fromAlpha(color, 0.65) }),
      id,
    }) as Polyline;
    trackBaseAlpha(calm);
    into.push(calm);
  }

  /**
   * Click one arc, and every OTHER arc currently on screen fades back —
   * "what every arc is clicked it should be highlighted and other should
   * go [a bit] dim". Iterates the live PolylineCollection rather than a
   * side index: every flow polyline already carries {source, route} as
   * its own `id` (set in addFlowArc, above), so there is nothing else to
   * keep in sync.
   */
  function highlightArc(source: string, routeId: string) {
    for (let i = 0; i < flowLines.length; i++) {
      const line = flowLines.get(i);
      const pid = line.id as { source?: string; route?: Route } | undefined;
      const isTarget = pid?.source === source && pid?.route?.id === routeId;
      const mat = line.material;
      const c = mat?.uniforms?.color as Color | undefined;
      if (!c) continue;
      const base = flowLineBaseAlpha.get(line) ?? c.alpha;
      c.alpha = isTarget ? base : base * 0.12;
    }
    scene.requestRender();
  }

  function clearArcHighlight() {
    for (let i = 0; i < flowLines.length; i++) {
      const line = flowLines.get(i);
      const c = line.material?.uniforms?.color as Color | undefined;
      if (!c) continue;
      c.alpha = flowLineBaseAlpha.get(line) ?? c.alpha;
    }
    scene.requestRender();
  }

  let lastFlowAt = 0;
  scene.preRender.addEventListener(() => {
    if (!flowAnimated.length) return;
    const now = performance.now();
    const dt = lastFlowAt ? Math.min((now - lastFlowAt) / 1000, 0.1) : 0;
    lastFlowAt = now;
    if (dt <= 0) return;
    for (const { line, speed } of flowAnimated) {
      const mat = line.material;
      if (!mat?.uniforms) continue;
      // Negative: the dash pattern's own texture runs start-to-end along
      // the positions array, so decreasing the offset is what reads as
      // motion FROM the first position TOWARD the last.
      mat.uniforms.dashOffset -= dt * speed * 40.0;
    }
  });

  function setRoutes(routes: Map<string, Route[]>) {
    for (const [source, list] of routes) {
      const sig = routeSignature(list);
      if (routeSignatures.get(source) === sig) continue; // unchanged
      routeSignatures.set(source, sig);

      // Tear down the previous build before replacing it. Cesium owns these
      // objects; dropping the reference without removing them leaks GPU
      // buffers, which on a ten-minute refresh accumulates all day.
      const old = routePrimitives.get(source);
      if (old) {
        for (const prim of old) scene.primitives.remove(prim);
        routePrimitives.delete(source);
      }
      const oldFlow = flowLinesBySource.get(source);
      if (oldFlow) {
        for (const line of oldFlow) {
          flowLines.remove(line);
          flowLineBaseAlpha.delete(line);
          const idx = flowAnimated.findIndex((f) => f.line === line);
          if (idx >= 0) flowAnimated.splice(idx, 1);
        }
        flowLinesBySource.delete(source);
      }
      const useFlowArc = RELATIONSHIP_SOURCES.has(source) && list.length > 0 && list.length <= ARC_TIER_MAX;
      const flowBuilt: Polyline[] = [];
      let flowRank = 0;
      // list is already weight-sorted (profile.ts) when a profile narrowed
      // it, so its own first element is the max; falls back to scanning
      // when it is not (an unfiltered relationship layer, still under the
      // arc-tier cap) so width scaling is correct either way.
      const flowMaxWeight = useFlowArc ? Math.max(0, ...list.map(routeWeight)) : 0;

      const core: GeometryInstance[] = [];
      const fills: GeometryInstance[] = [];
      // A route with no colour of its own takes the layer's. Cables carry
      // TeleGeography's own palette; a hazard area has no upstream colour and
      // should match the mark at its centre rather than borrow the cables' blue.
      const base = symbolFor(source).color ?? [125, 211, 252];
      const layerColor = Color.fromBytes(...base, 255);

      for (const route of list) {
        const css = String(route.props?.color ?? "");
        let color: Color;
        try {
          // Cesium throws on an unparseable colour string rather than degrading.
          color = css ? Color.fromCssColorString(css) : layerColor;
        } catch {
          color = layerColor;
        }
        if (!color) color = layerColor;

        /**
         * AN OUTLINE IS CATEGORISED LIKE A MARK, because it is the same claim.
         *
         * Every hazard area was drawn in one flat layer colour, so volcanic
         * ash closing an airspace looked exactly like moderate turbulence, and
         * a liberated district looked exactly like an occupied one. The mark at
         * the centre was already coloured by category and the outline around it
         * was not, which made the shape the less informative half of the pair.
         *
         * colorFor wants a Point; a Route is not one, but it carries the same
         * props, so it is handed a stand-in. That also means the viewer's own
         * colour-by choice reaches the outlines for free.
         */
        if (!css) {
          const asPoint = {
            id: route.id,
            lat: 0,
            lon: 0,
            time: "",
            props: route.props,
          } as unknown as Point;
          color = Color.fromBytes(...colorFor(source, asPoint, base), 255);
        }

        /**
         * AN AREA IS FILLED, NOT JUST OUTLINED.
         *
         * A ring of thin line is a shape you have to trace to read, and at
         * globe distance a 5 NM restriction is a dot of outline with nothing
         * inside it. A translucent wash says "this region" at a glance, which
         * is the entire content of a SIGMET or a TFR.
         *
         * Only a single closed ring is filled. Segments that were split at the
         * antimeridian are no longer a ring, and handing Cesium an open path as
         * a polygon fills whatever it decides the interior is — usually most of
         * the hemisphere. Those keep their outline and go unfilled, which is
         * the honest degradation.
         */
        if (route.segments.length === 1 && route.segments[0].length >= 4) {
          const ring = route.segments[0];
          const first = ring[0];
          const last = ring[ring.length - 1];
          if (first[0] === last[0] && first[1] === last[1]) {
            const flat: number[] = [];
            // Drop the repeated closing vertex: PolygonGeometry closes itself,
            // and a duplicate final point makes it degenerate.
            for (let i = 0; i < ring.length - 1; i++) {
              flat.push(ring[i][0], ring[i][1]);
            }
            const [floor, roof] = hazardVolume(route);
            fills.push(
              new GeometryInstance({
                geometry: new PolygonGeometry({
                  polygonHierarchy: new PolygonHierarchy(
                    Cartesian3.fromDegreesArray(flat),
                  ),
                  extrudedHeight: roof,
                  height: floor,
                  // FLAT_VERTEX_FORMAT, matching the flat appearance below.
                  // The lit VERTEX_FORMAT asks for normals the flat shader
                  // never reads, and the mismatch draws nothing at all —
                  // silently, with the primitive present and empty.
                  vertexFormat: PerInstanceColorAppearance.FLAT_VERTEX_FORMAT,
                }),
                attributes: {
                  // fromAlpha rather than rebuilding the colour from bytes:
                  // Cesium stores components as 0-1 floats, so multiplying them
                  // back up by 255 is a conversion waiting to be got wrong.
                  // 0.30, NOT 0.18. The first attempt was almost certainly
                  // drawing — it was just a pale blue wash at 18% over bright
                  // blue ocean, which is indistinguishable from not drawing at
                  // all. Combined with the per-hazard colours the wash now
                  // carries, this is the difference between a shape and a
                  // statement.
                  color: ColorGeometryInstanceAttribute.fromColor(
                    Color.fromAlpha(color, 0.3),
                  ),
                },
                id: { source, route },
              }),
            );
          }
        }

        if (useFlowArc && route.segments.length === 1 && route.segments[0].length === 2) {
          // The relationship-arc contract: every route in these eleven
          // sources is exactly one two-point segment, origin to
          // destination (see graph.go's own doc comment on the same
          // contract). A route that somehow carries more points — it
          // should not, but nothing enforces it client-side — falls
          // through to the ordinary flat rendering below instead of
          // guessing which two points are the real endpoints.
          const [[fromLon, fromLat], [toLon, toLat]] = route.segments[0];
          const positions = arcedPositions(fromLon, fromLat, toLon, toLat);
          const weight01 = flowMaxWeight > 0 ? routeWeight(route) / flowMaxWeight : 0;
          addFlowArc(source, route, positions, color, flowRank++, weight01, flowBuilt);
          continue;
        }

        for (const seg of route.segments) {
          if (seg.length < 2) continue;
          const flat: number[] = [];
          for (const [lon, lat] of seg) flat.push(lon, lat);

          core.push(
            new GeometryInstance({
              geometry: new PolylineGeometry({
                positions: Cartesian3.fromDegreesArrayHeights(
                  withHeight(flat, ROUTE_HEIGHT),
                ),
                width: 3.0,
                arcType: ArcType.GEODESIC,
                vertexFormat: PolylineColorAppearance.VERTEX_FORMAT,
              }),
              attributes: { color: ColorGeometryInstanceAttribute.fromColor(color) },
              id: { source, route },
            }),
          );

        }
      }
      if (flowBuilt.length) flowLinesBySource.set(source, flowBuilt);

      if (!core.length) continue;

      // asynchronous: true builds the geometry in web workers. At 1,940 segments
      // the synchronous path locks the frame for close to a second.
      //
      // NO DARK CASING. An outline pass under the colour reads as grime against
      // satellite imagery — the reference implementation draws flat opaque
      // colour and is cleaner for it. Depth on this layer comes from the shaded
      // relief underneath, not from the lines.
      const prims = [
        scene.primitives.add(
          new Primitive({
            geometryInstances: core,
            appearance: new PolylineColorAppearance({ translucent: false }),
            asynchronous: true,
          }),
        ) as Primitive,
      ];
      // The wash goes in as its own primitive so it can be translucent while
      // the outline above it stays solid. Added after, so it draws over the
      // imagery and under nothing that matters.
      if (fills.length) {
        prims.push(
          scene.primitives.add(
            new Primitive({
              geometryInstances: fills,
              appearance: new PerInstanceColorAppearance({
                translucent: true,
                // closed, because these are now solids rather than flat caps —
                // an open volume shows its inside faces through the outside.
                closed: true,
                flat: true,
              }),
              asynchronous: true,
            }),
          ) as Primitive,
        );
      }
      routePrimitives.set(source, prims);
    }
  }

  // Cesium fires camera.changed only after the camera has moved by a set
  // fraction of the view, which is exactly the "settled somewhere new" signal
  // the HUD wants — no throttling of our own needed.
  scene.camera.percentageChanged = 0.15;
  const cameraCbs: Array<() => void> = [];
  scene.camera.changed.addEventListener(() => cameraCbs.forEach((cb) => cb()));

  /**
   * "The user took the camera" — detected with plain passive DOM listeners
   * rather than a second Cesium ScreenSpaceEventHandler.
   *
   * Cesium's camera controller owns the input pipeline on this canvas. Adding
   * our own handler for WHEEL and LEFT_DOWN just to notice interaction means
   * competing with it for the events that make the globe move, for something
   * that needs no interpretation at all. Passive listeners cannot interfere by
   * construction — the browser will not even let them call preventDefault.
   */
  const interactCbs: Array<() => void> = [];
  const fireInteract = () => interactCbs.forEach((cb) => cb());
  for (const evt of ["pointerdown", "wheel", "touchstart"]) {
    scene.canvas.addEventListener(evt, fireInteract, { passive: true });
  }

  /**
   * Wheel counter, for telling two very different failures apart.
   *
   * "Zoom does not work" has two possible causes and they need opposite fixes:
   * the wheel events never reach the canvas (something is covering it, or the
   * listener is on the wrong element), or they arrive and Cesium declines to act
   * on them (a limit, a disabled flag, a failed pick). Counting arrivals settles
   * which one it is in a single glance instead of another round of guessing.
   */
  /**
   * Does CESIUM see the wheel, or only we?
   *
   * Our own listener firing proves the event reached the canvas. It does not
   * prove Cesium's CameraEventAggregator — which owns a separate handler on that
   * same canvas — picked it up, and only the aggregator's view of the wheel can
   * reach handleZoom. Reaching into the private _aggregator is not something to
   * ship, but three rounds of inference have now been wrong and this is the one
   * measurement that separates "event lost before Cesium" from "Cesium saw it
   * and declined".
   */
  const agg = (camCtl as unknown as {
    _aggregator?: { isMoving(type: number, mod?: number): boolean };
  })._aggregator;

  scene.canvas.addEventListener(
    "wheel",
    (e) => {
      const ev = e as WheelEvent;
      // SAMPLED HERE, NOT IN preUpdate. Cesium's aggregator is reset at the end
      // of screenSpaceCameraController.update(), which initializeFrame() runs
      // BEFORE preUpdate is raised — so a probe there always reads zero whether
      // or not Cesium saw anything. Cesium registers its wheel listener on this
      // same canvas at Viewer construction, before this one, so by the time we
      // run its handler has already recorded the movement and isMoving is still
      // live.
      if (agg?.isMoving?.(CameraEventType.WHEEL)) {
        return; // Cesium took the event; its own zoom will run this frame.
      }

      /**
       * FALLBACK ZOOM — runs only when Cesium declined the wheel.
       *
       * Dragging to rotate works, which proves Cesium's event handler is alive
       * and receiving input on this canvas; only the wheel path fails here. I
       * have not yet proven why, and after several wrong theories I would rather
       * ship a working zoom than another diagnosis.
       *
       * The guard above is what makes this safe to leave in: on any machine
       * where Cesium's own wheel handling works, isMoving is true and this code
       * never runs, so there is no double-zoom. It disables itself.
       *
       * The step is proportional to altitude because a fixed step is unusable at
       * both ends — 100 km is imperceptible from 26,000 km up and catastrophic
       * at 2 km. The floor keeps the last approach from stalling.
       */
      const h = scene.camera.positionCartographic.height;
      const step = Math.max(500, h * 0.22);
      if (ev.deltaY < 0) {
        // Never cross the surface: leave at least a few hundred metres.
        scene.camera.zoomIn(Math.min(step, Math.max(0, h - 300)));
      } else {
        scene.camera.zoomOut(step);
      }
      cameraCbs.forEach((cb) => cb());
    },
    { passive: true },
  );

  /**
   * Raster overlays sit ABOVE the basemap and below everything else.
   *
   * Added with show=false and toggled rather than added and removed: creating an
   * ImageryLayer tears down and re-requests every visible tile, so a toggle
   * would re-download the layer each time it came back.
   */
  const overlayLayers = new Map<string, ImageryLayer>();

  function addOverlay(id: string, url: string, maxZoom: number, credit: string) {
    if (overlayLayers.has(id)) return;
    const layer = viewer.imageryLayers.addImageryProvider(
      new UrlTemplateImageryProvider({
        url,
        maximumLevel: maxZoom,
        credit: new Credit(credit, false),
      }),
    );
    layer.show = false;
    // Alerts are a dense red-orange wash; at full strength they hide the coast
    // lines that make them locatable.
    layer.alpha = 0.85;
    overlayLayers.set(id, layer);
  }

  function showOverlay(id: string, on: boolean) {
    const l = overlayLayers.get(id);
    if (l) l.show = on;
  }

  /**
   * THE DETAIL LAYER: one source, drawn properly, for the current view.
   *
   * The main layers are deliberately thinned — a whole-globe view cannot show
   * 12,000 fires or 9,000 vessels and still be read. This is the escape hatch:
   * pick one layer, and it is fetched by bounding box and drawn with real icons,
   * sub-type colouring and no significance cut.
   *
   * ONE AT A TIME, ON PURPOSE. A button that did this for every layer at once
   * would pull every source's full extent on every camera move, which is the
   * behaviour we just spent a refactor removing.
   */
  const detail = scene.primitives.add(new BillboardCollection({ scene })) as BillboardCollection;
  let detailSource: string | null = null;

  function setDetail(source: string | null, points: Point[], exaggerate: boolean) {
    detail.removeAll();
    detailSource = source;
    if (!source) return;

    for (const p of points) {
      if (!Number.isFinite(p.lat) || !Number.isFinite(p.lon)) continue;
      if (isFiltered(source, p)) continue;
      const sym = symbolFor(source, p);
      const color = colorFor(source, p, sym.color);
      const bb = detail.add({
        position: Cartesian3.fromDegrees(p.lon, p.lat, heightOf(p.alt, exaggerate)),
        heightReference: scene.mode !== SceneMode.SCENE2D && (p.alt ?? 0) <= 0 ? CLAMPED : HeightReference.NONE,
        disableDepthTestDistance: scene.mode === SceneMode.SCENE2D ? Number.POSITIVE_INFINITY : 0,
        scale: sizeFor(source, p, sym.size) / BILLBOARD_PX,
        horizontalOrigin: HorizontalOrigin.CENTER,
        verticalOrigin: VerticalOrigin.CENTER,
        // NO distanceDisplayCondition. That is the whole point of this layer.
        id: { source, point: p } as Picked,
      });
      bb.setImage(`${sym.icon}|${color.join(",")}`, billboardFor(sym.icon, color));

      if (sym.rotates) {
        // Course over ground beats heading for a ship: heading is where the bow
        // points, course is where it is actually going, and for a vessel being
        // set by current the two differ visibly.
        const t = Number(p.props?.course ?? p.props?.track ?? p.props?.heading ?? NaN);
        if (Number.isFinite(t)) {
          bb.alignedAxis = northAt(p.lat, p.lon);
          bb.rotation = -(t - noseOffsetDeg(sym.icon)) * DEG;
        }
      }
    }
  }

  /**
   * The lon/lat box the camera can currently see.
   *
   * Returns null when the globe's limb is in view — at that point the "view" is
   * most of a hemisphere, a rectangle is a poor description of it, and a bbox
   * query would ask for more than the detail layer is meant to draw.
   */
  function viewBounds() {
    const rect = viewRectangle();
    if (!rect) return null;
    const d = 180 / Math.PI;
    return {
      minLon: rect.west * d,
      minLat: rect.south * d,
      maxLon: rect.east * d,
      maxLat: rect.north * d,
    };
  }

  /* --------------------------------------------------------------- orbits */

  /**
   * The satellite layer, propagated locally.
   *
   * WHY THIS IS NOT JUST ANOTHER LAYER
   * Every other layer is a list of positions the server observed. Satellites are
   * a list of ORBITS, and the difference changes what the client has to do:
   * instead of downloading 3.2 MB of new positions every ten seconds and
   * rebuilding twelve thousand primitives, the points are built ONCE and their
   * positions advanced in place on a timer.
   *
   * Updating a position is a buffer write. Rebuilding a collection re-uploads
   * the whole vertex buffer to the GPU. At 12,000 objects, every ten seconds,
   * that gap is the difference between a smooth globe and a stuttering one.
   */
  let orbitEls: OrbitElement[] = [];
  let orbitPrims: Array<{ position: Cartesian3; show: boolean } | null> = [];

  /**
   * SATELLITES ARE BILLBOARDS, NOT POINTS — and they are billboards everywhere.
   *
   * They used to be a PointPrimitiveCollection, because twelve thousand icons
   * was ruinous when the whole collection was REBUILT EVERY TEN SECONDS as
   * positions advanced. That rebuild is gone: elements change every six hours
   * and positions are now written in place, so the cost that justified points
   * no longer exists.
   *
   * What the points cost instead was consistency. The detail layer ("show all
   * in view") has always been a BillboardCollection, so the same satellite was
   * a dot on the globe and a satellite when you asked to see the layer
   * properly — the shape changed depending on which button you had pressed,
   * which reads as a rendering bug because it is one.
   *
   * The icons are cheap here for a reason worth stating: billboardFor caches on
   * `icon|colour`, so eleven constellation colours are ELEVEN textures shared by
   * twelve thousand billboards, not twelve thousand textures.
   */
  const orbitBillboards = scene.primitives.add(
    new BillboardCollection({ scene }),
  ) as BillboardCollection;

  /**
   * ORBIT PATHS, FOR A BOUNDED FEW.
   *
   * The layer had no tracks at all, which makes twelve thousand marks read as
   * scattered confetti rather than as things on rails — the one fact about a
   * satellite that a static dot cannot express.
   *
   * Drawing all of them is not a tuning question, it is arithmetic: twelve
   * thousand paths at 128 samples is 1.5 million vertices, re-swept every time
   * the elements change. So the rule is the same one the tethers already use —
   * a path answers "where is that thing going", which you ask about the ISS and
   * about whatever you just clicked, and never about the ten thousandth
   * Starlink.
   *
   * Space stations get one always, so the feature is visible without having to
   * discover it. Anything else gets one when you click it.
   */
  const orbitTracks = scene.primitives.add(new PolylineCollection()) as PolylineCollection;
  let orbitFocus: number | null = null;

  /**
   * Whether the satellite layer is drawn in the spread view. Lives HERE rather
   * than being passed into setOrbits because the tick below repositions every
   * satellite four times a second and needs the current value each time — the
   * toggle used to reach sync() and setDetail() and never this path, which is
   * why the old button visibly did nothing.
   */
  let orbitExaggerate = true;

  /** Visual altitude of a satellite — true, or the spread view described above. */
  function orbitHeight(altM: number): number {
    if (!orbitExaggerate) return altM;
    if (altM <= ORBIT_KNEE) return altM + ORBIT_LIFT;
    return ORBIT_KNEE + ORBIT_LIFT + (altM - ORBIT_KNEE) * ORBIT_SQUEEZE;
  }

  function setOrbitExaggeration(on: boolean) {
    if (orbitExaggerate === on) return;
    orbitExaggerate = on;
    // Billboards catch up on the next tick; the paths are swept from the same
    // mapping and must be redrawn or the satellite floats off its own orbit.
    buildOrbitTracks();
  }

  /**
   * One orbit, sampled forward over a full period.
   *
   * Drawn with ArcType.NONE and straight segments between samples. This is a
   * curve through space, not a path across the ground, so geodesic
   * interpolation would bend it onto the ellipsoid and draw something that is
   * not the orbit.
   *
   * The result does not close into a ring, and that is correct rather than a
   * bug: propagate() returns earth-FIXED coordinates, so the planet turns
   * underneath the orbit and one period traces the familiar ground-track sine
   * rather than an ellipse.
   */
  function orbitPath(e: OrbitElement, now: number, steps = 128): Cartesian3[] {
    const periodMs = (1440 / e.MEAN_MOTION) * 60_000;
    const out: Cartesian3[] = [];
    for (let i = 0; i <= steps; i++) {
      const pos = propagate(e, now + (periodMs * i) / steps);
      if (!pos) continue;
      out.push(Cartesian3.fromDegrees(pos.lon, pos.lat, orbitHeight(pos.altM)));
    }
    return out;
  }

  function buildOrbitTracks() {
    orbitTracks.removeAll();
    if (!orbitBillboards.show || orbitEls.length === 0) return;

    const now = Date.now();
    for (const e of orbitEls) {
      const station = e.CONSTELLATION === "space station";
      const focused = orbitFocus != null && e.NORAD_CAT_ID === orbitFocus;
      if (!station && !focused) continue;

      // A hidden category must not keep drawing its paths — the key is a filter
      // as well as a legend, and a track is part of what gets filtered.
      const asPoint = {
        props: { constellation: e.CONSTELLATION },
      } as unknown as Point;
      if (isFiltered("satellites", asPoint)) continue;

      const positions = orbitPath(e, now);
      if (positions.length < 2) continue;

      const sym = symbolFor("satellites", asPoint);
      const c = colorFor("satellites", asPoint, sym.color);
      orbitTracks.add({
        positions,
        width: focused ? 2 : 1.2,
        material: lineMaterial(c, focused ? 0.85 : 0.4),
        arcType: ArcType.NONE,
      });
    }
  }

  function focusOrbit(noradId: number | null) {
    if (orbitFocus === noradId) return;
    orbitFocus = noradId;
    buildOrbitTracks();
  }

  function setOrbits(els: OrbitElement[], visible: boolean) {
    orbitBillboards.show = visible;
    orbitTracks.show = visible;

    // Rebuild only when the element set itself changed — every six hours or so,
    // not every tick.
    if (els !== orbitEls) {
      orbitEls = els;
      orbitBillboards.removeAll();
      orbitPrims = [];

      const now = Date.now();
      for (const e of els) {
        const pos = propagate(e, now);
        if (!pos) {
          orbitPrims.push(null);
          continue;
        }
        const asPoint = {
          id: "",
          lat: pos.lat,
          lon: pos.lon,
          time: "",
          props: { constellation: e.CONSTELLATION },
        } as unknown as Point;
        if (isFiltered("satellites", asPoint)) {
          orbitPrims.push(null);
          continue;
        }
        const sym = symbolFor("satellites", asPoint);
        // colorFor, NOT sym.color. The base colour is one amber for the whole
        // constellation set; this is what makes "colour by constellation"
        // actually reach the globe rather than only the key beside it.
        const c = colorFor("satellites", asPoint, sym.color);

        const pp = orbitBillboards.add({
          position: Cartesian3.fromDegrees(pos.lon, pos.lat, orbitHeight(pos.altM)),
          // SCALED DOWN HARD AT RANGE. A 96px satellite drawn at full size,
          // twelve thousand times, is the wall of icons that made the detail
          // view unreadable. About 11px at globe distance and 25px up close
          // keeps the silhouette legible without the layer becoming texture.
          scaleByDistance: new NearFarScalar(1e6, 0.26, 3.2e7, 0.115),
          distanceDisplayCondition: new DistanceDisplayCondition(
            0,
            rangeFor("satellites", {
              props: { constellation: e.CONSTELLATION },
            } as unknown as Point),
          ),
          id: {
            source: "satellites",
            point: {
              id: `sat-${e.NORAD_CAT_ID}`,
              lat: pos.lat,
              lon: pos.lon,
              alt: pos.altM,
              label: e.OBJECT_NAME,
              time: new Date().toISOString(),
              props: {
                constellation: e.CONSTELLATION,
                norad_id: e.NORAD_CAT_ID,
                altitude_km: Math.round(pos.altM / 1000),
                period_min: Math.round(1440 / e.MEAN_MOTION),
              },
            },
          } as unknown as Picked,
        });
        // Share the atlas entry across satellites with the same icon and colour.
        // Passing the canvas as `image` assigns a new texture ID per satellite,
        // exhausting an 8192px GPU atlas when all 12,000 objects are loaded.
        pp.setImage(`${sym.icon}|${c.join(",")}`, billboardFor(sym.icon, c));
        orbitPrims.push(pp as unknown as { position: Cartesian3; show: boolean });
      }
    }

    // Paths are swept from the same elements, so they are rebuilt whenever the
    // billboards are — and on a visibility change, which is why this sits
    // outside the `els !== orbitEls` guard above.
    buildOrbitTracks();
  }

  /**
   * Advance every satellite. Four times a second, not every frame.
   *
   * At 7.5 km/s a quarter-second step is under two kilometres, which is far
   * below a pixel at any distance this layer is read from — so a higher rate
   * buys nothing visible and costs twelve thousand position writes per frame.
   */
  let lastOrbitTick = 0;
  scene.preRender.addEventListener(() => {
    if (!orbitBillboards.show || orbitEls.length === 0) return;
    const now = Date.now();
    if (now - lastOrbitTick < 250) return;
    lastOrbitTick = now;

    for (let i = 0; i < orbitEls.length; i++) {
      const prim = orbitPrims[i];
      if (!prim) continue;
      const pos = propagate(orbitEls[i], now);
      if (!pos) continue;
      prim.position = Cartesian3.fromDegrees(pos.lon, pos.lat, orbitHeight(pos.altM));
    }
  });

  return {
    viewer,
    sync,
    setOrbits,
    focusOrbit,
    setOrbitExaggeration,
    setDetail,
    viewBounds,
    addOverlay,
    showOverlay,
    setRoutes,
    setCountryBoundary,
    setBorders,
    showBorders,
    highlightArc,
    clearArcHighlight,
    setSpinning(on: boolean) {
      spinning = on;
    },
    onInteract(cb) {
      interactCbs.push(cb);
    },
    onError(cb) {
      errorCbs.push(cb);
    },
    visibleCount,
    builtCount,
    flyTo,
    cameraView,
    setCameraView,
    mapMode,
    setMapMode,
    resizeView,
    resetView,
    onCameraChange(cb) {
      cameraCbs.push(cb);
    },
    nextBasemap() {
      setBasemap(basemapIndex + 1);
      return BASEMAPS[basemapIndex];
    },
    onSelect(cb) {
      // A plain click listener, for the same reason hover uses one: a second
      // Cesium ScreenSpaceEventHandler on this canvas fights the camera
      // controller for input.
      scene.canvas.addEventListener("click", (e) => {
        const ev = e as MouseEvent;
        const win = new Cartesian2(ev.offsetX, ev.offsetY);
        const picked = scene.pick(win);
        const id = picked?.id;
        const hit =
          id && typeof id === "object" && ("point" in id || "route" in id)
            ? (id as Picked)
            : null;
        // The globe surface under the click, independent of whatever was
        // picked there — this is what lets a click resolve to "which
        // country", even on empty water/land with no marker underneath it.
        let ground: { lon: number; lat: number } | null = null;
        const cartesian = scene.camera.pickEllipsoid(win, scene.globe.ellipsoid);
        if (cartesian) {
          const carto = Cartographic.fromCartesian(cartesian);
          ground = { lon: CesiumMath.toDegrees(carto.longitude), lat: CesiumMath.toDegrees(carto.latitude) };
        }
        cb(hit, ev.offsetX, ev.offsetY, ground);
      });
    },
    onHover(cb) {
      /**
       * Hover picking on a PLAIN DOM LISTENER, not a Cesium ScreenSpaceEventHandler.
       *
       * THIS IS WHY ZOOM WAS DEAD. Constructing a second ScreenSpaceEventHandler
       * on scene.canvas registers DOM listeners for every input type it knows
       * about — pointerdown, pointermove, pointerup, wheel — regardless of which
       * ones you actually set an action for. Cesium's own camera controller owns
       * a handler on that same canvas, and the two fight over the events that
       * move the camera. Wheel events arrived (the counter proved it) and the
       * camera never budged.
       *
       * A mousemove listener plus scene.pick() needs none of that machinery.
       */
      /**
       * PICKING IS EXPENSIVE AND IS RATIONED ACCORDINGLY.
       *
       * scene.pick renders the whole scene into an offscreen buffer to read
       * back one pixel's id. Once per animation frame sounds throttled and is
       * not: a mousemove stream is sixty frames a second, so it was sixty
       * extra full renders a second on top of the visible one.
       *
       * Two rules fix it. Pick at most every PICK_INTERVAL_MS — a hover is a
       * deliberate pause, not a sweep. And DO NOT PICK WHILE THE CAMERA IS
       * MOVING: a zoom or a drag fires mousemove continuously, and nobody
       * reading a tooltip is also spinning the globe. That combination —
       * pick and cull competing on every frame of a zoom — is what locked up.
       */
      /**
       * A HOVER IS A PAUSE, SO THE PICK WAITS FOR ONE. This is a debounce, not
       * a throttle, and the difference is the whole bug.
       *
       * The throttle it replaces was leading-edge only: it picked, then
       * DISCARDED every mousemove for the next 90 ms. Sweep across a dense
       * layer and come to rest inside that window — which is most sweeps, 90 ms
       * is a long time — and the last move is thrown away, no further mousemove
       * ever fires because the cursor has stopped, and the card goes on
       * describing whatever the last pick happened to land on. That is the
       * card that sticks: not a slow pick, a pick that never happened.
       *
       * Waiting for rest also costs far less. Picking on a timer meant up to
       * eleven picks a second for as long as the cursor sat over the canvas,
       * each one a full offscreen re-render of the scene and a synchronous
       * readback that stalls the frame. Pauses are the only moments anybody is
       * reading anyway.
       */
      const REST_MS = 70;
      /**
       * The longest a card may be withheld from someone who is still moving.
       *
       * A pure debounce never fires while the cursor keeps moving, and people
       * do scan a dense layer with a slow continuous drift rather than a series
       * of stops. Without a ceiling that reads as the hover being broken. With
       * one, a sweep still gets a card several times a second and a pause gets
       * one straight away.
       *
       * Lowered from 250 ms with the tolerance above: together those two set
       * the worst case for how long a card can describe the wrong mark, and a
       * quarter of a second of confident wrongness is long enough to read.
       */
      const MAX_WAIT_MS = 120;
      /**
       * How far the cursor may drift before the card on screen is simply wrong.
       *
       * FIVE PIXELS, NOT FOURTEEN, and the difference was the reported bug.
       *
       * Inside this radius the card is kept and merely repositioned, on the
       * reasoning that the cursor is still on the same mark. Fourteen pixels is
       * far wider than the gap between marks on a busy globe — aircraft over
       * Europe, vessels in the Gulf — so the card for the mark you LEFT would
       * follow the cursor onto the mark you arrived at and sit there, correct
       * about nothing, until the ceiling below forced a fresh pick. That is
       * exactly "it stays stuck on the first one for a while".
       *
       * Five pixels still absorbs hand tremor, which is all this was ever for.
       */
      const MOVE_TOLERANCE_PX = 5;
      /** Re-pick cadence while the globe turns under a cursor that is holding still. */
      const FOLLOW_MS = 220;
      /** The same, when no card is up — a late discovery costs nothing. */
      const IDLE_FOLLOW_MS = 600;

      let restTimer = 0;
      let lastPickAt = 0;
      let lx = 0;
      let ly = 0;
      let pickedX = 0;
      let pickedY = 0;
      let overCanvas = false;
      let atRest = false;
      let showing: Picked | null = null;

      /** One pick at the last known cursor position, and report it. */
      const pickNow = () => {
        lastPickAt = performance.now();
        pickedX = lx;
        pickedY = ly;
        const picked = scene.pick(new Cartesian2(lx, ly));
        const id = picked?.id;
        showing =
          id && typeof id === "object" && ("point" in id || "route" in id)
            ? (id as Picked)
            : null;
        cb(showing, lx, ly);
      };

      const clearCard = () => {
        if (!showing) return;
        showing = null;
        cb(null, lx, ly);
      };

      const waitForRest = () => {
        atRest = false;
        clearTimeout(restTimer);
        restTimer = window.setTimeout(() => {
          atRest = true;
          if (overCanvas && !isNavigating()) pickNow();
        }, REST_MS);
      };

      scene.canvas.addEventListener("mouseenter", () => {
        overCanvas = true;
      });
      scene.canvas.addEventListener("mouseleave", () => {
        overCanvas = false;
        atRest = false;
        clearTimeout(restTimer);
        clearCard();
      });

      scene.canvas.addEventListener(
        "mousemove",
        (e) => {
          const ev = e as MouseEvent;
          lx = ev.offsetX;
          ly = ev.offsetY;
          overCanvas = true;

          if (showing) {
            const dx = lx - pickedX;
            const dy = ly - pickedY;
            if (dx * dx + dy * dy > MOVE_TOLERANCE_PX * MOVE_TOLERANCE_PX) {
              // Walked off it. Down at once — no pick, no wait.
              clearCard();
            } else {
              // Still on it, just jittering: follow the cursor without a pick.
              cb(showing, lx, ly);
            }
          }
          // Still moving, but it has been long enough: pick anyway.
          if (!isNavigating() && performance.now() - lastPickAt >= MAX_WAIT_MS) {
            clearTimeout(restTimer);
            atRest = false;
            pickNow();
            waitForRest();
            return;
          }
          waitForRest();
        },
        { passive: true },
      );

      /**
       * RE-PICK WHEN THE WORLD MOVES UNDER A STATIONARY CURSOR.
       *
       * mousemove does not fire when the camera moves and the mouse does not,
       * so after a rotate — or during the idle spin, which never stops — the
       * card went on describing whatever had been under the pointer before the
       * globe turned, and only cleared when the mouse was jiggled.
       *
       * Only while the cursor is AT REST, and slower when no card is up: a card
       * that is already wrong needs correcting promptly, but when nothing is
       * showing there is nothing stale to fix and a mark rotating into view can
       * wait. Without that split this listener picked on its timer forever,
       * whether or not the viewer was hovering anything at all.
       */
      let lastPickEye = Cartesian3.clone(scene.camera.positionWC, new Cartesian3());
      let lastPickHeight = cameraAltitude();
      scene.preRender.addEventListener(() => {
        if (!overCanvas || !atRest || isNavigating()) return;
        const due = showing ? FOLLOW_MS : IDLE_FOLLOW_MS;
        if (performance.now() - lastPickAt < due) return;
        if (Cartesian3.equals(scene.camera.positionWC, lastPickEye) && cameraAltitude() === lastPickHeight) return;
        Cartesian3.clone(scene.camera.positionWC, lastPickEye);
        lastPickHeight = cameraAltitude();
        pickNow();
      });
    },
  };
}
