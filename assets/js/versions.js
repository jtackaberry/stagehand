// The versions dialog's opening and closing. Its content, its actions and its live updates are
// all server-driven: a button's request fetches the content for an episode, and the response
// also carries a page stream that includes the dialog's regions. This script only opens the
// dialog once that content is in, and asks for the page's own stream back when it closes.
//
// The dialog has two shells, both rendered once in the layout: a centred dialog, and a drawer
// along the bottom edge for phones. Its body is one element, which opening moves into the shell
// that suits the screen at the time.
import { Utils } from './utils.js';

/** The dialog shell's popup. */
const dialogID = 'versions-dialog';

/** The drawer shell's popup. */
const drawerID = 'versions-drawer';

/** Screens this wide get the dialog, and narrower ones the drawer: Tailwind's sm. */
const wide = window.matchMedia('(min-width: 40rem)');

/**
 * What the drawer was last opened from, for focus to go back to.
 *
 * @type {HTMLElement|null}
 */
let drawerOpener = null;

/**
 * Moves the body into the shell for the screen as it is now, unless either is open, and says
 * which shell that is. One that's open keeps the body: a screen rotated or resized while it's
 * open goes on showing it as it was opened. The move takes the body's state with it (which rows
 * are open), and pushes find it by id in either shell.
 *
 * @returns {'dialog'|'drawer'}
 */
function placeBody() {
  const body = Utils.required(document.getElementById('versions-body'), 'the versions body');
  if (window.templ.drawer.isOpen(drawerID)) return 'drawer';
  if (window.templ.dialog.isOpen(dialogID)) return 'dialog';
  const shell = wide.matches ? 'dialog' : 'drawer';
  const popup = Utils.required(document.getElementById(shell === 'dialog' ? dialogID : drawerID), 'the versions ' + shell);
  const slot = Utils.required(popup.querySelector('[data-versions-shell]'), 'the versions shell');
  if (body.parentElement !== slot) slot.append(body);
  return shell;
}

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
  if (placeBody() === 'dialog') {
    window.templ.dialog.open(dialogID, source);
    return;
  }
  // The drawer takes no trigger to give focus back to, and the button is disabled for its
  // request, so by now focus has fallen to the page, which is where the drawer would put it
  // back. So this remembers the button, and onOpenChange puts focus back on it.
  drawerOpener = source instanceof HTMLElement ? source : null;
  window.templ.drawer.open(drawerID);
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
 * press on the backdrop all close either shell through its open-change event, and so does a
 * swipe down on the drawer. The dialog fires it from its popup, and the drawer from the
 * viewport around its popup.
 *
 * @param {Event} ev
 */
function onOpenChange(ev) {
  const detail = /** @type {CustomEvent<{open: boolean}>} */ (ev).detail;
  const t = ev.target;
  if (!(t instanceof HTMLElement) || detail.open) return;
  const popup = t.id === dialogID ? t : t.querySelector(`#${drawerID}`);
  if (!(popup instanceof HTMLElement)) return;
  if (popup.id === drawerID) returnFocus();
  const url = popup.dataset.closedUrl;
  if (url) void htmx.ajax('GET', url, { swap: 'none' });
}

/**
 * Gives focus back to what opened the drawer, as the dialog does for itself. The drawer's
 * event comes before it starts closing, which is when it lets go of the page, so the focus
 * waits for that. Focus the user has put somewhere else since is left there, and the drawer
 * then leaves focus where it finds it.
 */
function returnFocus() {
  const opener = drawerOpener;
  drawerOpener = null;
  if (!opener) return;
  const popup = document.getElementById(drawerID);
  setTimeout(() => {
    const a = document.activeElement;
    const stranded = !a || a === document.body || (popup !== null && popup.contains(a));
    if (stranded && opener.isConnected && !opener.matches(':disabled')) opener.focus({ preventScroll: true });
  }, 0);
}

document.addEventListener('htmx:after:swap', onSwap);
document.addEventListener('click', onStatusClick);
document.addEventListener('dialog-open-change', onOpenChange);
document.addEventListener('drawer-open-change', onOpenChange);
