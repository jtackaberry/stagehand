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

/** How long typing in a naming field has to stop before its examples are asked for. */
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
    /** Whether a frame is already waiting to work out the current section. */
    spying: false,

    init() {
      this.spy();
    },

    /**
     * Bolds the link of the section being read in the section list: the last one whose top has
     * passed the middle of the window, so a section counts once it's above the fold. At the
     * bottom of the page it's the last one, which may be too short to ever reach the middle,
     * and above the first it's the first. It runs once a frame at most, since scrolling fires
     * far more often than that.
     */
    spy() {
      if (this.spying) return;
      this.spying = true;
      requestAnimationFrame(() => {
        this.spying = false;
        const sections = Array.from(this.$root.querySelectorAll('section[id]'));
        if (sections.length === 0) return;
        const atBottom = window.innerHeight + window.scrollY >= document.documentElement.scrollHeight - 2;
        let current = sections[0];
        for (const section of sections) {
          if (section.getBoundingClientRect().top <= window.innerHeight / 2) current = section;
        }
        if (atBottom) current = sections[sections.length - 1];
        for (const link of this.$root.querySelectorAll('a[data-section]')) {
          if (link instanceof HTMLElement && link.dataset.section === current.id) link.setAttribute('aria-current', 'location');
          else link.removeAttribute('aria-current');
        }
      });
    },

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
      // Likewise a secret's destination waiting for the secret to be entered again, or a push
      // would put the saved one back while the user types the secret.
      if (!on && t.hasAttribute('data-pending')) return;
      t.toggleAttribute('data-editing', on);
    },
  }));

  // A secret: whether there's one, and a field to replace it with. The field is never given
  // a value, and saves when Enter is pressed or it's left. Empty, leaving it cancels.
  //
  // When the setting saying where the secret goes changes (see destinationField), the field
  // opens to have the secret entered again, and saving it saves the two together through the
  // destination's form. Cancelling then puts the old destination back.
  Utils.getAlpine().data('secretField', () => Utils.$alpine({
    /** Whether the field for the new value shows. */
    open: false,
    /** Whether a save is on its way, so Enter and then leaving the field send one request. */
    saving: false,
    /** Whether a changed destination is waiting for the secret. */
    pending: false,
    /** The id of the form of the destination that's waiting. */
    destination: '',

    /** @returns {HTMLInputElement} */
    field() {
      return /** @type {HTMLInputElement} */ (Utils.required(this.$refs.input, 'the secret field'));
    },

    /** @returns {string} */
    key() {
      return this.field().form?.dataset.key ?? '';
    },

    /** Opens the field, ready to type in. */
    start() {
      this.open = true;
      this.$nextTick(() => this.field().focus());
    },

    /**
     * Saves what's typed, or closes the field if nothing is. Leaving the field for a test
     * button doesn't save it: the test is of what's typed, and that's still the user's to
     * keep or throw away. A field waiting for the secret stays open when left empty, since
     * the destination can't be saved without it.
     *
     * @param {FocusEvent} [ev]
     */
    commit(ev) {
      const input = this.field();
      if (ev?.relatedTarget instanceof Element && ev.relatedTarget.closest('[data-keeps-secret]')) return;
      if (this.saving || !this.open) return;
      if (!input.value) {
        if (!this.pending) this.open = false;
        return;
      }
      if (this.pending) {
        const form = document.getElementById(this.destination);
        const carrier = form?.querySelector(`input[name="secret"]`);
        if (!(form instanceof HTMLFormElement) || !(carrier instanceof HTMLInputElement)) return;
        this.saving = true;
        carrier.value = input.value;
        form.dispatchEvent(new CustomEvent('destination-save'));
        return;
      }
      this.saving = true;
      input.form?.dispatchEvent(new CustomEvent('secret-save'));
    },

    /** Closes the field without saving, and puts back a destination waiting for it. */
    cancel() {
      if (this.pending) {
        window.dispatchEvent(new CustomEvent('secret-reenter-cancel', { detail: { key: this.key() } }));
      }
      this.close();
    },

    /** Empties and closes the field. */
    close() {
      const input = this.field();
      input.value = '';
      input.removeAttribute('data-editing');
      this.saving = false;
      this.open = false;
      this.pending = false;
      this.destination = '';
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
      if (status >= 200 && status < 300) this.close();
    },

    /**
     * A destination of this secret changed, and waits for the secret to be entered again.
     *
     * @param {Event} ev
     */
    reenter(ev) {
      const detail = /** @type {CustomEvent<{key: string, destination: string}>} */ (ev).detail;
      if (detail.key !== this.key()) return;
      this.destination = detail.destination;
      this.pending = true;
      this.open = true;
    },

    /**
     * The destination waiting for this secret no longer is: it was saved with the secret, or
     * put back as it was. A refused save leaves the field open with what was typed.
     *
     * @param {Event} ev
     */
    reentered(ev) {
      const detail = /** @type {CustomEvent<{key: string, ok: boolean}>} */ (ev).detail;
      if (detail.key !== this.key() || !this.pending) return;
      this.saving = false;
      if (detail.ok) this.close();
    },
  }));

  // A setting saying where a secret is sent, such as the mail server. While a secret is
  // stored, a new value doesn't save on its own, since the server refuses to send a stored
  // secret anywhere new unless it's entered again. The change is held instead (the input's
  // change event is stopped before it reaches the form's hx-trigger), and the secret's field
  // opens to ask for it. Saving that sends both from this form: the secret goes in the hidden
  // field, which is emptied again once the save is answered.
  Utils.getAlpine().data('destinationField', () => Utils.$alpine({
    /** Whether a new value is waiting for the secret. */
    pending: false,

    /** @returns {HTMLInputElement} */
    field() {
      return /** @type {HTMLInputElement} */ (Utils.required(this.$refs.input, 'the destination field'));
    },

    /** @returns {HTMLInputElement} */
    carrier() {
      return /** @type {HTMLInputElement} */ (Utils.required(this.$refs.secret, 'the secret carrier'));
    },

    /**
     * Whether the field says the same as what's saved, as the server judges it.
     *
     * @returns {boolean}
     */
    unchanged() {
      const norm = (/** @type {string} */ v) => v.trim().toLowerCase();
      return norm(this.field().value) === norm(this.$root.dataset.saved ?? '');
    },

    /**
     * The field was changed. With a secret stored, a new value is held for the secret, and
     * the old one typed back lets the secret's field go.
     *
     * @param {Event} ev
     */
    hold(ev) {
      if (!this.$root.hasAttribute('data-secret-set')) return;
      if (this.unchanged() && !this.pending) return;
      ev.stopPropagation();
      if (this.unchanged()) {
        this.release();
        this.announce(true);
        return;
      }
      this.pending = true;
      const input = this.field();
      input.setAttribute('data-pending', '');
      input.setAttribute('data-editing', '');
      window.dispatchEvent(new CustomEvent('secret-reenter', {
        detail: { key: this.$root.dataset.secret ?? '', destination: this.$root.id },
      }));
    },

    /** Stops holding the field. */
    release() {
      this.pending = false;
      const input = this.field();
      input.removeAttribute('data-pending');
      input.removeAttribute('data-editing');
    },

    /**
     * Tells the secret's field how the wait ended.
     *
     * @param {boolean} ok
     */
    announce(ok) {
      window.dispatchEvent(new CustomEvent('secret-reenter-done', {
        detail: { key: this.$root.dataset.secret ?? '', ok },
      }));
    },

    /**
     * The secret's field was cancelled, so the saved value goes back in.
     *
     * @param {Event} ev
     */
    revert(ev) {
      const detail = /** @type {CustomEvent<{key: string}>} */ (ev).detail;
      if (detail.key !== this.$root.dataset.secret || !this.pending) return;
      this.field().value = this.$root.dataset.saved ?? '';
      this.release();
    },

    /**
     * A save was answered. The secret never stays in the page. Saved with the secret, the wait
     * is over, and refused, the secret's field stays open with what was typed.
     *
     * @param {Event} ev
     */
    saved(ev) {
      const detail = /** @type {CustomEvent<{ctx?: HtmxRequestContext}>} */ (ev).detail;
      const carried = this.carrier().value !== '';
      this.carrier().value = '';
      if (!this.pending || !carried) return;
      const status = detail.ctx?.response?.status ?? 0;
      const ok = status >= 200 && status < 300;
      if (ok) this.release();
      this.announce(ok);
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

  // The naming settings' examples, shown once under the fields. They follow what's typed in
  // any of the fields, once the typing has paused: the values of every naming field as they
  // stand go to the server, unsaved or not, and its answer replaces the examples and says what's
  // wrong with a template, if anything. The fields hear when the answer is in, as a
  // naming-previewed event on the window.
  Utils.getAlpine().data('namingExamples', () => Utils.$alpine({
    /** @type {number|null} */
    timer: null,
    /** How many previews have been asked for, so only the last one's answer counts. */
    asked: 0,

    /** Asks for the examples after a pause in the typing. */
    schedule() {
      if (this.timer !== null) window.clearTimeout(this.timer);
      this.timer = window.setTimeout(() => {
        this.timer = null;
        void this.preview();
      }, previewWait);
    },

    /** Asks for the examples for what's in the fields now. */
    async preview() {
      const n = ++this.asked;
      const url = this.$root.dataset.url;
      if (!url) return;
      /** @type {Record<string, string>} */
      const values = {};
      for (const form of this.$root.querySelectorAll('form[data-key^="naming."]')) {
        if (!(form instanceof HTMLFormElement)) continue;
        // The last value sent, as the server takes it: a switch sends false ahead of true.
        const sent = new FormData(form).getAll('value');
        if (sent.length > 0) values[form.dataset.key ?? ''] = String(sent[sent.length - 1]);
      }
      try {
        // No source element: one inside a form would send that form's own fields along.
        await htmx.ajax('POST', url, { values, swap: 'none' });
      } catch (err) {
        console.warn('previewing the naming:', Utils.errorMessage(err));
      }
      if (n === this.asked) window.dispatchEvent(new CustomEvent('naming-previewed'));
    },
  }));

  // A naming template. Save is off until there's a change, the examples for it are in, and its
  // template isn't the one they say is broken. The server says the same when it's saved, so
  // this is only to keep it from being tried.
  Utils.getAlpine().data('templateField', () => Utils.$alpine({
    /** Whether Save is on. */
    canSave: false,
    /** Whether the examples for what's typed haven't come back. */
    waiting: false,

    /** @returns {HTMLInputElement} */
    field() {
      return /** @type {HTMLInputElement} */ (Utils.required(this.$refs.input, 'the template field'));
    },

    /** Whether the field has something other than what's saved. */
    changed() {
      return this.field().value !== (this.$root.dataset.saved ?? '');
    },

    /** The field was typed in. */
    typed() {
      this.waiting = this.changed();
      this.settle();
    },

    /**
     * Takes the page as it is. A preview having arrived means what was typed has been answered.
     *
     * @param {boolean} [arrived]
     */
    settle(arrived = false) {
      if (arrived) this.waiting = false;
      const broken = this.$root.querySelector('[data-preview-error]') !== null;
      this.canSave = this.changed() && !broken && !this.waiting;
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
