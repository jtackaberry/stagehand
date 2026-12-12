// The Downloads page's queue: selecting rows (checkboxes and shift-click ranges with a mouse,
// a long press and taps on a touch screen), the bulk bar's rules, and reordering by drag.
//
// The rows are morphed by every push from the server, so they hold only what the server knows
// (data-id, data-failed) and no Alpine bindings. The component lives on the section around
// them, which nothing swaps, copies those facts into its state after each swap, and paints the
// selection back onto the rows: data-selected, which the morph is told to leave alone, and the
// checkboxes' checked property, which a morph never touches.
import { Utils } from './utils.js';

/** How long a press has to last to select a row on a touch screen, in milliseconds. */
const longPress = 500;

/** How far a finger may wander, in pixels, before a press counts as a scroll instead. */
const pressSlop = 10;

/**
 * Touch screens get the touch design: no checkboxes or grips at rest, and a long press to
 * select. It's the primary pointer that decides, not the screen's width, so a touchscreen
 * laptop gets it too. The stylesheet decides the same way, with pointer-coarse.
 */
const coarse = window.matchMedia('(pointer: coarse)');

// A drag holds off pushes of the queue's rows: the list carries data-dragging while it lasts,
// and its children are left alone by the morph, so nothing moves under the pointer. Progress
// cells are pushed by their own ids, so they keep updating. The marker and the selection are
// attributes the server never renders, so the morph is told not to strip them.
htmx.config.morphSkipChildren += ', [data-dragging]';
htmx.config.morphIgnore = [...htmx.config.morphIgnore, 'data-dragging', 'data-selected'];

/**
 * The rows the queue shows, in order.
 *
 * @param {Element} root
 * @returns {HTMLElement[]}
 */
function queueRows(root) {
  return Array.from(root.querySelectorAll('#queue-list > li[data-id]'), (el) => /** @type {HTMLElement} */ (el));
}

/**
 * Whether two lists hold the same strings in the same order.
 *
 * @param {string[]} a
 * @param {string[]} b
 * @returns {boolean}
 */
function sameList(a, b) {
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('queueSelection', () => Utils.$alpine({
    /** @type {string[]} The selected rows' episode ids, in queue order. */
    selected: [],
    /** @type {string[]} Every row's episode id, in queue order, as the server last rendered. */
    order: [],
    /** @type {string[]} The rows whose download failed. */
    failed: [],
    /** @type {string|null} The checkbox last clicked, where a shift-click range starts. */
    anchor: null,
    /** @type {{timer: number, x: number, y: number, id: string}|null} A press that may become long. */
    press: null,
    /** Whether a long press just selected a row, so the click that ends it does nothing. */
    swallowClick: false,
    /** What the queue's live region last said about a keyboard move. */
    announcement: '',
    /** Whether a keyboard move is on its way to the server, so key repeat can't pile up more. */
    moving: false,
    /** @type {{id: string, until: number}|null} A grip to keep focused while the queue re-renders. */
    refocus: null,

    init() {
      this.$watch('selected', () => this.paint());
      this.sync();
    },

    /**
     * How many rows are selected.
     *
     * @returns {number}
     */
    get count() {
      return this.selected.length;
    },

    /**
     * Whether the selection is already the front of the queue, in order, so Move to top
     * would do nothing. Selecting every row is the obvious case.
     *
     * @returns {boolean}
     */
    get atTop() {
      return this.count > 0 && sameList(this.selected, this.order.slice(0, this.count));
    },

    /**
     * Whether any selected row failed, which is all Retry acts on.
     *
     * @returns {boolean}
     */
    get anyFailed() {
      return this.selected.some((id) => this.failed.includes(id));
    },

    /**
     * Copies the server's facts from the rows after a swap, drops rows that have left the
     * queue from the selection, and paints the selection onto rows the morph made. It runs
     * on every swap, progress ticks included, so it only touches state when something
     * changed.
     */
    sync() {
      const rows = queueRows(this.$root);
      const order = rows.map((r) => r.dataset.id ?? '');
      const failed = rows.filter((r) => r.hasAttribute('data-failed')).map((r) => r.dataset.id ?? '');
      if (!sameList(order, this.order)) this.order = order;
      if (!sameList(failed, this.failed)) this.failed = failed;
      const kept = this.order.filter((id) => this.selected.includes(id));
      if (!sameList(kept, this.selected)) this.selected = kept;
      this.sortable();
      this.paint();
      this.keepFocus();
    },

    /**
     * Puts focus back on the grip of a row just moved by keyboard. A morph that moves a row
     * can drop focus from inside it, and the move's push may arrive a moment after its
     * answer, so this runs on every swap for a short while after a move.
     */
    keepFocus() {
      const r = this.refocus;
      if (!r) return;
      if (Date.now() > r.until) {
        this.refocus = null;
        return;
      }
      const grip = /** @type {HTMLElement|null} */ (this.$root.querySelector(`#q-${r.id} .drag-handle`));
      if (grip && document.activeElement !== grip) grip.focus();
    },

    /**
     * Moves the row whose grip has focus: the arrow keys a place up or down, Home to the top
     * and End to the bottom, posting the same move a drop does.
     *
     * @param {KeyboardEvent} ev
     */
    async key(ev) {
      const t = ev.target;
      if (!(t instanceof HTMLElement) || !t.classList.contains('drag-handle')) return;
      const row = /** @type {HTMLElement|null} */ (t.closest('#queue-list > li[data-id]'));
      if (!row) return;
      const id = row.dataset.id ?? '';
      const from = this.order.indexOf(id);
      const last = this.order.length - 1;
      /** @type {Record<string, number>} */
      const targets = { ArrowUp: from - 1, ArrowDown: from + 1, Home: 0, End: last };
      if (!(ev.key in targets)) return;
      ev.preventDefault();
      const to = Math.min(Math.max(targets[ev.key], 0), last);
      if (from < 0 || to === from || this.moving) return;
      this.moving = true;
      this.refocus = { id, until: Date.now() + 3000 };
      try {
        await this.move(id, to);
        this.announcement = `Moved ${t.dataset.name ?? ''} to position ${to + 1} of ${this.order.length}.`;
      } finally {
        this.moving = false;
      }
    },

    /**
     * Shows the selection on the rows, the checkboxes and the select-all box.
     */
    paint() {
      const sel = new Set(this.selected);
      for (const row of queueRows(this.$root)) {
        const on = sel.has(row.dataset.id ?? '');
        // "true", not a bare attribute: the stylesheet's data-selected variant matches
        // [data-selected="true"].
        if (on) row.setAttribute('data-selected', 'true');
        else row.removeAttribute('data-selected');
        const box = /** @type {HTMLInputElement|null} */ (row.querySelector('[data-row-check]'));
        if (box) box.checked = on;
      }
      const all = /** @type {HTMLInputElement|null} */ (this.$root.querySelector('[data-select-all]'));
      if (all) {
        all.checked = this.count > 0 && this.count === this.order.length;
        // A property with no attribute behind it, so only script can set it.
        all.indeterminate = this.count > 0 && this.count < this.order.length;
      }
    },

    /**
     * Selects or deselects episodes, keeping the selection in queue order.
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
      if (ev.defaultPrevented || !this.count) return;
      if (t instanceof Element && t.closest('[role="dialog"], input:not([type="checkbox"]), textarea, select')) return;
      this.clear();
    },

    /**
     * Handles clicks anywhere in the section: the checkboxes, and taps on rows in selection
     * mode on a touch screen.
     *
     * @param {MouseEvent} ev
     */
    click(ev) {
      const t = ev.target;
      if (!(t instanceof Element)) return;
      if (t instanceof HTMLInputElement && t.hasAttribute('data-select-all')) {
        this.set(this.order, t.checked);
        this.anchor = null;
        return;
      }
      if (t instanceof HTMLInputElement && t.hasAttribute('data-row-check')) {
        this.check(t.value, t.checked, ev.shiftKey);
        return;
      }
      if (!coarse.matches || !this.count) return;
      const row = /** @type {HTMLElement|null} */ (t.closest('#queue-list > li[data-id]'));
      if (!row || t.closest('button, a, input, .drag-handle')) return;
      const id = row.dataset.id ?? '';
      this.set([id], !this.selected.includes(id));
      // Handled, so a tap on the row's status selects it without opening its versions too.
      ev.preventDefault();
    },

    /**
     * A checkbox changed. With shift held, every row from the last one clicked to this one
     * takes its new state.
     *
     * @param {string} id
     * @param {boolean} on
     * @param {boolean} range
     */
    check(id, on, range) {
      const from = this.anchor === null ? -1 : this.order.indexOf(this.anchor);
      const to = this.order.indexOf(id);
      if (range && from >= 0 && to >= 0) {
        this.set(this.order.slice(Math.min(from, to), Math.max(from, to) + 1), on);
      } else {
        this.set([id], on);
      }
      this.anchor = id;
    },

    /**
     * Swallows the click that ends a long press, before it reaches a button in the row or
     * the tap handler.
     *
     * @param {MouseEvent} ev
     */
    clickCapture(ev) {
      if (!this.swallowClick) return;
      this.swallowClick = false;
      ev.preventDefault();
      ev.stopPropagation();
    },

    /**
     * Starts timing a press on a touch screen, which becomes a selection if it lasts. A
     * press on a grip is a drag instead.
     *
     * @param {PointerEvent} ev
     */
    pointerDown(ev) {
      this.swallowClick = false;
      this.cancelPress();
      if (!coarse.matches || ev.pointerType === 'mouse' || !ev.isPrimary) return;
      const t = ev.target;
      if (!(t instanceof Element) || t.closest('.drag-handle')) return;
      const row = /** @type {HTMLElement|null} */ (t.closest('#queue-list > li[data-id]'));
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
      if (coarse.matches && ev.target instanceof Element && ev.target.closest('#queue-list > li')) {
        ev.preventDefault();
      }
    },

    /**
     * Makes the queue's list sortable by its grips, once per list element. The list is
     * replaced when the queue empties and fills again, so this runs after every swap.
     */
    sortable() {
      const list = /** @type {HTMLElement|null} */ (this.$root.querySelector('#queue-list'));
      if (!list || Sortable.get(list)) return;
      Sortable.create(list, {
        handle: '.drag-handle',
        animation: 150,
        ghostClass: 'opacity-40',
        onStart: () => {
          list.dataset.dragging = '';
        },
        onEnd: (ev) => {
          delete list.dataset.dragging;
          this.dropped(ev);
        },
      });
    },

    /**
     * Sends a drop to the server, then asks for the queue as it now is. The move's own push
     * would usually bring it, but a drop that moved nothing, or a move that failed, has none,
     * and pushes held off during the drag still need catching up with.
     *
     * @param {SortableEvent} ev
     */
    async dropped(ev) {
      const id = ev.item.dataset.id;
      const moved = id !== undefined && ev.newIndex !== undefined && ev.newIndex !== ev.oldIndex;
      await this.move(moved ? id : null, ev.newIndex ?? 0);
    },

    /**
     * Moves an episode to index in the queue, if one is given, then asks for the queue as it
     * now is. The move's own push would usually bring it, but a drop that moved nothing, or a
     * move that failed, has none, and pushes held off during a drag need catching up with.
     *
     * @param {string|null} id
     * @param {number} index
     */
    async move(id, index) {
      const root = this.$root;
      try {
        if (id !== null) {
          await htmx.ajax('POST', root.dataset.moveUrl ?? '', {
            values: { id, index: String(index) },
            swap: 'none',
          });
        }
        await htmx.ajax('GET', root.dataset.queueUrl ?? '', { swap: 'none' });
      } catch (err) {
        console.warn('reordering the queue:', Utils.errorMessage(err));
      }
    },
  }));
});
