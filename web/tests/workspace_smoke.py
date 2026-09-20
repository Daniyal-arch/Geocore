"""Browser smoke checks against a running GeoCore frontend and Go API.

Run: python tests/workspace_smoke.py
Requires Python Playwright and its Chromium browser. Screenshots are written to
web/artifacts/ui. API data is live; the offline check intercepts requests in an
isolated browser context. Nothing is persisted to a user's browser profile.
"""
from pathlib import Path
import json
import os
import sys
from playwright.sync_api import sync_playwright, expect

BASE = os.environ.get("GEOCORE_PREVIEW_URL", "http://127.0.0.1:5173")
OUTPUT = Path(__file__).resolve().parents[1] / "artifacts" / "ui"
OUTPUT.mkdir(parents=True, exist_ok=True)


def nav(page, name):
    if page.locator("#nav-toggle").get_attribute("aria-expanded") != "true":
        page.locator("#nav-toggle").click()
    page.locator(f'.primary-nav [data-page="{name}"]').click(no_wait_after=True)
    expect(page.locator("body")).to_have_attribute("data-page", name)


def check_mobile(page):
    nav(page, "explore")
    page.set_viewport_size({"width": 390, "height": 844})
    expect(page.locator("#panel")).to_be_hidden()
    expect(page.locator("#desk")).to_be_hidden()
    box = page.locator("#globe-root").bounding_box()
    assert box["height"] >= 790 and abs(box["width"] - 390) <= 1, box
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1")
    page.screenshot(path=str(OUTPUT / "map-mobile.png"))
    page.locator("#nav-toggle").click()
    expect(page.locator("#nav-toggle")).to_have_attribute("aria-expanded", "true")
    assert page.locator("#app-sidebar").bounding_box()["height"] < 400
    page.screenshot(path=str(OUTPUT / "navigation-mobile.png"))
    page.locator('.primary-nav [data-page="saved"]').click(no_wait_after=True)
    expect(page.locator("#page-title")).to_have_text("Saved views")
    nav(page, "explore")
    page.locator("#deskbtn").click()
    expect(page.locator("#desk")).to_be_visible()
    page.screenshot(path=str(OUTPUT / "feeds-mobile.png"))
    page.locator("#layer-toggle").click()
    expect(page.locator("#panel")).to_be_visible()
    expect(page.locator("#desk")).to_be_hidden()
    page.keyboard.press("Escape")
    expect(page.locator("#panel")).to_be_hidden()
    print("PASS: mobile canvas, compact menu, feeds, layers and keyboard dismissal", flush=True)


def check_offline(browser, errors):
    offline = browser.new_context(viewport={"width": 1440, "height": 960})
    offline.route("**/api/**", lambda route: route.fulfill(status=503, content_type="application/json", body='{"error":"offline test"}'))
    offline_page = offline.new_page()
    offline_page.on("pageerror", lambda error: errors.append(str(error)))
    offline_page.goto(BASE, wait_until="domcontentloaded")
    expect(offline_page.locator("#connection-banner")).to_be_visible(timeout=30000)
    expect(offline_page.locator("#retry-connection")).to_be_enabled()
    offline_page.locator("#retry-connection").click()
    expect(offline_page.locator("#retry-connection")).to_be_enabled()
    offline_page.screenshot(path=str(OUTPUT / "offline-desktop.png"))
    offline.close()
    assert not errors, json.dumps(errors, indent=2)
    print("PASS: offline feedback and retry; no uncaught browser errors", flush=True)


with sync_playwright() as p:
    executable = os.environ.get("GEOCORE_CHROMIUM_PATH")
    if not executable and os.name == "nt" and not Path(p.chromium.executable_path).exists():
        installed = sorted((Path(os.environ["LOCALAPPDATA"]) / "ms-playwright").glob("chromium-*/chrome-win/chrome.exe"))
        if installed:
            executable = str(installed[-1])
    args = ["--enable-unsafe-swiftshader"]
    if os.environ.get("GEOCORE_SOFTWARE_RENDERER"):
        args.append("--use-angle=swiftshader")
    browser = p.chromium.launch(executable_path=executable, headless=True, args=args)
    context = browser.new_context(viewport={"width": 1440, "height": 960}, device_scale_factor=1)
    page = context.new_page()
    errors = []
    page.on("pageerror", lambda error: (errors.append(str(error)), print("BROWSER ERROR:", str(error), flush=True)))
    def console_message(message):
        if message.type == "error":
            print("CONSOLE:", message.text[:400], flush=True)
            if "DeveloperError" in message.text or "[render]" in message.text:
                errors.append(message.text)
    page.on("console", console_message)
    print("Browser started; opening live workspace", flush=True)
    mobile_only = "--mobile-only" in sys.argv
    page.goto(BASE + ("?page=explore#l=" if mobile_only else "?page=explore#l=usgs_quakes,adsb_military"), wait_until="domcontentloaded", timeout=60000)
    expect(page.locator("body")).to_have_attribute("data-page", "explore", timeout=30000)
    expect(page.locator("body")).to_have_attribute("data-connection", "connected", timeout=60000)
    expect(page.locator("#panel")).to_be_hidden()
    expect(page.locator("#desk")).to_be_visible()
    expect(page.locator("#app-sidebar")).to_be_hidden()
    expect(page.locator("#inspector")).to_be_hidden()
    if mobile_only:
        check_mobile(page)
        check_offline(browser, errors)
        context.close()
        browser.close()
        print(f"Screenshots: {OUTPUT}", flush=True)
        sys.exit(0)
    page.screenshot(path=str(OUTPUT / "map-initial.png"))
    print("Connected:", page.locator("#status").inner_text(), flush=True)
    try:
        page.wait_for_function("document.querySelectorAll('#legend .legend-row').length > 0", timeout=60000)
    except Exception:
        print("Status:", page.locator("#status").inner_text(), "Stats:", page.locator("#stats").inner_text(), flush=True)
        page.screenshot(path=str(OUTPUT / "map-failed.png"))
        raise
    page.wait_for_function("/^[1-9]/.test(document.querySelector('#stats').textContent)", timeout=60000)
    box = page.locator("#globe-root").bounding_box()
    desk_box = page.locator("#desk").bounding_box()
    assert box["height"] >= 900 and box["x"] == 0, box
    assert abs(box["width"] - (desk_box["x"] - 14)) <= 1, box
    expect(page.locator("#deskbody .grow").first).to_be_visible(timeout=30000)
    page.screenshot(path=str(OUTPUT / "map-desktop.png"))
    page.locator("#nav-toggle").click()
    expect(page.locator("#app-sidebar")).to_be_visible()
    assert page.locator("#app-sidebar").bounding_box()["height"] < 400
    assert page.locator('.primary-nav button').evaluate_all('(buttons) => buttons.map(b => b.dataset.page)') == ['explore', 'saved']
    page.screenshot(path=str(OUTPUT / "menu-desktop.png"))
    page.keyboard.press("Escape")
    expect(page.locator("#app-sidebar")).to_be_hidden()
    expect(page.locator("#desk")).to_be_visible()
    page.locator('[data-feed="markets"]').click()
    expect(page.locator('[data-feed="markets"]')).to_have_attribute("aria-pressed", "true")
    expect(page.locator('#deskbody .gval').first).to_be_visible()
    page.locator('[data-feed="headlines"]').click()
    page.locator('#desk-close').click()
    expect(page.locator('#deskbtn')).to_be_visible()
    page.locator('#deskbtn').click()
    expect(page.locator('#desk')).to_be_visible()
    print("PASS: fitted live map, right feeds, tabs, collapse/reopen and single compact menu", flush=True)

    page.locator("#layer-toggle").click()
    expect(page.locator("#panel")).to_be_visible()
    expect(page.locator("#desk")).to_be_visible()
    page.locator("#layer-search").fill("earthquake")
    assert page.locator("#legend .legend-row").count() > 0
    page.locator("#layer-search").fill("no such layer 98345")
    expect(page.locator("#legend")).to_contain_text("No layers match")
    page.locator("#layer-search").fill("")
    page.screenshot(path=str(OUTPUT / "layers-desktop.png"))
    page.locator("#layers-clear").click()
    expect(page.locator("#active-layer-count")).to_have_text("0")
    page.keyboard.press("Escape")
    expect(page.locator("#panel")).to_be_hidden()
    print("PASS: layer search and clear alongside the feeds", flush=True)

    page.locator("#save-view").click()
    expect(page.locator("#save-dialog")).to_be_visible()
    page.locator("#view-name").fill("Smoke test — empty map")
    page.locator("#view-note").fill("A deliberate empty selection must stay empty when reopened.")
    page.locator('#save-view-form button[type="submit"]').click()
    expect(page.locator("#save-dialog")).to_be_hidden()
    nav(page, "saved")
    expect(page.locator(".saved-card")).to_have_count(1)
    page.locator("[data-delete-view]").click()
    expect(page.locator(".saved-card")).to_have_count(0)
    page.locator("#toast button").click()
    expect(page.locator(".saved-card")).to_have_count(1)
    page.locator("[data-open-view]").first.click()
    expect(page.locator("#active-layer-count")).to_have_text("0")
    page.reload(wait_until="domcontentloaded")
    expect(page.locator("body")).to_have_attribute("data-connection", "connected", timeout=60000)
    expect(page.locator("#active-layer-count")).to_have_text("0")
    print("PASS: save, delete, undo, reopen and empty-layer reload", flush=True)

    page.keyboard.press("Control+k")
    expect(page.locator("#search")).to_be_focused()
    page.keyboard.press("Escape")
    print("PASS: intelligence and keyboard search", flush=True)
    check_mobile(page)
    check_offline(browser, errors)
    context.close()
    browser.close()
    print(f"Screenshots: {OUTPUT}", flush=True)
