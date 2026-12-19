// The Settings page's components. Each field is a form the server renders and saves; what's
// here is what a form can't do by itself: reveal a secret's field, reorder a list, ask before
// changing the TV folder, preview a naming template as it's typed, run a test with what's in
// the fields, and show the settings as YAML.
//
// The handlers that call these sit on elements inside the component's, where $el is the element
// the handler is on, so anything read from the component's own element is read with $root.
import { Utils } from './utils.js';

/** The Copy as YAML dialog. */
const exportDialogID = 'export-dialog';

/** How long typing in a naming template has to stop before its examples are asked for. */
const previewWait = 300;

/** How long "Copied" stays on the button. */
const copiedFor = 2000;

/**
 * Shows an error toast, for a request of ours that went wrong before the server could answer
 * in the way the page's own requests do.
 *
 * @param {string} title
 * @param {unknown} err
 */
function failed(title, err) {
  window.templ.toast.add({ type: 'error', title, description: Utils.errorMessage(err), timeout: -1 });
}

document.addEventListener('alpine:init', () => {
  // The page. It marks the field being used, so a push from the live stream, or an answer to
  // a save, leaves it as the user has it (a morph skips what's marked, see series.js).
  Utils.getAlpine().data('settingsPage', () => Utils.$alpine({
    /**
     * Marks a field as being edited while it has focus.
     *
     * @param {FocusEvent} ev
     * @param {boolean} on
     */
    editing(ev, on) {
      const t = ev.target;
      if (!(t instanceof HTMLElement) || !t.hasAttribute('data-setting')) return;
      // A secret's field stays marked until it's saved or cancelled, since leaving it is what
      // saves it, and an answer that refuses the value mustn't empty the field.
      if (!on && t.hasAttribute('data-secret-input') && t instanceof HTMLInputElement && t.value) return;
      t.toggleAttribute('data-editing', on);
    },
  }));

  // A secret: whether there's one, and a field to replace it with. The field is never given
  // a value, and saves when Enter is pressed or it's left. Empty, leaving it cancels.
  Utils.getAlpine().data('secretField', () => Utils.$alpine({
    /** Whether the field for the new value shows. */
    open: false,
    /** Whether a save is on its way, so Enter and then leaving the field send one request. */
    saving: false,

    /** @returns {HTMLInputElement} */
    field() {
      return /** @type {HTMLInputElement} */ (Utils.required(this.$refs.input, 'the secret field'));
    },

    /** Opens the field, ready to type in. */
    start() {
      this.open = true;
      this.$nextTick(() => this.field().focus());
    },

    /**
     * Saves what's typed, or closes the field if nothing is. Leaving the field for a test
     * button doesn't save it: the test is of what's typed, and that's still the user's to
     * keep or throw away.
     *
     * @param {FocusEvent} [ev]
     */
    commit(ev) {
      const input = this.field();
      if (ev?.relatedTarget instanceof Element && ev.relatedTarget.closest('[data-keeps-secret]')) return;
      if (this.saving || !this.open) return;
      if (!input.value) {
        this.open = false;
        return;
      }
      this.saving = true;
      input.form?.dispatchEvent(new CustomEvent('secret-save'));
    },

    /** Closes the field without saving. */
    cancel() {
      const input = this.field();
      input.value = '';
      input.removeAttribute('data-editing');
      this.saving = false;
      this.open = false;
    },

    /**
     * The save has been answered. Accepted, the field closes and empties, and the server's
     * answer says there's a value now. Refused, it stays open with what was typed, and the
     * answer says why.
     *
     * @param {Event} ev
     */
    saved(ev) {
      const detail = /** @type {CustomEvent<{ctx?: HtmxRequestContext}>} */ (ev).detail;
      this.saving = false;
      const status = detail.ctx?.response?.status ?? 0;
      if (status >= 200 && status < 300) this.cancel();
    },
  }));

  // A list whose order matters. Moving a choice reorders the rows and saves, as checking one
  // does.
  Utils.getAlpine().data('orderedList', () => Utils.$alpine({
    /**
     * Moves the row a button is in up or down a place.
     *
     * @param {HTMLElement} btn
     */
    move(btn) {
      const dir = Number(btn.dataset.move);
      const row = btn.closest('li');
      if (!row) return;
      const other = dir < 0 ? row.previousElementSibling : row.nextElementSibling;
      if (!other) return;
      if (dir < 0) other.before(row);
      else other.after(row);
      this.refresh();
      // A button that's reached the end of the list is disabled, which would drop focus.
      const same = row.querySelector(`[data-move="${dir}"]`);
      const keep = same instanceof HTMLButtonElement && !same.disabled ? same : row.querySelector('[data-move]:not(:disabled)');
      if (keep instanceof HTMLElement) keep.focus();
      this.$root.dispatchEvent(new Event('change', { bubbles: true }));
    },

    /** Disables the top row's up button and the bottom row's down button. */
    refresh() {
      const rows = Array.from(this.$root.querySelectorAll('li'));
      rows.forEach((row, i) => {
        const up = row.querySelector('[data-move="-1"]');
        const down = row.querySelector('[data-move="1"]');
        if (up instanceof HTMLButtonElement) up.disabled = i === 0;
        if (down instanceof HTMLButtonElement) down.disabled = i === rows.length - 1;
      });
    },
  }));

  // The TV folder. Saving it, or taking the stored folder away, stops downloads and leaves
  // files where they are, so the page asks first, saying how much that touches. What's asked
  // comes from the server, which is why this fetches it before the confirm dialog's question
  // is put together: the dialog reads its text from the element that asks.
  Utils.getAlpine().data('tvdirField', () => Utils.$alpine({
    /** Whether the question is being put together, so a second press isn't a second question. */
    asking: false,

    /**
     * Asks whether to go ahead, for the form (a save) or the button (a reset), and sends the
     * request if the answer is yes. The element is sent an ask-done event, which its hx-trigger
     * listens for, once the dialog's text is on it.
     *
     * @param {HTMLElement} el
     */
    async ask(el) {
      if (this.asking) return;
      if (el instanceof HTMLFormElement) {
        const input = el.querySelector('input[name=value]');
        if (input instanceof HTMLInputElement && input.value.trim() === (el.dataset.saved ?? '')) return;
      }
      this.asking = true;
      try {
        const res = await fetch(this.$root.dataset.impactUrl ?? '', { cache: 'no-store', headers: { Accept: 'application/json' } });
        if (!res.ok) throw new Error(`the server answered ${res.status}`);
        const impact = /** @type {{series: number, files: number, downloads: number}} */ (await res.json());
        el.setAttribute('hx-confirm', 'Change the TV folder?');
        el.setAttribute('data-confirm-text', impactText(impact));
        el.setAttribute('data-confirm-label', 'Change folder');
        el.setAttribute('data-confirm-destructive', '');
        el.dispatchEvent(new CustomEvent('ask-done'));
      } catch (err) {
        failed("Couldn't look at the TV folder", err);
      } finally {
        this.asking = false;
      }
    },
  }));

  // A naming template. The examples under it are asked for as it's typed, once the typing has
  // paused, with the template as typed and everything else as saved. Save is off until there's
  // a change, the examples are in, and they show the template works. The server says the same
  // when it's saved, so this is only to keep it from being tried.
  Utils.getAlpine().data('templateField', () => Utils.$alpine({
    /** Whether Save is on. */
    canSave: false,
    /** @type {number|null} */
    timer: null,
    /** How many previews have been asked for, so only the last one's answer is taken. */
    asked: 0,
    /** Whether the preview for what's typed hasn't arrived. */
    waiting: false,

    /** @returns {HTMLInputElement} */
    field() {
      return /** @type {HTMLInputElement} */ (Utils.required(this.$refs.input, 'the template field'));
    },

    /** @returns {HTMLElement} */
    previews() {
      return /** @type {HTMLElement} */ (Utils.required(this.$refs.preview, 'the examples'));
    },

    /** Whether the field has something other than what's saved. */
    changed() {
      return this.field().value !== (this.$root.dataset.saved ?? '');
    },

    /** The field was typed in. */
    typed() {
      if (this.timer !== null) window.clearTimeout(this.timer);
      this.timer = null;
      this.waiting = this.changed();
      this.settle();
      if (!this.waiting) return;
      this.timer = window.setTimeout(() => {
        this.timer = null;
        void this.preview();
      }, previewWait);
    },

    /** Asks for the examples for what's typed. */
    async preview() {
      const n = ++this.asked;
      const { key, previewUrl, previewId } = this.$root.dataset;
      if (!key || !previewUrl || !previewId) return;
      try {
        // The examples are swapped in under the field by the answer's partial. The request has
        // no source element: one inside the form would send the form's own fields along (and
        // make it look busy), and only the template as typed is wanted.
        await htmx.ajax('POST', previewUrl, { values: { [key]: this.field().value }, swap: 'none' });
      } catch (err) {
        console.warn('previewing the template:', Utils.errorMessage(err));
      }
      if (n !== this.asked) return;
      this.waiting = false;
      this.settle();
    },

    /**
     * Takes the page as it is: the examples are marked as the field's own while it has an
     * edit, which keeps pushes from replacing them, and Save follows what they say.
     */
    settle() {
      const changed = this.changed();
      this.previews().toggleAttribute('data-editing', changed);
      const broken = this.previews().querySelector('[data-preview-error]') !== null;
      this.canSave = changed && !broken && !this.waiting;
    },
  }));

  // A test button. It sends the values in the fields of the settings it tests (those whose
  // keys begin with its prefix), saved or not, and a secret's only if a replacement has been
  // typed, so a test of what's stored is a test of what's stored. The answer is swapped in
  // beside the button.
  Utils.getAlpine().data('settingTest', () => Utils.$alpine({
    /**
     * Runs the test.
     *
     * @param {HTMLElement} btn
     */
    run(btn) {
      const { url, prefix, result } = this.$root.dataset;
      if (!url) return;
      const out = result ? document.getElementById(result) : null;
      if (out) out.textContent = '';
      /** @type {Record<string, string>} */
      const values = {};
      if (prefix) {
        for (const form of document.querySelectorAll('form[data-key]')) {
          if (!(form instanceof HTMLFormElement)) continue;
          const key = form.dataset.key ?? '';
          if (!key.startsWith(prefix)) continue;
          const secret = form.querySelector('[data-secret-input]');
          if (secret instanceof HTMLInputElement) {
            if (secret.value) values[key] = secret.value;
            continue;
          }
          // The last value sent, as the server takes it: a switch sends false ahead of true.
          const sent = new FormData(form).getAll('value');
          if (sent.length > 0) values[key] = String(sent[sent.length - 1]);
        }
      }
      htmx.ajax('POST', url, { values, swap: 'none', source: btn }).catch((err) => failed('Test failed', err));
    },
  }));

  // The Copy as YAML dialog. Its popup moves out of the page when it first opens, so it's a
  // component of its own. The YAML is fetched when the dialog opens and when Include secrets
  // changes, and emptied when it closes, so a secret doesn't sit in the page.
  Utils.getAlpine().data('settingsExport', () => Utils.$alpine({
    /** Whether the YAML includes secrets. */
    secrets: false,
    /** Whether the copy has just worked. */
    copied: false,
    /** Why the YAML couldn't be had or copied. */
    failure: '',

    /** @returns {HTMLTextAreaElement} */
    out() {
      return /** @type {HTMLTextAreaElement} */ (Utils.required(this.$refs.out, 'the YAML'));
    },

    /**
     * The dialog opened or closed.
     *
     * @param {Event} ev
     */
    opened(ev) {
      if (!(ev.target instanceof Element) || ev.target.id !== exportDialogID) return;
      const detail = /** @type {CustomEvent<{open: boolean}>} */ (ev).detail;
      if (detail.open) {
        void this.load();
        return;
      }
      this.secrets = false;
      this.failure = '';
      this.out().value = '';
      const box = this.$refs.box;
      if (box instanceof HTMLInputElement) box.checked = false;
    },

    /** Fetches the YAML, with secrets if they're asked for. */
    async load() {
      const box = this.$refs.box;
      this.secrets = box instanceof HTMLInputElement && box.checked;
      this.failure = '';
      this.copied = false;
      try {
        const res = await fetch((this.$root.dataset.url ?? '') + (this.secrets ? '?secrets=1' : ''), { cache: 'no-store' });
        if (!res.ok) throw new Error(`the server answered ${res.status}`);
        this.out().value = await res.text();
      } catch (err) {
        this.out().value = '';
        this.failure = `Couldn't read the settings: ${Utils.errorMessage(err)}`;
      }
    },

    /**
     * Copies the YAML. The clipboard API only exists in secure contexts, and Stagehand is
     * often reached over plain HTTP on a home network, so without it the text is selected and
     * copied the old way.
     */
    async copy() {
      const out = this.out();
      if (!out.value) return;
      try {
        if (navigator.clipboard && window.isSecureContext) {
          await navigator.clipboard.writeText(out.value);
        } else {
          out.focus();
          out.select();
          if (!document.execCommand('copy')) throw new Error('the browser wouldn\'t copy it');
        }
        this.copied = true;
        window.setTimeout(() => { this.copied = false; }, copiedFor);
      } catch (err) {
        this.failure = `Couldn't copy it: ${Utils.errorMessage(err)}. It's selected, so copy it by hand.`;
        out.focus();
        out.select();
      }
    },
  }));
});

/**
 * What changing the TV folder touches, as the confirm dialog says it.
 *
 * @param {{series: number, files: number, downloads: number}} impact
 * @returns {string}
 */
function impactText(impact) {
  const plural = (/** @type {number} */ n, /** @type {string} */ one, /** @type {string} */ many) => `${n} ${n === 1 ? one : many}`;
  if (impact.series === 0) {
    return 'No series are under the current folder. Downloads in progress will restart.';
  }
  const text = `${plural(impact.series, 'series', 'series')} and ${plural(impact.files, 'file', 'files')} are under the current folder. `
    + 'Stagehand won\'t move them, and downloads in progress will restart.';
  return `${text} Episodes whose files you haven't moved will still show as downloaded.`;
}
