// The Add series page's small conveniences. Everything it shows comes from the server: results,
// details, the form and how the add is going. This only looks after where the user is.
import { Utils } from './utils.js';
import { keepToastForNextPage } from './actions.js';
import { syncDefaults } from './range.js';

/**
 * Touch screens open a keyboard for a focused field, which would cover the page before the
 * user has done anything, so only a pointer gets the search field focused.
 */
const coarse = window.matchMedia('(pointer: coarse)');

/**
 * The resolution and dynamic range blocks whose boxes the user has changed, which a change to
 * the defaults mustn't undo. A block is a new element for each series chosen, so this starts
 * afresh with each.
 *
 * @type {WeakSet<Element>}
 */
const touched = new WeakSet();

/**
 * What the defaults were when a block last asked for itself again, so a block that still
 * doesn't match what the page last heard (a change on its way) doesn't ask again and again.
 *
 * @type {WeakMap<Element, string>}
 */
const asked = new WeakMap();

document.addEventListener('change', (ev) => {
  const t = ev.target;
  if (t instanceof HTMLInputElement && t.type === 'checkbox') {
    const block = t.closest('#add-range');
    if (block) touched.add(block);
  }
});

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('addSeries', () => Utils.$alpine({
    init() {
      if (!coarse.matches) {
        const query = /** @type {HTMLInputElement|undefined} */ (this.$refs.query);
        query?.focus();
      }
    },

    /**
     * Scrolls the details into view when a result has been chosen and they've been swapped in.
     * Phones stack them below the results, and on wide screens they sit beside the results,
     * at the top of the page: with a long list scrolled down, they're out of sight either way.
     * They're left alone when their top is already in the upper half of the screen, so a page
     * that fits doesn't jump. The swap event is heard on the document, since htmx fires it on
     * the element that made the request.
     *
     * @param {Event} ev
     */
    revealDetail(ev) {
      const detail = /** @type {CustomEvent<{ctx?: HtmxRequestContext}>} */ (ev).detail;
      const source = detail.ctx?.sourceElement;
      if (!source?.hasAttribute('data-add-preview')) return;
      const target = document.getElementById('add-detail');
      if (!target) return;
      const header = document.querySelector('header')?.getBoundingClientRect().bottom ?? 0;
      const top = target.getBoundingClientRect().top;
      if (top >= header && top < window.innerHeight / 2) return;
      target.scrollIntoView({ block: 'start', behavior: 'smooth' });
    },

    /**
     * Makes the form follow a change to the user's defaults, which the page's stream keeps in
     * the hidden marker. A form whose boxes haven't been touched asks for them again, so they
     * show the new defaults (adjusted for the series, as the server does). Otherwise the boxes
     * are the user's and stay as they are: only what they're compared with changes, which
     * decides whether Make these my defaults has anything to do.
     */
    followDefaults() {
      const marker = document.querySelector('#add-defaults [data-defaults]');
      const block = document.getElementById('add-range');
      const line = document.getElementById('range-defaults');
      if (!(marker instanceof HTMLElement) || !block || !(line instanceof HTMLElement)) return;
      const { resolutions = '', dynamicRange = '' } = marker.dataset;
      if (line.dataset.savedResolutions === resolutions && line.dataset.savedDynamicRange === dynamicRange) return;
      if (!touched.has(block)) {
        const heard = `${resolutions}/${dynamicRange}`;
        if (asked.get(block) === heard) return;
        asked.set(block, heard);
        void htmx.ajax('GET', block.dataset.refreshUrl ?? '', { swap: 'none' });
        return;
      }
      line.dataset.savedResolutions = resolutions;
      line.dataset.savedDynamicRange = dynamicRange;
      const row = block.querySelector('[data-range-row]');
      if (row instanceof HTMLElement) syncDefaults(row);
    },
  }));

  /**
   * The add is done: go to the new series, taking the "Added" toast along, since a toast
   * shown here would go with the page. The server leaves its own toast for the add out of
   * this page's stream, so this is the only one.
   */
  Utils.getAlpine().data('addDone', () => Utils.$alpine({
    init() {
      const { href, toast } = this.$el.dataset;
      if (!href) return;
      if (toast) keepToastForNextPage(toast);
      window.location.assign(href);
    },
  }));
});
