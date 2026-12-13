// What every action on every page shares: confirmations through the one confirm dialog, and
// failures shown as error toasts. Both listen on the document, so they cover buttons that
// arrive in later pushes without anything being wired up per button. And the fields actions
// are made from, which show what the server last pushed unless they're in use.
import { Utils } from './utils.js';

/** The confirm dialog's popup, rendered once in the layout. */
const dialogID = 'confirm-dialog';

/**
 * Where the response header naming a failed action's toast title is, as actionError sets it.
 */
const errorTitleHeader = 'X-Stagehand-Error-Title';

/**
 * The response header carrying a toast for the page an action sends the browser on to, such
 * as removing a series, which lands on the library.
 */
const toastHeader = 'X-Stagehand-Toast';

/** Where a toast waits in session storage while the browser goes to the next page. */
const toastKey = 'stagehand-toast';

/**
 * The request waiting on the confirm dialog, if any. Only one can be: the dialog is modal, so
 * nothing else can be clicked while it's open.
 *
 * @type {HtmxConfirmDetail|null}
 */
let pending = null;

/**
 * What the dialog was opened from, for focus to go back to.
 *
 * @type {HTMLElement|null}
 */
let pendingTrigger = null;

/** How long focus is watched for after a confirmed request, in milliseconds. */
const refocusFor = 3000;

/**
 * Puts focus back on el once it can take it, for as long as focus is still in the dialog or
 * fallen to the page. Neither the end of the request nor the dialog's closing comes with an
 * event that the other has happened too, so this looks every frame, which is cheap for the
 * second or so it lasts.
 *
 * @param {HTMLElement} el
 */
function refocus(el) {
  const until = performance.now() + refocusFor;
  const dialog = document.getElementById(dialogID);
  const step = () => {
    const a = document.activeElement;
    const waiting = !a || a === document.body || (dialog !== null && dialog.contains(a));
    if (!waiting || !el.isConnected || performance.now() > until) return;
    if (a !== document.body || el.matches(':disabled')) {
      requestAnimationFrame(step);
      return;
    }
    el.focus();
  };
  requestAnimationFrame(step);
}

/**
 * Answers the request waiting on the dialog, once.
 *
 * @param {boolean} go
 */
function settle(go) {
  const p = pending;
  const back = pendingTrigger;
  pending = null;
  pendingTrigger = null;
  if (!p) return;
  if (go) {
    p.issueRequest();
    // A field that asked on change is disabled while its request runs, which is when the
    // dialog hands focus back to it, so focus falls to the page instead (and out of the
    // settings drawer). So focus goes back to the field once both are over, the dialog gone
    // and the field enabled again, unless the user has put it somewhere since.
    const source = p.ctx.sourceElement;
    if (back && back !== source) refocus(back);
    return;
  }
  p.dropRequest();
  // A form that asks on change (the series' provider) shows the choice that was refused
  // until it's put back to what the server rendered.
  const source = p.ctx.sourceElement;
  if (source instanceof HTMLFormElement && source.hasAttribute('data-confirm-reset')) source.reset();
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
  // Opened with the button as its trigger, so focus goes back to it when the dialog closes. A
  // form that asks on change hands over the field that changed, since the form itself can't
  // take focus back: focus would fall to the page, and out of the settings drawer it's in.
  const focused = document.activeElement;
  const trigger = focused instanceof HTMLElement && focused !== source && source.contains(focused) ? focused : source;
  pendingTrigger = trigger instanceof HTMLElement ? trigger : null;
  window.templ.dialog.open(dialogID, trigger);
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

/**
 * Keeps a response's toast for the next page, when the response sends the browser on to one.
 * htmx follows HX-Redirect after this event, so the toast is stored before the page goes.
 *
 * @param {Event} ev
 */
function onAfterRequest(ev) {
  const ctx = /** @type {CustomEvent<{ctx: HtmxRequestContext}>} */ (ev).detail.ctx;
  const toast = ctx.response?.headers.get(toastHeader);
  if (toast) keepToastForNextPage(decodeURIComponent(toast.replace(/\+/g, ' ')));
}

/**
 * Keeps a success toast for the next page this tab loads, which shows it once it's ready.
 * It's for a page that's about to send the browser on, whose own toast would be gone with it.
 *
 * @param {string} title
 */
export function keepToastForNextPage(title) {
  try {
    sessionStorage.setItem(toastKey, title);
  } catch (err) {
    console.warn('keeping a toast for the next page:', Utils.errorMessage(err));
  }
}

/**
 * Shows the toast the last page left for this one, if it left one.
 */
function showWaitingToast() {
  let title = null;
  try {
    title = sessionStorage.getItem(toastKey);
    sessionStorage.removeItem(toastKey);
  } catch {
    return;
  }
  if (title) window.templ.toast.add({ type: 'success', title, timeout: 6000 });
}

/**
 * The fields in what the swap under way morphs, to be set to their markup once it's done.
 *
 * @type {Set<HTMLSelectElement|HTMLInputElement>}
 */
const morphedFields = new Set();

/**
 * Whether a field's shown value may be the server's to set from its markup. A select is, but
 * only once the server marks one of its options selected, which leaves out selects whose value
 * is the page's own (the library's sort, bound with x-model). A checkbox is when it's a
 * setting, since most checkboxes are the page's selection, which the server never renders
 * checked.
 *
 * @param {Node} node
 * @returns {node is HTMLSelectElement|HTMLInputElement}
 */
function serverField(node) {
  if (node instanceof HTMLSelectElement) return true;
  return node instanceof HTMLInputElement && (node.type === 'checkbox' || node.type === 'radio')
    && node.hasAttribute('data-setting');
}

/**
 * Shows each field the swap morphed as its markup now says. A morph moves the selected and
 * checked attributes, but once the user has changed a field the browser stops following them,
 * so a change from another tab would otherwise reach the markup and not the screen. A field
 * that's busy is left as it is: one being edited (focused or marked), one whose request is
 * running (disabled), and one waiting on the confirm dialog, whose choice is still the user's.
 * Setting the value fires no change event, so nothing is saved.
 */
function syncMorphedFields() {
  const waiting = pending?.ctx.sourceElement ?? null;
  for (const el of morphedFields) {
    if (!el.isConnected || el === document.activeElement || el.disabled || el.hasAttribute('data-editing')) continue;
    if (waiting && (el === waiting || waiting.contains(el))) continue;
    if (el instanceof HTMLSelectElement) {
      const chosen = Array.from(el.options).find((o) => o.defaultSelected);
      if (chosen && !chosen.selected) chosen.selected = true;
    } else if (el.checked !== el.defaultChecked) {
      el.checked = el.defaultChecked;
    }
  }
  morphedFields.clear();
}

// The fields are collected from each region a swap morphs, before it does. The morph's own
// per-node hook wouldn't do: it only sees what it descends into, and it doesn't descend into a
// part of the page whose markup hasn't changed. A field's attribute can be out of date even
// then, since a field being edited is left out of morphs, its own save's included. Changing it
// back from elsewhere then brings markup equal to the stale attribute, which the morph passes
// over.
htmx.registerExtension('stagehand-fields', {
  htmx_before_swap: (_, detail) => {
    for (const task of detail.tasks) {
      const style = task.swapSpec.style;
      if (style !== 'innerMorph' && style !== 'outerMorph') continue;
      const target = typeof task.target === 'string' ? document.querySelector(task.target) : task.target;
      if (!target) continue;
      for (const el of target.querySelectorAll('select, input[data-setting]')) {
        if (serverField(el)) morphedFields.add(el);
      }
      if (serverField(target)) morphedFields.add(target);
    }
  },
  htmx_after_swap: syncMorphedFields,
});

document.addEventListener('htmx:confirm', onConfirm);
document.addEventListener('htmx:after:request', onAfterRequest);
// The toaster is ready once the page has loaded, as the component scripts set it up then.
if (document.readyState === 'complete') showWaitingToast();
else window.addEventListener('load', showWaitingToast);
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
