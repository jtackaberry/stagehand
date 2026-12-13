// The Add series page's small conveniences. Everything it shows comes from the server: results,
// details, the form and how the add is going. This only looks after where the user is.
import { Utils } from './utils.js';
import { keepToastForNextPage } from './actions.js';

/**
 * Touch screens open a keyboard for a focused field, which would cover the page before the
 * user has done anything, so only a pointer gets the search field focused.
 */
const coarse = window.matchMedia('(pointer: coarse)');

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
