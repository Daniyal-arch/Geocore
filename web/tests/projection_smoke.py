"""Check responsive Cesium viewport and 2D/3D persistence with known global data.

Run against Vite: python tests/projection_smoke.py
The isolated browser uses three fixture points across both hemispheres.
"""
import json
import os
import sys
import subprocess
import time
from urllib.request import urlopen
from pathlib import Path
from urllib.parse import urlparse
from playwright.sync_api import sync_playwright, expect

BASE = os.environ.get("GEOCORE_PREVIEW_URL", "http://127.0.0.1:5173")
OUTPUT = Path(__file__).resolve().parents[1] / "artifacts" / "ui"
OUTPUT.mkdir(parents=True, exist_ok=True)
if "--start-preview" in sys.argv:
    try:
        urlopen(BASE, timeout=2).close()
    except OSError:
        log = (OUTPUT.parent / "projection-vite.log").open("w")
        subprocess.Popen(["node", "node_modules/vite/bin/vite.js", "--host", "127.0.0.1"],
                         cwd=OUTPUT.parents[1], stdout=log, stderr=log,
                         creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0)
        for _ in range(60):
            try:
                urlopen(BASE, timeout=1).close()
                break
            except OSError:
                time.sleep(0.5)
STAMP = "2026-09-19T06:00:00Z"
POINTS = [dict(id=str(i), lat=lat, lon=lon, label=label, time=STAMP,
               props={"magnitude": 7}) for i, (lat, lon, label) in enumerate([
    (35, 140, "Japan fixture"), (34, -118, "California fixture"),
    (-33, 18, "South Africa fixture")])]


def api(route):
    path = urlparse(route.request.url).path
    if path == "/api/feeds":
        data = {"feeds": [{"source": "usgs_quakes", "count": 3, "updated_at": STAMP}], "total": 3}
    elif path == "/api/feeds/usgs_quakes":
        data = {"source": "usgs_quakes", "count": 3, "updated_at": STAMP, "points": POINTS}
    else:
        data = {"overlays": [], "elements": [], "points": [], "routes": [], "trails": [], "total": 0}
    route.fulfill(status=200, content_type="application/json", body=json.dumps(data))


def camera(page):
    return page.evaluate("new URLSearchParams(location.hash.slice(1)).get('v').split(',').map(Number)")


def fitted(page, left=False, right=True):
    page.wait_for_function("""({left, right}) => {
      const map = document.querySelector('#globe-root').getBoundingClientRect();
      const panel = document.querySelector('#panel').getBoundingClientRect();
      const desk = document.querySelector('#desk').getBoundingClientRect();
      return Math.abs(map.left - (left ? panel.right + 14 : 0)) < 1 &&
        Math.abs(map.right - (right ? desk.left - 14 : innerWidth)) < 1;
    }""", arg={"left": left, "right": right})
    return page.locator("#globe-root").bounding_box()


def check_flat_markers(page):
    # Picking checks the pixels Cesium actually draws, beyond the HUD count.
    page.wait_for_function("""() => {
      const s = window.__mapTest.viewer.scene; let picked = 0;
      for(let i=0;i<s.primitives.length;i++) {
        const collection=s.primitives.get(i); if(!collection.get) continue;
        for(let j=0;j<collection.length;j++) {
          const b=collection.get(j); if(!b.id?.point) continue;
          const xy=b.computeScreenSpacePosition(s);
          if(s.pick(xy)?.id?.point?.id === b.id.point.id) picked++;
        }
      }
      return picked === 3;
    }""", timeout=30000, polling=500)


with sync_playwright() as p:
    executable = os.environ.get("GEOCORE_CHROMIUM_PATH")
    if not executable and os.name == "nt" and not Path(p.chromium.executable_path).exists():
        installed = sorted((Path(os.environ["LOCALAPPDATA"]) / "ms-playwright").glob("chromium-*/chrome-win/chrome.exe"))
        if installed:
            executable = str(installed[-1])
    browser = p.chromium.launch(executable_path=executable, headless=True, args=["--enable-unsafe-swiftshader"])
    context = browser.new_context(viewport={"width": 1440, "height": 960}, device_scale_factor=1)
    context.route("**/api/**", api)
    # Test-only access for camera diagnostics and picking rendered markers.
    def instrument_main(route):
        response = route.fetch()
        route.fulfill(response=response, body=response.text() + "\nwindow.__mapTest = scene; scene.viewer.targetFrameRate = 12;")
    context.route("**/src/main.ts*", instrument_main)
    page = context.new_page()
    errors = []
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.on("console", lambda message: errors.append(message.text) if message.type == "error" and
            any(term in message.text for term in ["DeveloperError", "[render]", "Rendering has stopped"]) else None)
    if "--diagnose" in sys.argv:
        page.goto(BASE + "?page=explore#v=0,0,41076892,0,-90&l=usgs_quakes&m=2d", wait_until="domcontentloaded")
        expect(page.locator("body")).to_have_attribute("data-connection", "connected", timeout=60000)
        page.wait_for_timeout(2500)
        print(page.evaluate("""() => {
          const s = window.__mapTest; const c = s.viewer.camera; const v=s.viewer.scene;
          const marks=[];
          for(let i=0;i<v.primitives.length;i++) {
            const collection=v.primitives.get(i);
            if(!collection.get) continue;
            for(let j=0;j<collection.length;j++) {
              const b=collection.get(j); if(!b.id?.point) continue;
              const xy=b.computeScreenSpacePosition(v);
              marks.push({id:b.id.point.id, show:b.show, xy, picked:v.pick(xy)?.id?.point?.id});
            }
          }
          return {camera:s.cameraView(),mode:s.mapMode(),bounds:s.viewBounds(),
            built:s.builtCount(),shown:s.visibleCount(),frustum:c.frustum,marks};
        }"""), "ERRORS:", errors, flush=True)
        page.screenshot(path=str(OUTPUT / "projection-diagnose.png"))
        context.close()
        browser.close()
        sys.exit(0)
    page.goto(BASE + "?page=explore#v=40,20,29000000,0,-90&l=usgs_quakes", wait_until="domcontentloaded")
    expect(page.locator("body")).to_have_attribute("data-connection", "connected", timeout=60000)
    page.wait_for_function("document.querySelector('#stats').textContent.includes('3')")
    initial = fitted(page)
    page.wait_for_function("Number(new URLSearchParams(location.hash.slice(1)).get('v').split(',')[2]) < 29000000")
    page.screenshot(path=str(OUTPUT / "projection-globe-feeds.png"))
    page.locator("#layer-toggle").click()
    narrow = fitted(page, left=True)
    assert narrow["width"] < initial["width"] - 300, (initial, narrow)
    page.screenshot(path=str(OUTPUT / "projection-globe-both-panels.png"))
    page.locator("#layer-toggle").click()
    assert fitted(page)["width"] == initial["width"]
    page.locator("#desk-close").click()
    assert fitted(page, right=False)["width"] == 1440
    page.locator("#deskbtn").click()
    fitted(page)
    print("PASS: globe reclaims closed panels and fits between open panels", flush=True)

    page.locator("#mode-2d").click()
    expect(page.locator("body")).to_have_attribute("data-map-mode", "2d")
    expect(page.locator("#mode-2d")).to_have_attribute("aria-pressed", "true")
    expect(page.locator("#stats")).to_contain_text("3 mapped records", timeout=30000)
    check_flat_markers(page)
    assert "m=2d" in page.url
    assert page.locator("#active-layer-count").inner_text() == "1"
    page.screenshot(path=str(OUTPUT / "projection-flat-world.png"))
    world_width = camera(page)[2]
    page.locator("#zoom-in").click()
    page.wait_for_function("Number(new URLSearchParams(location.hash.slice(1)).get('v').split(',')[2]) < 39000000")
    page.locator("#reset-map").click()
    expect(page.locator("#stats")).to_contain_text("3 mapped records")
    page.locator("#layer-toggle").click()
    fitted(page, left=True)
    expect(page.locator("#stats")).to_contain_text("3 mapped records")
    page.locator("#layer-toggle").click()
    page.reload(wait_until="domcontentloaded")
    expect(page.locator("body")).to_have_attribute("data-map-mode", "2d")
    try:
        expect(page.locator("#stats")).to_contain_text("3 mapped records", timeout=30000)
    except Exception:
        print("RELOAD DIAGNOSTICS:", page.evaluate("""() => {
          const s = window.__mapTest; const c = s.viewer.camera;
          return {camera:s.cameraView(), mode:s.mapMode(), bounds:s.viewBounds(),
            built:s.builtCount(), shown:s.visibleCount(), frustum:c.frustum,
            errors:document.querySelector('#status').textContent};
        }"""), "ERRORS:", errors, flush=True)
        page.screenshot(path=str(OUTPUT / "projection-reload-failed.png"))
        raise
    assert abs(camera(page)[2] - world_width) < 1000
    check_flat_markers(page)
    print("PASS: complete flat world, both hemispheres visible, zoom/reset and shared-link reload", flush=True)

    page.locator("#save-view").click()
    page.locator("#view-name").fill("Flat world")
    page.locator('#save-view-form button[type="submit"]').click()
    saved = page.evaluate("JSON.parse(localStorage.getItem('geocore.savedViews.v1'))")
    assert saved[0]["mode"] == "2d", saved
    page.locator("#mode-3d").click()
    expect(page.locator("body")).to_have_attribute("data-map-mode", "3d")
    assert "m=2d" not in page.url
    page.locator("#nav-toggle").click()
    page.locator('.primary-nav [data-page="saved"]').click()
    page.locator("[data-open-view]").first.click()
    expect(page.locator("body")).to_have_attribute("data-map-mode", "2d")
    expect(page.locator("#stats")).to_contain_text("3 mapped records")
    print("PASS: 2D saved view restores projection after switching to 3D", flush=True)

    page.evaluate("window.__mapTest.setCameraView({lon:140,lat:35,height:2000000,heading:0,pitch:-90})")
    expect(page.locator("#stats")).to_contain_text("1 of 3 shown")
    page.locator("#layer-toggle").click()
    fitted(page, left=True)
    regional = page.evaluate("window.__mapTest.cameraView()")
    assert abs(regional["lon"] - 140) < 0.01 and abs(regional["lat"] - 35) < 0.01, regional
    assert abs(regional["height"] - 2000000) < 1000, regional
    page.locator("#layer-toggle").click()
    page.locator("#reset-map").click()
    expect(page.locator("#stats")).to_contain_text("3 mapped records")
    print("PASS: regional 2D visibility and camera preserved across panel changes", flush=True)

    page.set_viewport_size({"width": 390, "height": 844})
    fitted(page, right=False)
    expect(page.locator("#mode-2d")).to_be_visible()
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1")
    page.locator("#mode-3d").click()
    page.screenshot(path=str(OUTPUT / "projection-mobile-globe.png"))
    page.locator("#mode-2d").click()
    expect(page.locator("#stats")).to_contain_text("3 mapped records")
    page.locator("#layer-toggle").click()
    expect(page.locator("#panel")).to_be_visible()
    mobile_box = fitted(page, right=False)
    assert abs(mobile_box["width"] - 390) <= 1, mobile_box
    page.locator("#layer-toggle").click()
    page.screenshot(path=str(OUTPUT / "projection-mobile-flat.png"))
    assert not errors, json.dumps(errors, indent=2)
    print("PASS: mobile projection controls, full canvas and overlay panels; no rendering errors", flush=True)
    context.close()
    browser.close()
