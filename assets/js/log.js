// The Log page's panel. The server appends lines to it through the page's live stream, and
// this keeps the view at the newest one while the reader is there, and leaves it alone once
// they've scrolled away.
import { Utils } from './utils.js';

/** How near the bottom, in pixels, still counts as being there. */
const bottomSlack = 8;

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('logView', () => Utils.$alpine({
    /** Whether the panel stays at the newest line. */
    following: true,
    /** Where the panel was last scrolled to, which says which way it moved. */
    lastTop: 0,
    /** @type {Array<{disconnect: () => void}>} */
    observers: [],

    init() {
      const lines = this.part('#log-lines');
      const appended = new MutationObserver(() => this.update());
      appended.observe(lines, { childList: true });
      // The number of lines kept can change from the Settings page at any time.
      const resized = new MutationObserver(() => this.update());
      resized.observe(this.part('#log-status'), { childList: true, subtree: true, attributes: true });
      // Wrapping follows the width, so the bottom can move with nothing appended.
      const grown = new ResizeObserver(() => this.pin());
      grown.observe(lines);
      grown.observe(this.part('#log-scroll'));
      this.observers = [appended, resized, grown];
      this.update();
    },

    destroy() {
      for (const o of this.observers) o.disconnect();
    },

    /**
     * Finds one of the page's own elements.
     *
     * @param {string} selector
     * @returns {HTMLElement}
     */
    part(selector) {
      return Utils.required(/** @type {HTMLElement|null} */ (this.$root.querySelector(selector)), selector);
    },

    /**
     * Brings the panel in line after lines arrive or the buffer's size changes. Old lines
     * are only dropped while following, since removing those above the ones being read
     * could move them.
     */
    update() {
      const size = Number(this.part('[data-log-size]').dataset.logSize);
      const lines = this.part('#log-lines');
      if (size === 0) {
        lines.replaceChildren();
      } else if (this.following) {
        while (lines.childElementCount > size) lines.firstElementChild?.remove();
      }
      this.pin();
    },

    /** Scrolls to the newest line, if following. */
    pin() {
      if (!this.following) return;
      const panel = this.part('#log-scroll');
      panel.scrollTop = panel.scrollHeight;
    },

    /**
     * Follows or stops following as the reader scrolls. Only a move upwards stops it: lines
     * arriving can leave the panel short of the bottom for a moment without the reader
     * having done anything.
     */
    scrolled() {
      const panel = this.part('#log-scroll');
      const top = panel.scrollTop;
      if (panel.scrollHeight - top - panel.clientHeight < bottomSlack) {
        if (!this.following) this.jump();
      } else if (top < this.lastTop) {
        this.following = false;
      }
      this.lastTop = top;
    },

    /** Goes back to following the newest line. */
    jump() {
      this.following = true;
      this.update();
    },
  }));
});
