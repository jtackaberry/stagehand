// The series page's client state, at three levels: the page (seriesPage: the selection and
// the bulk bar's rules), each season (season: whether it's open), and each episode row
// (epRow: whether its details are open), and the settings drawer (seriesSettings).
//
// Seasons and rows are morphed by every push, so they carry only what the server knows, as
// data attributes, and constant x-data expressions, so their components survive. The page
// component sits on an element no push swaps. It copies the rows' facts into its state after
// each swap and paints the selection back onto the rows, as the Downloads queue does.
import { Utils } from './utils.js';

/** How long a press has to last to select a row on a touch screen, in milliseconds. */
const longPress = 500;

/** How far a finger may wander, in pixels, before a press counts as a scroll instead. */
const pressSlop = 10;

/**
 * How long the ring on a linked-to episode lasts, in milliseconds. It's the length of the
 * ring's animation in the stylesheet (.ep-ring), which ends on its own: this only clears the
 * state that holds the ring, and is the whole of the ring for reduced motion, which has none.
 */
const ringDuration = 800;

/** Touch screens get the touch design, decided by the primary pointer, as on Downloads. */
const coarse = window.matchMedia('(pointer: coarse)');

/** The rows of the page, in page order. */
const rowSelector = '#series-seasons li[data-id]';

// A settings field being edited is left alone by pushes, so another tab's change can't
// overwrite what's being typed or chosen. The page marks it while it has focus. The marker is
// an attribute the server never renders, so the morph is told not to strip it either.
htmx.config.morphSkip += ', [data-editing]';
htmx.config.morphIgnore = [...htmx.config.morphIgnore, 'data-editing'];

/**
 * How long after the settings drawer closes the server is told its changes are done, in
 * milliseconds. It's longer than a field takes to settle before it saves (400ms), so a change
 * made just before closing is saved by then.
 */
const settleWait = 700;

/** The settings drawer's openers: the Settings button and the summary of the settings. */
const settingsOpeners = '[data-templ-controls="series-settings-drawer"]';

/**
 * The opener the settings drawer was last opened from.
 *
 * @type {HTMLElement|null}
 */
let settingsOpener = null;

// The drawer gives focus back to its first opener in the page (the summary) however it was
// opened, where it should go back to the one that opened it. So the page remembers which that
// was, and when the drawer's closing puts focus on the other one, moves it along. A keyboard
// press on a button arrives as a click too.
document.addEventListener('click', (ev) => {
  const t = ev.target instanceof Element ? ev.target.closest(settingsOpeners) : null;
  if (t instanceof HTMLElement) settingsOpener = t;
}, true);

document.addEventListener('drawer-open-change', (ev) => {
  const detail = /** @type {CustomEvent<{open: boolean}>} */ (ev).detail;
  const opener = settingsOpener;
  if (detail.open || !opener || !(ev.target instanceof Element)
    || !ev.target.querySelector('#series-settings-drawer')) return;
  /**
   * Moves the returning focus to the opener, once.
   *
   * @param {FocusEvent} fe
   */
  const onFocus = (fe) => {
    document.removeEventListener('focusin', onFocus, true);
    if (fe.target !== opener && fe.target instanceof Element && fe.target.matches(settingsOpeners)) {
      opener.focus();
    }
  };
  document.addEventListener('focusin', onFocus, true);
  // Focus comes back once the drawer has slid away. If it goes nowhere (a click outside took
  // it), the listener mustn't wait for some later, unrelated focus.
  setTimeout(() => document.removeEventListener('focusin', onFocus, true), 2000);
});

/**
 * What the page knows about a row, from its data attributes.
 *
 * @typedef {object} RowFacts
 * @property {string} season
 * @property {string} name
 * @property {boolean} wantable
 * @property {boolean} ignorable
 * @property {boolean} searchable
 * @property {boolean} downloading
 * @property {string} file The episode's file, empty when it has none.
 */

/**
 * The page's rows, in page order.
 *
 * @param {Element} root
 * @returns {HTMLElement[]}
 */
function seriesRows(root) {
  return Array.from(root.querySelectorAll(rowSelector), (el) => /** @type {HTMLElement} */ (el));
}

/**
 * Reads a row's facts.
 *
 * @param {HTMLElement} row
 * @returns {RowFacts}
 */
function factsOf(row) {
  const d = row.dataset;
  return {
    season: d.season ?? '',
    name: d.name ?? '',
    wantable: 'wantable' in d,
    ignorable: 'ignorable' in d,
    searchable: 'searchable' in d,
    downloading: 'downloading' in d,
    file: d.file ?? '',
  };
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

/**
 * Says how many episodes, as a confirmation does.
 *
 * @param {number} n
 * @returns {string}
 */
function episodes(n) {
  return n === 1 ? '1 episode' : `${n} episodes`;
}

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('seriesPage', () => Utils.$alpine({
    /** @type {string[]} The selected rows' episode ids, in page order. */
    selected: [],
    /** @type {string[]} Every row's episode id, in page order, as the server last rendered. */
    order: [],
    /** @type {Record<string, RowFacts>} Each row's facts, by episode id. */
    facts: {},
    /** The facts as last read, serialized, so a push that changed nothing changes nothing. */
    factsKey: '',
    /** @type {string|null} The checkbox last clicked, where a shift-click range starts. */
    anchor: null,
    /** @type {{timer: number, x: number, y: number, id: string}|null} A press that may become long. */
    press: null,
    /** Whether a long press just selected a row, so the click that ends it does nothing. */
    swallowClick: false,
    /**
     * The episode id whose row is ringed, empty when none is. The rows bind their ring to this,
     * so a push that morphs them doesn't strip it.
     */
    ring: '',
    /**
     * The episode id whose title shows it was landed on, empty when none does. The title is
     * focused when the page lands, and takes an underline in place of its focus ring while it
     * keeps that focus. Bound by the rows like the ring, for the same reason.
     */
    landed: '',

    init() {
      this.$watch('selected', () => this.paint());
      this.sync();
      // The episode to land on is read once. The server has opened its season already, so by
      // the next tick the row is where it will stay. The ring's state is set now, before the
      // rows' bindings first run: the server drew the ring on the row (its first paint is
      // before this script started), and a binding that found the state empty would take it
      // off, and have it start again from the beginning in land(). The landed title is the
      // same: the server drew it underlined.
      const target = this.$el.dataset.target;
      if (target) {
        this.ring = target;
        this.landed = target;
        this.$nextTick(() => this.land(target));
      }
    },

    /**
     * Drops the landed title's underline when it loses focus, and the ordinary focus ring
     * applies to it again.
     *
     * @param {FocusEvent} ev
     */
    focusOut(ev) {
      if (!this.landed || !(ev.target instanceof Element)) return;
      if (ev.target.closest('li')?.dataset.id === this.landed) this.landed = '';
    },

    /**
     * Finishes landing on an episode a link named: lets the ring it already has run out. An
     * episode with no row has its ring and underline dropped. It doesn't scroll or focus. The
     * page was scrolled to the row, and its title focused, as it loaded (the row's scroll
     * margin keeps it clear of the top bar), and this runs once Alpine has started, which on a
     * long page is well after the user may have scrolled on or clicked elsewhere, and doing
     * either here would take them back.
     *
     * @param {string} id
     */
    land(id) {
      const row = document.getElementById(`ep-${id}`);
      if (!row) {
        this.ring = '';
        this.landed = '';
        return;
      }
      // The ring began with the first paint, which is before this runs, so it has that much
      // less to go. Browsers that don't report a first paint count from now.
      const painted = performance.getEntriesByType('paint')[0]?.startTime ?? performance.now();
      const left = Math.max(0, ringDuration - (performance.now() - painted));
      setTimeout(() => {
        if (this.ring === id) this.ring = '';
      }, left);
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
     * The selected rows the facts say pass a test.
     *
     * @param {(f: RowFacts) => boolean} test
     * @returns {string[]}
     */
    selectedWhere(test) {
      return this.selected.filter((id) => {
        const f = this.facts[id];
        return f !== undefined && test(f);
      });
    },

    /** @returns {string[]} The selected episodes Want would change. */
    get wantIDs() {
      return this.selectedWhere((f) => f.wantable);
    },

    /** @returns {string[]} The selected episodes Ignore would change. */
    get ignoreIDs() {
      return this.selectedWhere((f) => f.ignorable);
    },

    /** @returns {string[]} The selected episodes Search again would search for. */
    get searchIDs() {
      return this.selectedWhere((f) => f.searchable);
    },

    /** @returns {string[]} The selected episodes with a file for Delete to delete. */
    get deleteIDs() {
      return this.selectedWhere((f) => f.file !== '');
    },

    /** @returns {string} The bulk Ignore's question. */
    get ignoreQuestion() {
      return `Ignore ${episodes(this.ignoreIDs.length)}?`;
    },

    /** @returns {string} What the bulk Ignore does, said under its question. */
    get ignoreText() {
      const downloading = this.ignoreIDs.filter((id) => this.facts[id]?.downloading).length;
      let text = "They won't be downloaded unless you want them again. Replacements are withdrawn, keeping the files you have.";
      if (downloading > 0) {
        text += downloading === 1
          ? " One is downloading, and stops. What's downloaded so far is kept."
          : ` ${downloading} are downloading, and stop. What's downloaded so far is kept.`;
      }
      return text;
    },

    /** @returns {string} The bulk Delete's question. */
    get deleteQuestion() {
      return `Delete the files of ${episodes(this.deleteIDs.length)}?`;
    },

    /**
     * What the bulk Delete does, naming the episodes outside the selection that share a file
     * with one in it, since deleting the file ignores them too.
     *
     * @returns {string}
     */
    get deleteText() {
      const ids = this.deleteIDs;
      const files = new Set(ids.map((id) => this.facts[id]?.file ?? ''));
      const chosen = new Set(ids);
      const others = this.order.filter((id) => !chosen.has(id) && files.has(this.facts[id]?.file ?? '\0'));
      let text = files.size === 1 ? 'Deletes 1 file, and ignores the episodes.' : `Deletes ${files.size} files, and ignores the episodes.`;
      if (others.length > 0) {
        const names = others.map((id) => this.facts[id]?.name ?? id).join(', ');
        text += others.length === 1
          ? ` ${names} is in the same file, and is ignored too.`
          : ` ${names} are in the same files, and are ignored too.`;
      }
      return text;
    },

    /**
     * The hx-vals of a bulk button: the episodes it acts on, and anything else it sends.
     *
     * @param {string[]} ids
     * @param {Record<string, string>} [extra]
     * @returns {string}
     */
    vals(ids, extra = {}) {
      return JSON.stringify({ ...extra, id: ids.join(',') });
    },

    /**
     * The ids of a season's rows.
     *
     * @param {number} season
     * @returns {string[]}
     */
    seasonIDs(season) {
      const s = String(season);
      return this.order.filter((id) => this.facts[id]?.season === s);
    },

    /**
     * How many of a season's rows are selected.
     *
     * @param {number} season
     * @returns {number}
     */
    seasonCount(season) {
      const sel = new Set(this.selected);
      return this.seasonIDs(season).filter((id) => sel.has(id)).length;
    },

    /**
     * Whether every row of a season is selected, for its select-all box.
     *
     * @param {number} season
     * @returns {boolean}
     */
    seasonAll(season) {
      const n = this.seasonIDs(season).length;
      return n > 0 && this.seasonCount(season) === n;
    },

    /**
     * Whether some but not all of a season's rows are selected: its box's indeterminate state.
     *
     * @param {number} season
     * @returns {boolean}
     */
    seasonSome(season) {
      const n = this.seasonCount(season);
      return n > 0 && n < this.seasonIDs(season).length;
    },

    /**
     * What a season's header says of its selection: nothing when none of it is selected. A
     * collapsed season's selected rows count, and the header says so.
     *
     * @param {number} season
     * @returns {string}
     */
    seasonSelected(season) {
      const n = this.seasonCount(season);
      return n ? `${n} selected` : '';
    },

    /**
     * Copies the rows' facts after a swap, drops rows that have gone from the selection, and
     * paints the selection onto rows the morph made. It runs on every swap, progress ticks
     * included, so it only touches state when something changed.
     */
    sync() {
      const rows = seriesRows(this.$root);
      const order = rows.map((r) => r.dataset.id ?? '');
      /** @type {Record<string, RowFacts>} */
      const facts = {};
      for (const r of rows) facts[r.dataset.id ?? ''] = factsOf(r);
      const key = JSON.stringify(facts);
      if (!sameList(order, this.order)) this.order = order;
      if (key !== this.factsKey) {
        this.factsKey = key;
        this.facts = facts;
      }
      const kept = this.order.filter((id) => this.selected.includes(id));
      if (!sameList(kept, this.selected)) this.selected = kept;
      this.paint();
    },

    /** Shows the selection on the rows and their checkboxes. */
    paint() {
      const sel = new Set(this.selected);
      for (const row of seriesRows(this.$root)) {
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
      if (ev.defaultPrevented || !this.count) return;
      if (t instanceof Element && t.closest('[role="dialog"], input:not([type="checkbox"]), textarea, select')) return;
      this.clear();
    },

    /**
     * Handles clicks anywhere on the page: the season and row checkboxes.
     *
     * @param {MouseEvent} ev
     */
    click(ev) {
      const t = ev.target;
      if (!(t instanceof HTMLInputElement)) return;
      const season = t.dataset.seasonCheck;
      if (season !== undefined) {
        this.set(this.seasonIDs(Number(season)), t.checked);
        this.anchor = null;
        return;
      }
      if (t.hasAttribute('data-row-check')) this.check(t.value, t.checked, ev.shiftKey);
    },

    /**
     * A row's checkbox changed. With shift held, every row showing from the last one clicked
     * to this one takes its new state: within a season, or across seasons that are open.
     * Rows in a collapsed season between the two are left as they are.
     *
     * @param {string} id
     * @param {boolean} on
     * @param {boolean} range
     */
    check(id, on, range) {
      const anchor = this.anchor;
      this.anchor = id;
      if (!range || anchor === null || anchor === id) {
        this.set([id], on);
        return;
      }
      const rows = seriesRows(this.$root);
      const from = rows.findIndex((r) => r.dataset.id === anchor);
      const to = rows.findIndex((r) => r.dataset.id === id);
      if (from < 0 || to < 0 || !rows[from].checkVisibility()) {
        this.set([id], on);
        return;
      }
      const span = rows.slice(Math.min(from, to), Math.max(from, to) + 1).filter((r) => r.checkVisibility());
      this.set(span.map((r) => r.dataset.id ?? ''), on);
    },

    /**
     * Swallows the click that ends a long press, before it reaches a button in the row or
     * the row's own click. In selection mode on a touch screen, a tap on a row toggles it,
     * and the row's own click (which opens its details) is told it's been handled.
     *
     * @param {MouseEvent} ev
     */
    clickCapture(ev) {
      if (this.swallowClick) {
        this.swallowClick = false;
        ev.preventDefault();
        ev.stopPropagation();
        return;
      }
      const t = ev.target;
      if (!coarse.matches || !this.count || !(t instanceof Element)) return;
      const row = /** @type {HTMLElement|null} */ (t.closest(rowSelector));
      // The title is a button only so the keyboard can open the details. A tap on it is a
      // tap on the row.
      if (!row || t.closest('button:not([data-row-title]), a, input, label, select')) return;
      const id = row.dataset.id ?? '';
      this.set([id], !this.selected.includes(id));
      ev.preventDefault();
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
      if (!(t instanceof Element) || t.closest('button:not([data-row-title]), a, input, select')) return;
      const row = /** @type {HTMLElement|null} */ (t.closest(rowSelector));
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
      if (coarse.matches && ev.target instanceof Element && ev.target.closest(rowSelector)) {
        ev.preventDefault();
      }
    },
  }));

  // The settings, inside their drawer. The drawer's popup moves to the end of <body> when it
  // first opens, outside the page component, so this is a component of its own and holds the
  // settings' client state: whether the advanced settings are open (which a push of the
  // settings never closes, since this element is outside the region), and which field is
  // being edited.
  Utils.getAlpine().data('seriesSettings', () => Utils.$alpine({
    /** Whether the advanced settings show. */
    advanced: false,
    /** Whether a field has changed since the panel last told the server it was done. */
    dirty: false,

    /**
     * Marks a settings field as being edited while it has focus, so pushes leave it alone.
     *
     * @param {FocusEvent} ev
     * @param {boolean} on
     */
    editing(ev, on) {
      const t = ev.target;
      if (!(t instanceof HTMLElement) || !t.hasAttribute('data-setting')) return;
      if (on) t.setAttribute('data-editing', '');
      else t.removeAttribute('data-editing');
    },

    /**
     * The drawer opened or closed. Closing says the changes are done, and that's what lets the
     * server search the series again for them: it holds that back while the panel is open, so
     * changing several things searches once. A moment is left first, since a field that was
     * changed just now sends its save a little after (a choice waits to settle, and so does
     * the audio picker), and the server mustn't hear the panel is done before it has them.
     *
     * @param {Event} ev
     */
    closed(ev) {
      const detail = /** @type {CustomEvent<{open: boolean}>} */ (ev).detail;
      if (detail.open || !this.dirty || !(ev.target instanceof Element)
        || !ev.target.querySelector('#series-settings-drawer')) return;
      window.setTimeout(() => this.release(), settleWait);
    },

    /**
     * Tells the server the changes are done, if there have been any. It's also what a page
     * leaving with the panel open does, and the request outlives the page. If it never
     * arrives the server goes ahead on its own after a while.
     */
    release() {
      if (!this.dirty) return;
      this.dirty = false;
      fetch(this.$el.dataset.doneUrl ?? '', { method: 'POST', keepalive: true }).catch(() => {});
    },

    /**
     * Keeps a touch that starts on a field from reaching the drawer, which would otherwise
     * take a sideways drag (moving the caret, say) as a swipe to close it. The drawer only
     * spares range inputs from touch swipes, and its listener is on its viewport, outside this
     * element, so stopping the event here is enough. Scrolling is the browser's, and carries
     * on as usual.
     *
     * @param {TouchEvent} ev
     */
    touchStart(ev) {
      if (ev.target instanceof Element && ev.target.closest('input, select, textarea')) ev.stopPropagation();
    },
  }));

  // The audio languages field of the settings. Its picker is a combobox whose list is a portal
  // that lives with the picker, so a push that morphs the field while it's being used would take
  // the list away from under the user. The picker is kept out of pushes (data-editing) while
  // it has focus or the list is open. And choosing a language mustn't save the series' audio
  // each time, since each save searches it again: it saves once the list has closed, and at
  // once for a language taken off or the clear button while the list is closed (those don't
  // open it). The form saves on the audio-save event this sends.
  Utils.getAlpine().data('audioField', () => Utils.$alpine({
    /** Whether the list shows. */
    open: false,
    /** Whether focus is in the picker. */
    focused: false,
    /** The choices as of the last save, or as the page showed them. */
    saved: '',

    init() {
      this.saved = this.choices().join(',');
    },

    /**
     * The languages chosen, in the order they were, which the chips keep.
     *
     * @returns {string[]}
     */
    choices() {
      return Array.from(this.$el.querySelectorAll('[data-slot="combobox-chip"]'),
        (chip) => chip.getAttribute('data-templ-value') ?? '');
    },

    /** Keeps pushes away from the picker for as long as it's in use. */
    settle() {
      this.$el.querySelector('[data-picker]')?.toggleAttribute('data-editing', this.open || this.focused);
    },

    /**
     * The list opened or closed. Closing is what settles a choice.
     *
     * @param {Event} ev
     */
    opened(ev) {
      this.open = /** @type {CustomEvent<{open: boolean}>} */ (ev).detail.open;
      this.settle();
      if (!this.open) this.save();
    },

    /**
     * A language was chosen or taken off. While the list is open that waits for it to close.
     * The change this hears is the combobox's own, from its hidden input: the text typed to
     * narrow the list sends one of its own, which is nothing to save.
     *
     * @param {Event} ev
     */
    chosen(ev) {
      if (ev.target instanceof HTMLElement && ev.target.id.endsWith('-hidden-input') && !this.open) this.save();
    },

    /**
     * Focus came into the picker or left it for somewhere else.
     *
     * @param {boolean} on
     * @param {FocusEvent} ev
     */
    focus(on, ev) {
      if (!on && ev.relatedTarget instanceof Node && this.$el.contains(ev.relatedTarget)) return;
      this.focused = on;
      this.settle();
    },

    /**
     * Takes the choices as the page now shows them for what's saved. A push that morphed the
     * picker (it stays out of them while in use) put the server's choices there, which is
     * what a save of them would say, so the next change has to be measured against them.
     */
    resync() {
      if (!this.open && !this.focused) this.saved = this.choices().join(',');
    },

    /** Saves the choices, unless they're what's saved already. */
    save() {
      const now = this.choices().join(',');
      if (now === this.saved) return;
      this.saved = now;
      this.$el.dispatchEvent(new CustomEvent('audio-save'));
    },
  }));

  Utils.getAlpine().data('season', () => Utils.$alpine({
    /** Whether the season's episodes show. */
    open: false,

    /**
     * Opens the season if the server says it's the current one. That's read once: after
     * this the user's choice stands, whatever the server says later.
     */
    init() {
      this.open = this.$el.dataset.defaultOpen === 'true';
    },
  }));

  Utils.getAlpine().data('epRow', () => Utils.$alpine({
    /** Whether the row's details show. */
    expanded: false,

    /**
     * Opens or closes the details when the row itself is clicked. Its controls do their own
     * thing, and so does a status that opens the versions dialog. A click already handled (a
     * tap in selection mode) is left alone, and so is a click that ends selecting text.
     *
     * @param {MouseEvent} ev
     */
    toggle(ev) {
      const t = ev.target;
      if (ev.defaultPrevented || !(t instanceof Element)) return;
      if (t.closest('button, a, input, label, select, .row-detail, [data-opens-versions]')) return;
      if (window.getSelection()?.toString()) return;
      this.expanded = !this.expanded;
    },
  }));
});
