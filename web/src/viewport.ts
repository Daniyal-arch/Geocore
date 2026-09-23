import type { Scene } from './scene';

/** Give Cesium the space between open panels, keeping its camera centered there. */
export function observeMapViewport(scene: Scene) {
  const surface = document.getElementById('map-workspace')!;
  const leftPanel = document.getElementById('panel')!;
  const feeds = document.getElementById('desk')!;
  const inspector = document.getElementById('inspector')!;
  let frame = 0;
  let previous = '';
  const visible = (element: HTMLElement) => !element.hidden && element.getClientRects().length > 0;

  function update() {
    frame = 0;
    if (!surface.clientWidth || !surface.clientHeight) return;
    let left = 0;
    let right = 0;
    if (document.body.dataset.page === 'explore' && window.innerWidth > 760) {
      if (visible(leftPanel)) left = leftPanel.offsetLeft + leftPanel.offsetWidth + 14;
      const rightPanel = visible(inspector) ? inspector : visible(feeds) ? feeds : null;
      if (rightPanel) right = surface.clientWidth - rightPanel.offsetLeft + 14;
      // Small screens use overlay panels; never squeeze the map into a sliver.
      if (surface.clientWidth - left - right < 280) { left = 0; right = 0; }
    }
    const signature = `${surface.clientWidth}:${surface.clientHeight}:${left}:${right}`;
    if (signature === previous) return;
    previous = signature;
    surface.style.setProperty('--map-left', `${left}px`);
    surface.style.setProperty('--map-right', `${right}px`);
    // resizeView() re-fits the WHOLE PLANET into view when the camera is
    // at a global-ish height -- correct for a genuine panel like Layers
    // or Feeds, wrong for the arc card: it is a small overlay (120-200px,
    // see workspace.css), not a panel the globe needs to make room for,
    // and refitting for it read as an unrequested zoom-out on the very
    // first arc click of a profile (its own focus() leaves the camera
    // just above GLOBAL_VIEW_HEIGHT). #arc-card deliberately never
    // resizes #inspector or enters this calculation at all -- see its
    // CSS comment.
    scene.resizeView();
  }
  function schedule() {
    if (!frame) frame = requestAnimationFrame(update);
  }
  const resize = new ResizeObserver(schedule);
  resize.observe(surface);
  for (const panel of [leftPanel, feeds, inspector]) resize.observe(panel);
  const panels = new MutationObserver(schedule);
  for (const panel of [leftPanel, feeds, inspector]) panels.observe(panel, { attributes: true, attributeFilter: ['hidden'] });
  panels.observe(document.body, { attributes: true, attributeFilter: ['data-page'] });
  window.addEventListener('resize', schedule);
  schedule();
  return { schedule };
}
