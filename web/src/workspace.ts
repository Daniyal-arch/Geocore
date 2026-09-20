import type { FeedStatus, Gauge } from './api';
import type { CameraView, MapMode } from './scene';
import { GROUPS, SYMBOLS, DEFAULT_SYMBOL, isGaugeSource, expectsNoPoints, type Group } from './symbols';
import { icon, hydrateIcons, escapeHTML as esc, ageLabel, safeURL } from './ui';

export type Page = 'overview' | 'explore' | 'intelligence' | 'saved' | 'sources';
export type Preset = 'security' | 'trade' | 'climate' | 'default';
export const PRESETS: Record<Exclude<Preset, 'default'>, { title: string; description: string; icon: string; groups: Group[] }> = {
  security: { title: 'Conflict & security', description: 'Follow conflict, regional reporting and activity in the air.', icon: 'shield', groups: ['conflict', 'news', 'air'] },
  trade: { title: 'Trade & infrastructure', description: 'Explore maritime activity and the infrastructure that connects us.', icon: 'routes', groups: ['sea', 'infrastructure', 'economy'] },
  climate: { title: 'Climate & humanitarian', description: 'Understand natural hazards, environmental signals and human impact.', icon: 'leaf', groups: ['hazards', 'humanitarian'] },
};
interface Snapshot { sources: string[]; feeds: Map<string, FeedStatus>; visible: Set<string>; gauges: Map<string, Gauge[]> }
export interface MapView { camera: CameraView; layers: string[]; overlays: string[]; exaggerate: boolean; mode?: MapMode }
interface SavedView extends MapView { id: string; name: string; note: string; savedAt: string }
interface Actions {
  capture(): MapView;
  restore(view: MapView): void;
  preset(preset: Preset): void;
  openSource(source: string): void;
  gauge(source: string): HTMLElement;
  page(page: Page): void;
  refresh(): Promise<void>;
  clearSelection(): void;
  zoom(direction: number): void;
  resetMap(): void;
  shareURL(): string;
}
const PAGE_META: Record<Page, { title: string; crumb: string; eyebrow: string; description: string }> = {
  overview: { title: 'Global overview', crumb: 'Overview', eyebrow: 'THE WORLD, IN CONTEXT', description: 'Your starting point for a connected view of the world.' },
  explore: { title: 'Map explorer', crumb: 'Map explorer', eyebrow: 'SEE THE CONNECTIONS', description: 'Follow a place, combine perspectives and explore the evidence.' },
  intelligence: { title: 'Intelligence feed', crumb: 'Intelligence feed', eyebrow: 'SIGNALS INTO PERSPECTIVE', description: 'Original reporting and indicators, together in your research workspace.' },
  saved: { title: 'Saved views', crumb: 'Saved views', eyebrow: 'YOUR RESEARCH, WITH CONTEXT', description: 'Return to the places and perspectives that matter to you.' },
  sources: { title: 'Data sources', crumb: 'Data sources', eyebrow: 'FOLLOW THE EVIDENCE', description: 'Discover the catalog, inspect availability and choose what to explore.' },
};
const STORAGE_KEY = 'geocore.savedViews.v1';
const el = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id)! as T;
const label = (source: string) => SYMBOLS[source]?.label ?? source.replace(/_/g, ' ');
const domain = (source: string) => (SYMBOLS[source] ?? DEFAULT_SYMBOL).group;
const domainLabel = (source: string) => GROUPS.find(g => g.id === domain(source))?.label ?? 'Other';
const compact = (value: number) => Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 1 }).format(value);

function availability(feed: FeedStatus): { key: 'available' | 'attention' | 'waiting'; label: string } {
  if (feed.error) return { key: 'attention', label: feed.count > 0 ? 'Last known data' : 'Unavailable' };
  const updated = Date.parse(feed.updated_at);
  if (!Number.isFinite(updated) || updated <= 0) return { key: 'waiting', label: 'Awaiting sync' };
  if (Date.now() - updated > Math.max(120_000, (feed.interval_seconds ?? 900) * 3000)) return { key: 'attention', label: 'Delayed update' };
  if (feed.count === 0 && !expectsNoPoints(feed.source)) return { key: 'waiting', label: 'No observations' };
  return { key: 'available', label: 'Available' };
}
function cadence(seconds?: number): string {
  if (!seconds) return 'Source dependent';
  if (seconds < 60) return `Every ${seconds}s`;
  if (seconds < 3600) return `Every ${Math.round(seconds / 60)} min`;
  if (seconds < 86400) return `Every ${Math.round(seconds / 3600)} hr`;
  return `Every ${Math.round(seconds / 86400)} day${seconds >= 172800 ? 's' : ''}`;
}
function readSaved(): SavedView[] {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem(STORAGE_KEY) ?? '[]');
    if (!Array.isArray(parsed)) return [];
    return parsed.filter((v): v is SavedView => v && typeof v.id === 'string' && typeof v.name === 'string' && typeof v.note === 'string' && typeof v.savedAt === 'string' && Array.isArray(v.layers) && v.layers.every((s: unknown) => typeof s === 'string') && Array.isArray(v.overlays) && v.overlays.every((s: unknown) => typeof s === 'string') && v.camera && ['lat', 'lon', 'height', 'heading', 'pitch'].every(k => Number.isFinite(v.camera[k])) && v.camera.height > 0 && Math.abs(v.camera.lat) <= 90 && typeof v.exaggerate === 'boolean').slice(0, 100);
  } catch { return []; }
}
function emptyState(glyph: string, title: string, description: string, action = ''): string {
  return `<div class="empty-state"><span class="empty-icon">${icon(glyph)}</span><h3>${esc(title)}</h3><p>${esc(description)}</p>${action}</div>`;
}

export function createWorkspace(actions: Actions) {
  hydrateIcons();
  let snapshot: Snapshot = { sources: [], feeds: new Map(), visible: new Set(), gauges: new Map() };
  let page: Page = 'explore';
  let saved = readSaved();
  let intelTab = 'headlines';
  let frame = 0;
  let toastTimer = 0;
  let layersOpen = false;
  let lastFocus: HTMLElement | null = null;
  let connected: boolean | null = null;
  let retrying = false;

  const readPage = (): Page => {
    const candidate = new URLSearchParams(location.search).get('page');
    return candidate && Object.hasOwn(PAGE_META, candidate) ? candidate as Page : 'explore';
  };
  function notify(message: string, undo?: () => void) {
    clearTimeout(toastTimer);
    const box = el('toast');
    box.innerHTML = `${icon('check')}<span>${esc(message)}</span>${undo ? '<button type="button" class="text-button">Undo</button>' : ''}`;
    if (undo) box.querySelector('button')!.onclick = () => { undo(); box.hidden = true; };
    box.hidden = false;
    toastTimer = window.setTimeout(() => { box.hidden = true; }, undo ? 8000 : 4200);
  }
  function persist(next: SavedView[]): boolean {
    try { localStorage.setItem(STORAGE_KEY, JSON.stringify(next)); saved = next; return true; }
    catch { notify('Browser storage is unavailable. Your view could not be saved.'); return false; }
  }
  function setNav(open: boolean) {
    document.body.classList.toggle('nav-open', open);
    el('app-sidebar').hidden = !open;
    el('nav-backdrop').hidden = !open;
    el('nav-toggle').setAttribute('aria-expanded', String(open));
    el('nav-toggle').setAttribute('aria-label', open ? 'Close navigation' : 'Open navigation');
    if (open) document.querySelector<HTMLButtonElement>('.primary-nav [aria-current="page"]')?.focus();
  }
  function setLayers(open: boolean) {
    if (open) {
      actions.clearSelection();
      if (window.innerWidth < 1100 && !el('desk').hidden) el('deskbtn').click();
    }
    layersOpen = open;
    el('panel').hidden = !open;
    el('layer-toggle').setAttribute('aria-expanded', String(open));
  }
  function navigate(next: Page, push = true) {
    const changed = page !== next;
    page = next;
    document.body.dataset.page = next;
    for (const name of Object.keys(PAGE_META)) el(`page-${name}`).hidden = name !== next;
    const meta = PAGE_META[next];
    el('breadcrumb-page').textContent = meta.crumb;
    el('page-title').textContent = meta.title;
    el('page-eyebrow').textContent = meta.eyebrow;
    el('page-description').textContent = meta.description;
    document.title = `${meta.crumb} · GeoCore`;
    document.querySelectorAll<HTMLButtonElement>('.primary-nav [data-page]').forEach(button => {
      if (button.dataset.page === next) button.setAttribute('aria-current', 'page'); else button.removeAttribute('aria-current');
    });
    const map = el('map-workspace');
    const slot = el(next === 'overview' ? 'overview-map-slot' : 'explore-map-slot');
    if (map.parentElement !== slot) slot.appendChild(map);
    const action = el<HTMLButtonElement>('page-action');
    action.innerHTML = next === 'explore' ? `${icon('bookmark-plus')}Save this view` : next === 'saved' ? `${icon('plus')}Create a view` : `${icon('globe')}Explore the map${icon('arrow-right')}`;
    el('today-date').hidden = next !== 'overview';
    setNav(false);
    el('tooltip').style.display = 'none';
    if (next !== 'explore') actions.clearSelection();
    if (changed && next === 'explore') setLayers(false);
    if (push && changed) {
      const url = new URL(location.href); url.searchParams.set('page', next);
      history.pushState({ page: next }, '', url);
    }
    if (changed) el('main-content').scrollTop = 0;
    renderPage();
    requestAnimationFrame(() => actions.page(next));
  }
  function selectPreset(id: Preset) {
    actions.preset(id);
    el<HTMLSelectElement>('map-preset').value = id;
    el('map-title').textContent = id === 'default' ? 'Global situation' : PRESETS[id].title;
    navigate('explore');
  }
  function showSave() {
    lastFocus = document.activeElement as HTMLElement;
    el<HTMLInputElement>('view-name').value = '';
    el<HTMLTextAreaElement>('view-note').value = '';
    el<HTMLDialogElement>('save-dialog').showModal();
    el('view-name').focus();
  }
  function allHeadlines(): Gauge[] {
    return [...snapshot.gauges.values()].flatMap(list => list.filter(g => g.unit === 'headline')).sort((a, b) => (Date.parse(b.time) || 0) - (Date.parse(a.time) || 0));
  }
  function headlineCard(g: Gauge, index: number, detailed = false): string {
    const url = safeURL(g.link);
    const content = `<span class="news-index">${String(index + 1).padStart(2, '0')}</span><div class="news-content"><div class="news-meta"><span>${esc(g.note || 'Reporting')}</span><time datetime="${esc(g.time)}">${esc(ageLabel(g.time))}</time></div><h3>${esc(g.label)}</h3>${detailed && url ? `<span class="news-domain">${esc(new URL(url).hostname.replace(/^www\./, ''))} ${icon('arrow-up-right')}</span>` : ''}</div>${detailed ? '' : icon('arrow-up-right')}`;
    return url ? `<a class="news-item${detailed ? ' detailed' : ''}" href="${esc(url)}" target="_blank" rel="noopener noreferrer">${content}</a>` : `<article class="news-item${detailed ? ' detailed' : ''}">${content}</article>`;
  }
  function overview() {
    const feeds = [...snapshot.feeds.values()];
    const total = feeds.length;
    const available = feeds.filter(f => availability(f).key === 'available').length;
    const records = feeds.reduce((n, f) => n + f.count, 0);
    const on = snapshot.sources.filter(s => snapshot.visible.has(s) && !isGaugeSource(s)).length;
    const cards = [
      ['database', 'Sources available', total ? String(available) : '—', total ? `of ${total} registered sources` : 'Waiting for the first sync', 'mint'],
      ['pin', 'Mapped records', total ? compact(records) : '—', 'Across the source catalog', 'blue'],
      ['layers', 'Active map layers', total ? String(on) : '—', 'Your current map selection', 'amber'],
      ['bookmark', 'Saved views', String(saved.length), 'Research you can return to', 'violet'],
    ];
    el('overview-metrics').innerHTML = cards.map(([glyph, title, value, note, color]) => `<div class="metric-card"><div class="metric-top"><span>${title}</span><span class="metric-icon ${color}">${icon(glyph)}</span></div><strong>${value}</strong><small>${note}</small></div>`).join('');
    const news = allHeadlines().slice(0, 4);
    el('overview-headlines').innerHTML = news.length ? news.map((g, i) => headlineCard(g, i)).join('') : emptyState('document', 'Reporting will appear here', connected === false ? 'Reconnect to your data sources to see the latest headlines.' : 'Headlines appear as your reporting sources finish updating.');
    el('focus-cards').innerHTML = Object.entries(PRESETS).map(([id, p]) => {
      const count = snapshot.sources.filter(s => p.groups.includes(domain(s))).length;
      return `<button type="button" class="focus-card ${id}" data-preset="${id}"><span class="focus-card-icon">${icon(p.icon)}</span><h3>${p.title}</h3><p>${p.description}</p><div><span>${total ? `${count} connected sources` : 'Explore this perspective'}</span>${icon('arrow-right')}</div></button>`;
    }).join('');
    const attention = feeds.filter(f => availability(f).key === 'attention').length;
    const waiting = total - available - attention;
    el('source-summary').innerHTML = total ? `<div class="availability-total"><strong>${available}<span> / ${total}</span></strong><span>sources available</span></div><div class="availability-bar" aria-label="${available} available, ${attention} need attention, ${waiting} awaiting data"><i class="available" style="width:${available / total * 100}%"></i><i class="attention" style="width:${attention / total * 100}%"></i><i class="waiting" style="width:${waiting / total * 100}%"></i></div><div class="availability-key"><span><i class="available"></i>${available} available</span><span><i class="attention"></i>${attention} need attention</span><span><i class="waiting"></i>${waiting} awaiting data</span></div><p class="source-explanation">Availability reflects source syncs. Observation periods and coverage vary.</p>` : emptyState('database', 'Your source catalog is connecting', 'Availability will update when your first source list arrives.');
    el('recent-views').innerHTML = saved.length ? saved.slice(0, 3).map(v => `<button type="button" class="recent-view" data-open-view="${esc(v.id)}"><span class="recent-icon">${icon('bookmark')}</span><span><strong>${esc(v.name)}</strong><small>${v.layers.length} layers · ${esc(ageLabel(v.savedAt))}</small></span>${icon('arrow-up-right')}</button>`).join('') : `<div class="saved-empty-small"><span>${icon('bookmark')}</span><div><h3>Make the workspace yours</h3><p>Find a place, choose your layers, then save the view for later.</p><button class="text-button" type="button" data-page="explore">Create your first view ${icon('arrow-right')}</button></div></div>`;
  }
  function intelligence() {
    const needle = el<HTMLInputElement>('intel-search').value.trim().toLowerCase();
    const container = el('intelligence-content');
    document.querySelectorAll<HTMLButtonElement>('[data-intel-tab]').forEach(b => { const active = b.dataset.intelTab === intelTab; b.classList.toggle('active', active); b.setAttribute('aria-pressed', String(active)); });
    if (intelTab === 'headlines') {
      const news = allHeadlines().filter(g => `${g.label} ${g.note ?? ''}`.toLowerCase().includes(needle));
      el('intel-count').textContent = `${news.length} ${news.length === 1 ? 'headline' : 'headlines'}`;
      container.className = 'intelligence-list surface';
      container.innerHTML = news.length ? news.map((g, i) => headlineCard(g, i, true)).join('') : emptyState('document', needle ? 'No matching headlines' : 'No reporting loaded yet', needle ? 'Try a country, subject or a different publisher.' : 'Headlines will appear when reporting sources return data.');
    } else {
      const sources = snapshot.sources.filter(s => isGaugeSource(s) && s !== 'headlines' && (label(s).toLowerCase().includes(needle) || (snapshot.gauges.get(s) ?? []).some(g => g.label.toLowerCase().includes(needle))));
      el('intel-count').textContent = `${sources.length} indicator sources`;
      container.className = 'indicator-grid';
      container.replaceChildren();
      for (const source of sources) {
        const card = document.createElement('section'); card.className = 'surface indicator-card'; card.dataset.source = source;
        card.innerHTML = `<div class="section-heading"><div><span class="eyebrow">${esc(domainLabel(source))}</span><h2>${esc(label(source))}</h2></div><span class="indicator-glyph">${icon('activity')}</span></div>`;
        card.appendChild(actions.gauge(source)); container.appendChild(card);
      }
      if (!sources.length) container.innerHTML = emptyState('activity', 'No matching indicators', 'Try another search, or check Data sources for availability.');
    }
  }
  function savedViews() {
    el('saved-content').className = saved.length ? 'saved-grid' : 'surface';
    el('saved-content').innerHTML = saved.length ? saved.map(v => `<article class="surface saved-card"><div class="saved-preview"><span class="saved-globe">${icon('globe')}</span><span class="saved-coordinates">${v.camera.lat.toFixed(1)}° · ${v.camera.lon.toFixed(1)}°</span><span class="saved-layer-badge">${v.layers.length} layers</span></div><div class="saved-card-body"><h2>${esc(v.name)}</h2><p>${esc(v.note || 'A saved perspective on your intelligence map.')}</p><div class="saved-card-meta"><span>${esc(ageLabel(v.savedAt))}</span><button type="button" class="icon-button" data-delete-view="${esc(v.id)}" aria-label="Delete ${esc(v.name)}">${icon('trash')}</button></div><button type="button" class="button button-subtle saved-open" data-open-view="${esc(v.id)}">Open view${icon('arrow-up-right')}</button></div></article>`).join('') : emptyState('bookmark', 'Your next investigation starts with a view', 'Explore an area, select the layers that matter, and save it with a research note.', `<button type="button" class="button button-primary" data-page="explore">Explore the map${icon('arrow-right')}</button>`);
  }
  function catalog() {
    const feeds = [...snapshot.feeds.values()];
    const needle = el<HTMLInputElement>('source-search').value.trim().toLowerCase();
    const selectedDomain = el<HTMLSelectElement>('source-domain').value;
    const selectedStatus = el<HTMLSelectElement>('source-status').value;
    const available = feeds.filter(f => availability(f).key === 'available').length;
    const attention = feeds.filter(f => availability(f).key === 'attention').length;
    el('catalog-metrics').innerHTML = `<span><strong>${feeds.length}</strong> registered sources</span><span><i class="available"></i><strong>${available}</strong> available</span><span><i class="attention"></i><strong>${attention}</strong> need attention</span><span><i class="waiting"></i><strong>${feeds.length - available - attention}</strong> awaiting data</span>`;
    const filtered = feeds.filter(f => `${label(f.source)} ${f.source} ${domainLabel(f.source)}`.toLowerCase().includes(needle) && (selectedDomain === 'all' || domain(f.source) === selectedDomain) && (selectedStatus === 'all' || availability(f).key === selectedStatus));
    el('catalog-count').textContent = `${filtered.length} sources`;
    el('source-catalog').innerHTML = filtered.length ? `<div class="catalog-table-wrap surface"><table class="catalog-table"><thead><tr><th scope="col">Source</th><th scope="col">Domain</th><th scope="col">Availability</th><th scope="col">Records</th><th scope="col">Last sync</th><th scope="col"><span class="sr-only">Action</span></th></tr></thead><tbody>${filtered.map(f => {
      const status = availability(f);
      const gauge = isGaugeSource(f.source);
      const count = gauge ? snapshot.gauges.get(f.source)?.length : f.count;
      return `<tr><td><strong>${esc(label(f.source))}</strong><small>${esc(cadence(f.interval_seconds))}</small></td><td><span class="domain-tag">${esc(domainLabel(f.source))}</span></td><td><span class="availability-badge ${status.key}"><i></i>${status.label}</span></td><td class="numeric">${count == null ? '—' : count.toLocaleString()}${gauge ? '<small>indicators</small>' : ''}</td><td class="sync-age">${esc(ageLabel(f.updated_at))}</td><td><button type="button" class="source-open" data-open-source="${esc(f.source)}" aria-label="Explore ${esc(label(f.source))}">${gauge ? 'Read' : 'Explore'}${icon('arrow-up-right')}</button></td></tr>`;
    }).join('')}</tbody></table></div>` : `<div class="surface">${emptyState('database', feeds.length ? 'No sources match these filters' : 'The source catalog is connecting', feeds.length ? 'Try a different domain or clear your search.' : 'Registered sources appear here as soon as the data connection is available.')}</div>`;
  }
  function renderPage() {
    el('saved-nav-count').textContent = String(saved.length);
    if (page === 'overview') overview();
    else if (page === 'intelligence') intelligence();
    else if (page === 'saved') savedViews();
    else if (page === 'sources') catalog();
  }
  function update(next: Snapshot) {
    snapshot = next;
    el('active-layer-count').textContent = String(next.sources.filter(s => next.visible.has(s) && !isGaugeSource(s)).length);
    if (!frame) frame = requestAnimationFrame(() => { frame = 0; renderPage(); });
  }
  async function share() {
    const url = actions.shareURL();
    try { await navigator.clipboard.writeText(url); notify('Map link copied. The view is shared; its data continues to update.'); }
    catch {
      // A selectable link is still useful on browsers that deny clipboard access.
      const box = el('toast'); box.replaceChildren();
      const text = document.createElement('span'); text.textContent = 'Copy this map link:';
      const input = document.createElement('input'); input.value = url; input.readOnly = true; input.setAttribute('aria-label', 'Shareable map link');
      box.append(text, input); box.hidden = false; input.focus(); input.select();
    }
  }
  document.addEventListener('click', event => {
    const button = (event.target as Element).closest<HTMLElement>('button[data-page], button[data-preset], button[data-open-view], button[data-delete-view], button[data-open-source], button[data-intel-tab], button[data-close-dialog]');
    if (!button) return;
    if (button.dataset.page && Object.hasOwn(PAGE_META, button.dataset.page)) navigate(button.dataset.page as Page);
    if (button.dataset.preset && button.dataset.preset in PRESETS) selectPreset(button.dataset.preset as Preset);
    if (button.dataset.openView) { const view = saved.find(v => v.id === button.dataset.openView); if (view) { navigate('explore'); actions.restore(view); el<HTMLSelectElement>('map-preset').value = 'custom'; el('map-title').textContent = view.name; notify(`Opened “${view.name}”`); } }
    if (button.dataset.deleteView) {
      const view = saved.find(v => v.id === button.dataset.deleteView);
      if (view && persist(saved.filter(v => v.id !== view.id))) { renderPage(); notify('Saved view removed.', () => { if (persist([view, ...saved])) renderPage(); }); }
    }
    if (button.dataset.openSource) {
      const source = button.dataset.openSource;
      if (isGaugeSource(source)) { intelTab = source === 'headlines' ? 'headlines' : 'indicators'; el<HTMLInputElement>('intel-search').value = source === 'headlines' ? '' : label(source); navigate('intelligence'); }
      else { navigate('explore'); setLayers(true); actions.openSource(source); }
    }
    if (button.dataset.intelTab) { intelTab = button.dataset.intelTab; el<HTMLInputElement>('intel-search').value = ''; intelligence(); }
    if (button.dataset.closeDialog) el<HTMLDialogElement>(button.dataset.closeDialog).close();
  });
  el('page-action').onclick = () => page === 'explore' ? showSave() : navigate('explore');
  el('save-view').onclick = showSave;
  el('expand-map').onclick = () => navigate('explore');
  el('share-view').onclick = share;
  el('help-button').onclick = () => { lastFocus = el('nav-toggle'); setNav(false); el<HTMLDialogElement>('help-dialog').showModal(); };
  el('nav-toggle').onclick = () => setNav(!document.body.classList.contains('nav-open'));
  el('nav-backdrop').onclick = () => { setNav(false); el('nav-toggle').focus(); };
  el('layer-toggle').onclick = () => setLayers(!layersOpen);
  el('layers-close').onclick = () => { setLayers(false); el('layer-toggle').focus(); };
  el('inspector-close').onclick = () => { actions.clearSelection(); el('inspector').hidden = true; };
  el('desk-close').onclick = () => { el('deskbtn').click(); el('deskbtn').focus(); };
  el('zoom-in').onclick = () => actions.zoom(1);
  el('zoom-out').onclick = () => actions.zoom(-1);
  el('reset-map').onclick = actions.resetMap;
  el<HTMLSelectElement>('map-preset').onchange = event => { const value = (event.target as HTMLSelectElement).value; if (value !== 'custom') selectPreset(value as Preset); };
  for (const id of ['source-search', 'source-domain', 'source-status']) el(id).addEventListener(id === 'source-search' ? 'input' : 'change', catalog);
  el('intel-search').addEventListener('input', intelligence);
  el<HTMLSelectElement>('source-domain').insertAdjacentHTML('beforeend', GROUPS.map(g => `<option value="${g.id}">${esc(g.label)}</option>`).join(''));
  el('retry-connection').onclick = async () => {
    if (retrying) return;
    retrying = true; const button = el<HTMLButtonElement>('retry-connection'); button.disabled = true; button.textContent = 'Reconnecting…';
    try { await actions.refresh(); } finally { retrying = false; button.disabled = false; button.textContent = 'Try again'; }
  };
  el<HTMLFormElement>('save-view-form').onsubmit = event => {
    event.preventDefault();
    const name = el<HTMLInputElement>('view-name').value.trim();
    if (!name) { el('view-name').focus(); return; }
    if (saved.length >= 100) { notify('You have 100 saved views. Remove an older view to make room.'); return; }
    const view: SavedView = { ...actions.capture(), id: crypto.randomUUID(), name, note: el<HTMLTextAreaElement>('view-note').value.trim(), savedAt: new Date().toISOString() };
    if (persist([view, ...saved])) { el<HTMLDialogElement>('save-dialog').close(); renderPage(); notify(`“${name}” saved to this browser.`); }
  };
  document.querySelectorAll<HTMLDialogElement>('dialog').forEach(dialog => {
    dialog.addEventListener('click', event => { if (event.target === dialog) { const box = dialog.getBoundingClientRect(); if (event.clientX < box.left || event.clientX > box.right || event.clientY < box.top || event.clientY > box.bottom) dialog.close(); } });
    dialog.addEventListener('close', () => lastFocus?.focus());
  });
  document.addEventListener('keydown', event => {
    const editing = (event.target as HTMLElement).matches('input, textarea, select, [contenteditable="true"]');
    if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'k') { event.preventDefault(); el('search').focus(); }
    if (event.key === '?' && !editing && !document.querySelector('dialog[open]')) { event.preventDefault(); el<HTMLDialogElement>('help-dialog').showModal(); }
    if (event.key === 'Escape' && !document.querySelector('dialog[open]')) {
      if (document.body.classList.contains('nav-open')) { setNav(false); el('nav-toggle').focus(); }
      else if (!el('inspector').hidden) actions.clearSelection();
      else if (layersOpen) { setLayers(false); el('layer-toggle').focus(); }
      else if (!el('desk').hidden) el('desk-close').click();
    }
    if (event.key === 'Tab' && document.body.classList.contains('nav-open')) {
      const nodes = [...el('app-sidebar').querySelectorAll<HTMLElement>('a, button')];
      if (event.shiftKey && document.activeElement === nodes[0]) { event.preventDefault(); nodes[nodes.length - 1].focus(); }
      else if (!event.shiftKey && document.activeElement === nodes[nodes.length - 1]) { event.preventDefault(); nodes[0].focus(); }
    }
  });
  window.addEventListener('popstate', () => navigate(readPage(), false));
  window.addEventListener('storage', event => { if (event.key === STORAGE_KEY) { saved = readSaved(); renderPage(); } });
  const clock = () => { el('utc-clock').textContent = new Date().toLocaleTimeString('en-GB', { timeZone: 'UTC', hour: '2-digit', minute: '2-digit' }) + ' UTC'; };
  clock(); window.setInterval(clock, 30_000);
  el('today-date').textContent = new Date().toLocaleDateString(undefined, { month: 'short', day: 'numeric', year: 'numeric' });
  if (navigator.platform.toUpperCase().includes('MAC')) document.querySelector('.search-shortcut')!.textContent = '⌘ K';
  setLayers(layersOpen);
  navigate(readPage(), false);
  return {
    update, navigate, notify,
    inspect(html: string) { if (page !== 'explore') navigate('explore'); el('inspector-body').innerHTML = html; el('inspector').hidden = false; setLayers(false); },
    clearInspector() { el('inspector').hidden = true; },
    connection(ok: boolean) { connected = ok; el('connection-banner').hidden = ok; document.body.dataset.connection = ok ? 'connected' : 'offline'; el('connection-detail').textContent = ok ? 'Source status available in catalog' : 'Automatic reconnect enabled'; if (page === 'overview') overview(); },
  };
}
