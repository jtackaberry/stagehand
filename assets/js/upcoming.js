// The Upcoming page's episode cards. A card's overview is clamped to two lines, and clicking it
// (or pressing Enter or Space on it) shows the rest, when there is any.
//
// The server re-renders the cards on every push, so what the user chose has to live in client
// state that survives a morph: the component sits on the overview's element, whose x-data never
// changes, and cards are matched by id.
import { Utils } from './utils.js';

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('overview', () => Utils.$alpine({
    /** Whether the whole overview shows, rather than its first two lines. */
    expanded: false,
    /** Whether the overview is longer than the two lines it's clamped to. */
    overflowing: false,
    /** @type {ResizeObserver|null} */
    observer: null,

    init() {
      this.$nextTick(() => this.measure());
      // The text reflows when the window resizes or a push changes it, and either can change
      // whether it fits.
      const text = this.$refs.text;
      if (text && 'ResizeObserver' in window) {
        this.observer = new ResizeObserver(() => this.measure());
        this.observer.observe(text);
      }
    },

    destroy() {
      this.observer?.disconnect();
    },

    /**
     * Works out whether the clamp is hiding anything. An expanded overview can't say, since
     * nothing is hidden, so the last answer stands and the toggle stays to collapse it again.
     */
    measure() {
      const text = this.$refs.text;
      if (this.expanded || !text) return;
      this.overflowing = text.scrollHeight > text.clientHeight + 1;
    },

    /**
     * Toggles when the text is clicked, unless the click ends selecting some of it.
     */
    clickText() {
      if (window.getSelection()?.toString()) return;
      this.toggleIfPossible();
    },

    /** Shows or hides the rest of the overview, if there's any more to show or hide. */
    toggleIfPossible() {
      if (!this.overflowing && !this.expanded) return;
      this.expanded = !this.expanded;
      this.$nextTick(() => this.measure());
    },
  }));
});
