// Selecting rows on a page that lists them, as the Downloads queue and the series page do:
// checkboxes with a mouse, and on a touch screen a long press to start selecting and then taps
// to add or remove rows.
//
// The rows are morphed by every push from the server, so they hold only what the server knows,
// as data attributes. The selection lives on a page component around them, which nothing
// swaps, and is painted back onto the rows: data-selected, which the morph is told to leave
// alone, and the checkboxes' checked property, which a morph never touches.
import { Utils } from './utils.js';

/** How long a press has to last to select a row on a touch screen, in milliseconds. */
const longPress = 500;

/** How far a finger may wander, in pixels, before a press counts as a scroll instead. */
const pressSlop = 10;

/**
 * Touch screens get the touch design: no checkboxes at rest, and a long press to select. It's
 * the primary pointer that decides, not the screen's width, so a touchscreen laptop gets it
 * too. The stylesheet decides the same way, with pointer-coarse.
 */
export const coarse = window.matchMedia('(pointer: coarse)');

// The selection is an attribute the server never renders, so the morph mustn't strip it.
htmx.config.morphIgnore = [...htmx.config.morphIgnore, 'data-selected'];

/**
 * Whether two lists hold the same strings in the same order.
 *
 * @param {string[]} a
 * @param {string[]} b
 * @returns {boolean}
 */
export function sameList(a, b) {
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

/**
 * Where a page's rows are, and where in a row a press or tap is left to what's under it.
 *
 * @typedef {object} SelectionOptions
 * @property {string} rows The rows that can be selected, each naming its episode in data-id.
 * @property {string} pressIgnore What, inside a row, a long press doesn't start on, such as a
 *   drag grip or the row's own controls.
 * @property {string} tapIgnore What, inside a row, a tap in selection mode is left to, rather
 *   than selecting or deselecting the row.
 */

/**
 * The selection's state and its mechanics, for a page component to spread into its own. The
 * component keeps order current (every row's id, in page order) as it syncs after each swap,
 * repaints when selected changes, and decides itself what a shift-click spans and where a tap
 * is handled (see tap). Getters don't survive a spread, so it defines its own count too.
 *
 * @param {SelectionOptions} opts
 */
export function selection(opts) {
  return Utils.$alpine({
    /** @type {string[]} The selected rows' episode ids, in page order. */
    selected: [],
    /** @type {string[]} Every row's episode id, in page order, as the server last rendered. */
    order: [],
    /** @type {string|null} The checkbox last clicked, where a shift-click range starts. */
    anchor: null,
    /** @type {{timer: number, x: number, y: number, id: string}|null} A press that may become long. */
    press: null,
    /** Whether a long press just selected a row, so the click that ends it does nothing. */
    swallowClick: false,

    /**
     * The page's rows, in page order.
     *
     * @returns {HTMLElement[]}
     */
    rowElements() {
      return Array.from(this.$root.querySelectorAll(opts.rows), (el) => /** @type {HTMLElement} */ (el));
    },

    /** Shows the selection on the rows and their checkboxes. */
    paintRows() {
      const sel = new Set(this.selected);
      for (const row of this.rowElements()) {
        const on = sel.has(row.dataset.id ?? '');
        // "true", not a bare attribute: the stylesheet's data-selected variant matches
        // [data-selected="true"].
        if (on) row.setAttribute('data-selected', 'true');
        else row.removeAttribute('data-selected');
        const box = /** @type {HTMLInputElement|null} */ (row.querySelector('[data-row-check]'));
        if (box) box.checked = on;
      }
    },

    /**
     * Selects or deselects episodes, keeping the selection in page order.
     *
     * @param {string[]} ids
     * @param {boolean} on
     */
    set(ids, on) {
      const next = new Set(this.selected);
      for (const id of ids) {
        if (on) next.add(id);
        else next.delete(id);
      }
      this.selected = this.order.filter((id) => next.has(id));
    },

    /** Clears the selection, which on a touch screen ends selection mode. */
    clear() {
      this.selected = [];
      this.anchor = null;
    },

    /**
     * Clears the selection, unless the key was meant for something else: a dialog, which
     * has focus while it's open, or a field.
     *
     * @param {KeyboardEvent} ev
     */
    escape(ev) {
      const t = ev.target;
      if (ev.defaultPrevented || !this.selected.length) return;
      if (t instanceof Element && t.closest('[role="dialog"], input:not([type="checkbox"]), textarea, select')) return;
      this.clear();
    },

    /**
     * Swallows the click that ends a long press, before it reaches a button in the row or
     * anything else listening. For a click listener in the capture phase.
     *
     * @param {MouseEvent} ev
     * @returns {boolean} Whether the click was swallowed.
     */
    swallow(ev) {
      if (!this.swallowClick) return false;
      this.swallowClick = false;
      ev.preventDefault();
      ev.stopPropagation();
      return true;
    },

    /**
     * In selection mode on a touch screen, a tap on a row selects or deselects it. The tap is
     * marked handled, so whatever else the row does with a click (open its details, say) can
     * tell. A page calls this from wherever it needs the tap caught: in the capture phase to
     * get ahead of the row's own listener, or the bubble phase to come after its controls.
     *
     * @param {MouseEvent} ev
     * @returns {boolean} Whether the tap toggled a row.
     */
    tap(ev) {
      const t = ev.target;
      if (!coarse.matches || !this.selected.length || !(t instanceof Element)) return false;
      const row = /** @type {HTMLElement|null} */ (t.closest(opts.rows));
      if (!row || t.closest(opts.tapIgnore)) return false;
      const id = row.dataset.id ?? '';
      this.set([id], !this.selected.includes(id));
      ev.preventDefault();
      return true;
    },

    /**
     * Starts timing a press on a touch screen, which becomes a selection if it lasts.
     *
     * @param {PointerEvent} ev
     */
    pointerDown(ev) {
      this.swallowClick = false;
      this.cancelPress();
      if (!coarse.matches || ev.pointerType === 'mouse' || !ev.isPrimary) return;
      const t = ev.target;
      if (!(t instanceof Element) || t.closest(opts.pressIgnore)) return;
      const row = /** @type {HTMLElement|null} */ (t.closest(opts.rows));
      if (!row) return;
      const id = row.dataset.id ?? '';
      const timer = window.setTimeout(() => {
        this.press = null;
        this.set([id], true);
        this.swallowClick = true;
      }, longPress);
      this.press = { timer, x: ev.clientX, y: ev.clientY, id };
    },

    /**
     * A finger that moves is scrolling, not pressing.
     *
     * @param {PointerEvent} ev
     */
    pointerMove(ev) {
      if (this.press && Math.hypot(ev.clientX - this.press.x, ev.clientY - this.press.y) > pressSlop) {
        this.cancelPress();
      }
    },

    /** The press ended before it was long. */
    pointerEnd() {
      this.cancelPress();
    },

    /** Forgets a press that hasn't become long yet. */
    cancelPress() {
      if (this.press) {
        clearTimeout(this.press.timer);
        this.press = null;
      }
    },

    /**
     * A long press on a touch screen opens the context menu, which mustn't happen on a row,
     * where it selects instead.
     *
     * @param {MouseEvent} ev
     */
    contextMenu(ev) {
      if (coarse.matches && ev.target instanceof Element && ev.target.closest(opts.rows)) {
        ev.preventDefault();
      }
    },
  });
}
