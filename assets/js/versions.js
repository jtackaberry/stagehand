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
  if (!source.hasAttribute('data-versions-open') && !source.hasAttribute('data-opens-versions')) return;
  window.templ.dialog.open(dialogID, source);
}

/**
 * Opens an episode's versions dialog when its status is clicked: a pointer shortcut for the
 * row's versions button, which stays the keyboard and screen-reader route. The element around
 * a status that opens it carries the dialog's URL in data-opens-versions.
 *
 * It listens on the document, so it hears a click after the page's own handlers have: one
 * they've handled (the click ending a long press, a tap that selects) is marked so, and one a
 * drag suppressed never gets here. A click on a control within the status is the control's,
 * and one that ends selecting text isn't a click on the status.
 *
 * Where the row has a versions button, clicking it is what this does, so focus comes back to
 * it when the dialog closes. Otherwise (Not found yet on Downloads, with no versions) the
 * request is made from the status itself.
 *
 * @param {MouseEvent} ev
 */
function onStatusClick(ev) {
  const t = ev.target;
  if (ev.defaultPrevented || ev.button !== 0 || !(t instanceof Element)) return;
  const status = /** @type {HTMLElement|null} */ (t.closest('[data-opens-versions]'));
  if (!status || t.closest('button, a, input, label, select')) return;
  if (window.getSelection()?.toString()) return;
  ev.preventDefault();
  const url = status.dataset.opensVersions ?? '';
  const opener = /** @type {HTMLElement|null} */ (status.closest('li')?.querySelector(`[data-versions-open][hx-get="${CSS.escape(url)}"]`) ?? null);
  if (opener) {
    opener.click();
    return;
  }
  void htmx.ajax('GET', url, { source: status, swap: 'none' });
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
document.addEventListener('click', onStatusClick);
document.addEventListener('dialog-open-change', onOpenChange);
