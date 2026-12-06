// The Alpine components the layout uses on every page.
import { Utils } from './utils.js';

/**
 * How long the stream may be down before the marker shows. hx-sse drops and reopens the
 * stream whenever a tab is hidden and shown again, which takes a moment and isn't worth a
 * flash of "Reconnecting".
 */
const markerDelay = 1500;

/**
 * Retry delays for a first connection that never opened, in milliseconds. Once a stream has
 * opened, hx-sse reconnects by itself, with its own backoff, for as long as the page is open.
 */
const firstConnectDelays = [1000, 2000, 5000, 10000, 30000];

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('connectionStatus', () => Utils.$alpine({
    /** Whether the marker shows. */
    lost: false,
    /** @type {number|null} */
    pending: null,
    /** How many times in a row a first connection has failed. */
    failures: 0,

    /**
     * Follows the page's stream through hx-sse's events. They fire on the connection
     * element, which never swaps, so listening there directly is enough.
     */
    init() {
      const live = Utils.required(document.getElementById('live'), '#live');
      live.addEventListener('htmx:sse:after:connection', () => this.connected());
      live.addEventListener('htmx:sse:error', () => this.dropped());
      // Fired before each reconnection attempt as well as before the first connection, and
      // only attempts after the first mean the stream was lost.
      live.addEventListener('htmx:sse:before:connection', (ev) => {
        const detail = /** @type {CustomEvent<{connection?: {attempt?: number}}>} */ (ev).detail;
        if ((detail.connection?.attempt ?? 0) > 0) this.dropped();
      });
      // The stream ended for good, which with unlimited reconnects only happens when
      // something cancelled it. Start it again, unless the element itself went away.
      live.addEventListener('htmx:sse:close', (ev) => {
        const detail = /** @type {CustomEvent<{reason?: string}>} */ (ev).detail;
        if (detail.reason !== 'removed') this.retry(live);
      });
      // A first connection that failed (the server restarting as the page loaded, say) is
      // an ordinary request error, which hx-sse never sees, so it doesn't retry it.
      live.addEventListener('htmx:error', (ev) => {
        if (ev.target === live) this.retry(live);
      });
    },

    /**
     * Called when the stream opens. The server sends every region on connect, so the page
     * is current again from here.
     */
    connected() {
      this.failures = 0;
      if (this.pending !== null) {
        clearTimeout(this.pending);
        this.pending = null;
      }
      this.lost = false;
    },

    /**
     * Called when the stream is lost. The marker waits a moment, so a quick reconnect
     * doesn't flash it.
     */
    dropped() {
      if (this.lost || this.pending !== null) return;
      this.pending = window.setTimeout(() => {
        this.pending = null;
        this.lost = true;
      }, markerDelay);
    },

    /**
     * Asks hx-sse to connect again after a delay that grows with each failure. The
     * connection element's hx-trigger listens for the event.
     *
     * @param {HTMLElement} live
     */
    retry(live) {
      this.dropped();
      const delay = firstConnectDelays[Math.min(this.failures, firstConnectDelays.length - 1)];
      this.failures++;
      window.setTimeout(() => live.dispatchEvent(new Event('stagehand-reconnect')), delay);
    },
  }));
});
