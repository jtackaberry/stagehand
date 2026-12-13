// The Library page's table: filtering by name as you type and sorting by a column, both in the
// browser over the rows the server rendered.
//
// The server pushes the rows again whenever the library changes, always in name order and
// always unfiltered, because a morph restores whatever the HTML says. So the component, which
// lives on the section around them and is never swapped, holds the sort and the filter, and
// puts them back onto the rows after every swap. It reorders the rows themselves rather than
// styling them into place, so keyboard focus and screen readers follow what's on screen.
import { Utils } from './utils.js';

/** The sort a page starts with, and what the server renders its rows in. */
const defaultSort = 'name-asc';

/**
 * The columns that can be sorted by, which are the names the rows' data-* attributes carry.
 * Resolutions, and the two counts, are numbers, and sort the biggest first when first clicked.
 */
const columns = {
  name: { numeric: false },
  status: { numeric: false },
  resolution: { numeric: true },
  have: { numeric: true },
  need: { numeric: true },
};

const collator = new Intl.Collator(undefined, { sensitivity: 'base', numeric: true });

/**
 * Reads a sort name such as "need-desc", or the default for anything that isn't one.
 *
 * @param {string|null} value
 * @returns {string}
 */
function validSort(value) {
  const [column, direction] = (value ?? '').split('-');
  if (column in columns && (direction === 'asc' || direction === 'desc')) return value ?? defaultSort;
  return defaultSort;
}

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('librarySort', () => Utils.$alpine({
    /** The sort, as the column and the direction: name-asc, need-desc and so on. */
    sort: defaultSort,
    /** What the filter box says. */
    filter: '',
    /** How many series there are, and how many of them the filter leaves showing. */
    total: 0,
    shown: 0,

    init() {
      this.sort = validSort(new URLSearchParams(window.location.search).get('sort'));
      this.$watch('sort', () => {
        this.remember();
        this.apply();
      });
      this.$watch('filter', () => this.apply());
      this.apply();
    },

    /**
     * The column being sorted by.
     *
     * @returns {string}
     */
    get column() {
      return this.sort.split('-')[0];
    },

    /**
     * The direction being sorted in.
     *
     * @returns {string}
     */
    get direction() {
      return this.sort.split('-')[1];
    },

    /**
     * The aria-sort value of a column's heading: its direction if it's the one sorted by, and
     * none for the rest.
     *
     * @param {string} column
     * @returns {string}
     */
    ariaSort(column) {
      if (column !== this.column) return 'none';
      return this.direction === 'asc' ? 'ascending' : 'descending';
    },

    /**
     * Clicking a column's heading sorts by it, and clicking the one already sorted by reverses
     * it. A column that wasn't sorted by starts in the direction people look for first: names
     * from A, numbers from the most.
     *
     * @param {string} column
     */
    toggle(column) {
      if (column === this.column) {
        this.sort = `${column}-${this.direction === 'asc' ? 'desc' : 'asc'}`;
      } else {
        this.sort = `${column}-${columns[/** @type {keyof typeof columns} */ (column)].numeric ? 'desc' : 'asc'}`;
      }
    },

    /**
     * Keeps the sort in the address, so a reload keeps it, without adding a history entry. The
     * default is left out, which is what a link to the page has.
     */
    remember() {
      const url = new URL(window.location.href);
      if (this.sort === defaultSort) url.searchParams.delete('sort');
      else url.searchParams.set('sort', this.sort);
      window.history.replaceState(window.history.state, '', url);
    },

    /**
     * The rows the server rendered.
     *
     * @returns {{list: HTMLElement, rows: HTMLElement[]}}
     */
    rows() {
      const list = Utils.required(this.$root.querySelector('#library-list'), 'the library list');
      const rows = Array.from(list.children).filter((el) => el instanceof HTMLElement && el.getAttribute('role') === 'row');
      return { list: /** @type {HTMLElement} */ (list), rows: /** @type {HTMLElement[]} */ (rows) };
    },

    /**
     * Puts the rows in the sort's order and hides those the filter excludes. It runs after
     * every swap of anything on the page, progress ticks included, so it only touches the
     * rows when something is out of place.
     */
    apply() {
      const { list, rows } = this.rows();
      const column = this.column;
      const sign = this.direction === 'asc' ? 1 : -1;
      const numeric = columns[/** @type {keyof typeof columns} */ (column)].numeric;
      /**
       * @param {HTMLElement} row
       * @returns {string}
       */
      const value = (row) => row.dataset[column] ?? '';
      const sorted = rows.slice().sort((a, b) => {
        const order = numeric ? Number(value(a)) - Number(value(b)) : collator.compare(value(a), value(b));
        // The server's own order breaks ties, so equal rows never swap places between sorts.
        return order * sign || Number(a.dataset.index) - Number(b.dataset.index);
      });
      if (sorted.some((row, i) => row !== rows[i])) {
        for (const row of sorted) list.append(row);
      }

      const needle = this.filter.trim().toLowerCase();
      let shown = 0;
      for (const row of rows) {
        const hide = needle !== '' && !(row.dataset.name ?? '').includes(needle);
        if (row.hidden !== hide) row.hidden = hide;
        if (!hide) shown++;
      }
      this.total = rows.length;
      this.shown = shown;
    },
  }));
});
