// The rows of toggle boxes for a series' resolutions and dynamic range. A row can't be left
// empty, so the last box checked in it can't be turned off. The server marks that box
// aria-disabled when it renders the row, and this keeps the mark in step as boxes are clicked,
// which matters on the Add series form, where nothing is saved until the form is sent.

/** The boxes of a toggle row. */
const rowSelector = '[data-range-row]';

/**
 * The toggle row a box is in, if it's in one.
 *
 * @param {EventTarget|null} target
 * @returns {{box: HTMLInputElement, row: HTMLElement}|null}
 */
function toggleOf(target) {
  if (!(target instanceof HTMLInputElement) || target.type !== 'checkbox') return null;
  const row = target.closest(rowSelector);
  return row instanceof HTMLElement ? { box: target, row } : null;
}

/**
 * Marks the one box left checked in a row as the one that can't be turned off, with the
 * row's tooltip saying why, and clears the mark from the rest.
 *
 * @param {HTMLElement} row
 */
function markLone(row) {
  const boxes = Array.from(row.querySelectorAll('input[type=checkbox]'));
  const checked = boxes.filter((b) => b instanceof HTMLInputElement && b.checked);
  for (const box of boxes) {
    if (!(box instanceof HTMLInputElement)) continue;
    const lone = checked.length === 1 && box.checked;
    if (lone) box.setAttribute('aria-disabled', 'true');
    else box.removeAttribute('aria-disabled');
    const label = box.closest('label');
    if (!label) continue;
    if (lone) label.title = row.dataset.loneTitle ?? '';
    else label.removeAttribute('title');
  }
}

/**
 * The values checked in one of a form's rows, by the row's field name.
 *
 * @param {HTMLElement} scope
 * @param {string} name
 * @returns {string[]}
 */
function checkedIn(scope, name) {
  const boxes = scope.querySelectorAll(`input[type=checkbox][name="${name}"]`);
  return Array.from(boxes).filter((b) => b instanceof HTMLInputElement && b.checked).map((b) => /** @type {HTMLInputElement} */ (b).value);
}

/**
 * Whether the boxes checked are the same set as a saved list, which is written as a
 * comma-separated string. The boxes can't say which comes first, so the order doesn't count.
 *
 * @param {string[]} checked
 * @param {string|undefined} saved
 * @returns {boolean}
 */
function sameSet(checked, saved) {
  const want = (saved ?? '').split(',').filter(Boolean);
  return checked.length === want.length && want.every((v) => checked.includes(v));
}

/**
 * Keeps the line under the boxes in step with them: "Using your defaults" while they're the
 * saved lists, and the button that saves them as the defaults when they aren't. The server
 * renders it the same way to begin with, and replaces it, saved lists and all, when it saves.
 *
 * @param {HTMLElement} row
 */
export function syncDefaults(row) {
  const scope = row.closest('[data-range]');
  const line = scope?.querySelector('[data-saved-resolutions]');
  if (!(scope instanceof HTMLElement) || !(line instanceof HTMLElement)) return;
  const same = sameSet(checkedIn(scope, 'resolutions'), line.dataset.savedResolutions) &&
    sameSet(checkedIn(scope, 'dynamic_range'), line.dataset.savedDynamicRange);
  const saying = line.querySelector('[data-defaults-same]');
  const button = line.querySelector('[data-defaults-differ]');
  if (saying instanceof HTMLElement) saying.hidden = !same;
  if (button instanceof HTMLElement) button.hidden = same;
}

// A click is what both the mouse and the space bar send, so this covers the keyboard too. By
// the time a checkbox's click is dispatched the box has already toggled, so the last box is
// the one now unchecked, and cancelling the click puts it back without a change event.
document.addEventListener('click', (ev) => {
  const t = toggleOf(ev.target);
  if (t && !t.box.checked && t.box.getAttribute('aria-disabled') === 'true') ev.preventDefault();
}, true);

document.addEventListener('change', (ev) => {
  const t = toggleOf(ev.target);
  if (!t) return;
  markLone(t.row);
  syncDefaults(t.row);
});
