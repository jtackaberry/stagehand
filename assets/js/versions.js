// The versions dialog's opening and closing. Its content, its actions and its live updates are
// all server-driven: a button's request fetches the content for an episode, and the response
// also carries a page stream that includes the dialog's regions. This script only opens the
// dialog once that content is in, and asks for the page's own stream back when it closes.

/** The dialog's popup, rendered once in the layout. */
const dialogID = 'versions-dialog';

/**
 * Opens the dialog after a button's request for an episode's versions has been swapped in.
 * Opening waits for the swap, so a request that fails (an episode that's gone, say) opens
 * nothing and leaves the error toast to say why. The button is the dialog's trigger, so
 * focus returns to it when the dialog closes.
 *
 * The event is heard on the document, since htmx fires it on the button that made the
 * request, and the stream's own swaps fire it too, from another element.
 *
 * @param {Event} ev
 */
function onSwap(ev) {
  const ctx = /** @type {CustomEvent<{ctx: HtmxRequestContext}>} */ (ev).detail.ctx;
  const source = ctx.sourceElement;
  if (!source.hasAttribute('data-versions-open')) return;
  window.templ.dialog.open(dialogID, source);
}

/**
 * Asks for the page's own stream back when the dialog closes, so the server stops rendering
 * the dialog's regions for a page that no longer shows it. Escape, the close button and a
 * press on the backdrop all close the dialog through its open-change event.
 *
 * @param {Event} ev
 */
function onOpenChange(ev) {
  const detail = /** @type {CustomEvent<{open: boolean}>} */ (ev).detail;
  if (!(ev.target instanceof HTMLElement) || ev.target.id !== dialogID || detail.open) return;
  const url = ev.target.dataset.closedUrl;
  if (url) void htmx.ajax('GET', url, { swap: 'none' });
}

document.addEventListener('htmx:after:swap', onSwap);
document.addEventListener('dialog-open-change', onOpenChange);
