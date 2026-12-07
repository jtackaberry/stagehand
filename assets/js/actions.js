// What every action on every page shares: confirmations through the one confirm dialog, and
// failures shown as error toasts. Both listen on the document, so they cover buttons that
// arrive in later pushes without anything being wired up per button.
import { Utils } from './utils.js';

/** The confirm dialog's popup, rendered once in the layout. */
const dialogID = 'confirm-dialog';

/**
 * Where the response header naming a failed action's toast title is, as actionError sets it.
 */
const errorTitleHeader = 'X-Stagehand-Error-Title';

/**
 * The request waiting on the confirm dialog, if any. Only one can be: the dialog is modal, so
 * nothing else can be clicked while it's open.
 *
 * @type {HtmxConfirmDetail|null}
 */
let pending = null;

/**
 * Answers the request waiting on the dialog, once.
 *
 * @param {boolean} go
 */
function settle(go) {
  const p = pending;
  pending = null;
  if (!p) return;
  if (go) p.issueRequest();
  else p.dropRequest();
}

/**
 * Shows the dialog for a button's hx-confirm, in place of the browser's confirm(), which
 * htmx would otherwise use. The request waits until the user answers.
 *
 * @param {Event} ev
 */
function onConfirm(ev) {
  const detail = /** @type {CustomEvent<HtmxConfirmDetail>} */ (ev).detail;
  const source = detail.ctx.sourceElement;
  const question = source.getAttribute('hx-confirm');
  if (!question) return;
  ev.preventDefault();
  // A request still waiting (the dialog closing as another opens) can't go ahead now.
  settle(false);
  pending = detail;

  const title = Utils.required(document.getElementById('confirm-title'), 'the confirm title');
  const text = Utils.required(document.getElementById('confirm-text'), 'the confirm text');
  const ok = Utils.required(document.getElementById('confirm-ok'), 'the confirm button');
  title.textContent = question;
  text.textContent = source.getAttribute('data-confirm-text') ?? '';
  text.hidden = !text.textContent;
  ok.textContent = source.getAttribute('data-confirm-label') || 'OK';
  ok.toggleAttribute('data-destructive', source.hasAttribute('data-confirm-destructive'));
  // Opened with the button as its trigger, so focus goes back to it when the dialog closes.
  window.templ.dialog.open(dialogID, source);
}

/**
 * Turns a failed action into an error toast: the title from the response's header, and the
 * body, which is plain text, as the description. A 422 is a validation error, which the form
 * it belongs to shows itself.
 *
 * @param {Event} ev
 */
function onResponseError(ev) {
  const ctx = /** @type {CustomEvent<{ctx: HtmxRequestContext}>} */ (ev).detail.ctx;
  const res = ctx.response;
  if (!res || res.status === 422) return;
  const title = res.headers.get(errorTitleHeader) || 'Something went wrong';
  let description = (ctx.text ?? '').trim();
  // A response that isn't one of ours (a proxy's error page, say) would make an unreadable
  // toast, so only its status is shown.
  if (!description || description.startsWith('<') || description.length > 300) {
    description = `The server answered ${res.status}.`;
  }
  window.templ.toast.add({ type: 'error', title, description, timeout: -1 });
}

/**
 * Shows an error toast for a request that got no answer at all. The live update stream's
 * connection has its own marker, so its failures are left to that.
 *
 * @param {Event} ev
 */
function onRequestError(ev) {
  const target = ev.target;
  if (target instanceof HTMLElement && target.id === 'live') return;
  const detail = /** @type {CustomEvent<{ctx?: HtmxRequestContext, error?: unknown}>} */ (ev).detail;
  // A response that arrived was handled by onResponseError, or succeeded.
  if (!detail.ctx || detail.ctx.response) return;
  window.templ.toast.add({
    type: 'error',
    title: "Couldn't reach Stagehand",
    description: detail.error ? Utils.errorMessage(detail.error) : 'The request failed.',
    timeout: -1,
  });
}

document.addEventListener('htmx:confirm', onConfirm);
document.addEventListener('htmx:response:error', onResponseError);
document.addEventListener('htmx:error', onRequestError);

document.addEventListener('click', (ev) => {
  if (ev.target instanceof Element && ev.target.closest('#confirm-ok')) {
    settle(true);
    window.templ.dialog.close(dialogID);
  }
});

// Cancel, Escape and a press on the backdrop all close the dialog through its open-change
// event. Going ahead closes it directly, which doesn't fire the event, and settles first, so
// this only ever drops.
document.addEventListener('dialog-open-change', (ev) => {
  const detail = /** @type {CustomEvent<{open: boolean}>} */ (ev).detail;
  if (ev.target instanceof Element && ev.target.id === dialogID && !detail.open) settle(false);
});
