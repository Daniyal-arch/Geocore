import type { Scene } from './scene';

/** Give Cesium the space between open panels, keeping its camera centered there. */
export function observeMapViewport(scene: Scene) {
  const surface = document.getElementById('map-workspace')!;
  const leftPanel = document.getElementById('panel')!;
  const feeds = document.getElementById('desk')!;
  const inspector = document.getElementById('inspector')!;
  const arcCard = document.getElementById('arc-card')!;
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
      // The LEFTMOST edge of whatever is docked on the right, arc card
      // included: the globe's own margin must clear both cards together,
      // not just #inspector. Reading #inspector alone here is also what
      // caused a resize (and its one-frame flash) on every arc click --
      // #inspector's WIDTH shrinks while the arc card is open (CSS sibling
      // selector, workspace.css), and that width change alone used to
      // change this calculation even though the true left boundary (the
      // arc card's edge) had not moved.
      const rightPanel = visible(arcCard) ? arcCard : visible(inspector) ? inspector : visible(feeds) ? feeds : null;
      if (rightPanel) right = surface.clientWidth - rightPanel.offsetLeft + 14;
      // Small screens use overlay panels; never squeeze the map into a sliver.
      if (surface.clientWidth - left - right < 280) { left = 0; right = 0; }
    }
    const signature = `${surface.clientWidth}:${surface.clientHeight}:${left}:${right}`;
    if (signature === previous) return;
    previous = signature;
    surface.style.setProperty('--map-left', `${left}px`);
    surface.style.setProperty('--map-right', `${right}px`);
    scene.resizeView();
  }
  function schedule() {
    if (!frame) frame = requestAnimationFrame(update);
  }
  const resize = new ResizeObserver(schedule);
  resize.observe(surface);
  for (const panel of [leftPanel, feeds, inspector, arcCard]) resize.observe(panel);
  const panels = new MutationObserver(schedule);
  for (const panel of [leftPanel, feeds, inspector, arcCard]) panels.observe(panel, { attributes: true, attributeFilter: ['hidden'] });
  panels.observe(document.body, { attributes: true, attributeFilter: ['data-page'] });
  window.addEventListener('resize', schedule);
  schedule();
  return { schedule };
}
