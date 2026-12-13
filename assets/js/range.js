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

// A click is what both the mouse and the space bar send, so this covers the keyboard too. By
// the time a checkbox's click is dispatched the box has already toggled, so the last box is
// the one now unchecked, and cancelling the click puts it back without a change event.
document.addEventListener('click', (ev) => {
  const t = toggleOf(ev.target);
  if (t && !t.box.checked && t.box.getAttribute('aria-disabled') === 'true') ev.preventDefault();
}, true);

document.addEventListener('change', (ev) => {
  const t = toggleOf(ev.target);
  if (t) markLone(t.row);
});
