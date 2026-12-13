// The audio languages picker's touch handling, for every page that has one.
//
// The combobox script opens its list when a press lands on the field, whatever pressed it. A
// finger that lands there to scroll the page opens the list too, and the browser's taking the
// touch over to pan (it sends pointercancel) doesn't close it. Touch presses are kept from the
// script, and a tap, which is the only touch that ends in a click, opens the list as a mouse
// press would. A scroll never clicks, so it never opens it.
import { Utils } from './utils.js';

/** The picker's own buttons, which act on the choices and never open the list. */
const buttons = '[data-slot="combobox-clear"], [data-slot="combobox-chip-remove"]';

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('audioPicker', () => Utils.$alpine({
    /** Whether a touch has pressed the field and not yet ended in a tap or a scroll. */
    touched: false,

    /**
     * A press on the picker. A mouse's goes to the combobox as it always did. A touch's doesn't,
     * since it may be the start of a scroll, and what it turns into is known later.
     *
     * @param {PointerEvent} ev
     */
    pressed(ev) {
      this.touched = false;
      if (ev.pointerType === 'mouse' || !(ev.target instanceof Element) || ev.target.closest(buttons)) return;
      ev.stopPropagation();
      this.touched = true;
    },

    /** The browser took the touch over to scroll, so it's no tap. */
    cancelled() {
      this.touched = false;
    },

    /**
     * The click that ends a tap. The combobox is told of a press on its input, which is what
     * opens its list.
     *
     * @param {MouseEvent} ev
     */
    tapped(ev) {
      if (!this.touched) return;
      this.touched = false;
      if (!(ev.target instanceof Element) || ev.target.closest(buttons)) return;
      const input = this.$el.querySelector('[data-slot="combobox-chip-input"]');
      if (!(input instanceof HTMLInputElement)) return;
      input.focus();
      input.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0, pointerType: 'mouse' }));
    },
  }));
});
