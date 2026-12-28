// The Alpine components the layout uses on every page.
import { Utils } from './utils.js';
// These register listeners and components of their own when imported.
import './actions.js';
import './downloads.js';
import './versions.js';
import './library.js';
import './add.js';
import './series.js';
import './upcoming.js';
import './picker.js';
import './range.js';
import './settings.js';
import './log.js';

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

/** Where the tab's id is kept, in sessionStorage. */
const tabKey = 'stagehand-tab';

/**
 * The header that carries the tab's id. The server toasts the result of an action only to
 * the tab that took it, by this id.
 */
const tabHeader = 'X-Stagehand-Tab';

/**
 * Returns a new random id. crypto.randomUUID only exists in secure contexts (HTTPS or
 * localhost), and Stagehand is often reached over plain HTTP on the local network, where
 * getRandomValues still works.
 *
 * @returns {string}
 */
function newTabID() {
  if (typeof crypto.randomUUID === 'function') return crypto.randomUUID();
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

/**
 * Returns this tab's id, making one up the first time. It's kept in sessionStorage, which is
 * per tab, so it lasts through navigation and the redirect after adding a series, and a new
 * tab gets a new one. A duplicated tab copies sessionStorage, and with it the id, so the two
 * share each other's toasts. That's accepted: it's rare, and costs only an extra toast.
 * Without sessionStorage the id lasts as long as the page.
 *
 * @returns {string}
 */
function tabID() {
  try {
    let id = sessionStorage.getItem(tabKey);
    if (!id) {
      id = newTabID();
      sessionStorage.setItem(tabKey, id);
    }
    return id;
  } catch (err) {
    console.warn('keeping the tab id:', Utils.errorMessage(err));
    return newTabID();
  }
}

const tab = tabID();

// Every htmx request says which tab made it. That includes the live update stream, which
// hx-sse opens as an htmx request and reopens with the same request options, so the stream
// knows its tab without the id being in its URL.
//
// The stream also skips the browser's HTTP cache. Firefox lets a streaming response that
// hasn't finished hold the cache entry for its URL, and another request for the same URL
// waits behind it, no-store response or not (Mozilla bug 2022146). Two tabs on the same page
// ask for the same stream URL, so the second tab's stream sat for twenty seconds or more,
// and the toasts addressed to it in the meantime were lost. A no-store request never touches
// the cache, so it never waits.
document.addEventListener('htmx:config:request', (ev) => {
  const ctx = /** @type {CustomEvent<{ctx: HtmxRequestContext}>} */ (ev).detail.ctx;
  if (!ctx.request) return;
  ctx.request.headers[tabHeader] = tab;
  if (ctx.sourceElement.id === 'live') ctx.request.cache = 'no-store';
});

document.addEventListener('alpine:init', () => {
  Utils.getAlpine().data('connectionStatus', () => Utils.$alpine({
    /** Whether the marker shows. */
    lost: false,
    /** @type {number|null} */
    pending: null,
    /** How many times in a row a first connection has failed. */
    failures: 0,

    /**
     * Follows the page's stream through hx-sse's events, which bubble from the connection
     * element. They're heard on the document, because the element is replaced when the
     * page's query changes (the Downloads page's range, say), and listeners on the old one
     * would go with it.
     */
    init() {
      /**
       * Runs fn for events from the connection element only.
       *
       * @param {string} type
       * @param {(live: HTMLElement, ev: Event) => void} fn
       */
      const onLive = (type, fn) => {
        document.addEventListener(type, (ev) => {
          const target = ev.target;
          if (target instanceof HTMLElement && target.id === 'live') fn(target, ev);
        });
      };
      /**
       * The stream's connection as hx-sse reports it. It's one object for the stream's whole
       * life, though its abort controller is replaced at each reconnection.
       *
       * @type {{abortController?: {abort: () => void}}|null}
       */
      let connection = null;
      onLive('htmx:sse:after:connection', (_, ev) => {
        connection = /** @type {CustomEvent<{connection?: typeof connection}>} */ (ev).detail.connection ?? null;
        this.connected();
      });
      onLive('htmx:sse:error', () => this.dropped());
      // Fired before each reconnection attempt as well as before the first connection, and
      // only attempts after the first mean the stream was lost.
      onLive('htmx:sse:before:connection', (_, ev) => {
        const detail = /** @type {CustomEvent<{connection?: {attempt?: number}}>} */ (ev).detail;
        if ((detail.connection?.attempt ?? 0) > 0) this.dropped();
      });
      // The stream ended for good, which with unlimited reconnects only happens when
      // something cancelled it. Start it again, unless the element itself went away: htmx
      // cleaning up an element it's replacing says "cleanup", and the replacement connects
      // by itself.
      onLive('htmx:sse:close', (live, ev) => {
        const detail = /** @type {CustomEvent<{reason?: string}>} */ (ev).detail;
        if (detail.reason !== 'removed' && detail.reason !== 'cleanup' && live.isConnected) this.retry(live);
      });
      // Aborting the request, rather than cancelling its reader as hx-sse does, is what makes
      // Firefox close the connection. A cancelled stream stays open there until the server's
      // next write fails (up to a keepalive away), and a new request for the same URL waits
      // behind it, so coming back to a tab showed "Reconnecting" for as long. On leaving the
      // page, Firefox fails the read that's waiting with "Error in input stream", which hx-sse
      // reports as an error. An abort is the one ending it takes for normal, and it reconnects
      // by itself if the page turns out to be staying.
      const abortStream = () => connection?.abortController?.abort();
      // hx-sse's own handler cancels the reader first. It has to, because cancelling the
      // reader of a stream that's already been aborted is a rejected promise nobody handles.
      document.addEventListener('visibilitychange', () => {
        window.setTimeout(() => document.hidden && abortStream(), 0);
      });
      window.addEventListener('beforeunload', abortStream);
      // A first connection that failed (the server restarting as the page loaded, say) is
      // an ordinary request error, which hx-sse never sees, so it doesn't retry it.
      onLive('htmx:error', (live) => {
        if (live.isConnected) this.retry(live);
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
