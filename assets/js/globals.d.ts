// Globals that the vendored libraries define on window, typed for our scripts. Only what our
// scripts use is declared.
import type { Alpine } from 'alpinejs';

declare global {
  /** The part of htmx 4's request context our listeners read. */
  interface HtmxRequestContext {
    sourceElement: Element;
    /** The response body, once it has arrived. */
    text?: string;
    response?: { status: number; headers: Headers };
    /** The request as it will be sent, which htmx:config:request may still change. */
    request?: { headers: Record<string, string>; cache?: RequestCache };
  }

  interface HtmxAjaxOptions {
    /** Form values to send. */
    values?: Record<string, string>;
    swap?: string;
    source?: Element | string;
  }

  interface Htmx {
    config: {
      /** A selector: elements matching it are left as they are by a morph. */
      morphSkip: string;
      /** A selector: elements matching it keep their children through a morph. */
      morphSkipChildren: string;
      /** Attribute name prefixes a morph leaves alone. */
      morphIgnore: string[];
    };
    ajax(verb: string, path: string, options?: HtmxAjaxOptions): Promise<void>;
    /** Adds hooks to htmx's internals, named for the events they run on (with _ for :). */
    registerExtension(name: string, extension: HtmxExtension): void;
  }

  /** One part of a swap: what it goes into, and how. */
  interface HtmxSwapTask {
    swapSpec: { style: string };
    target: Element | string | null;
  }

  /** The extension hooks our scripts use. */
  interface HtmxExtension {
    /** Before a swap's tasks run, each a target and how it's swapped. */
    htmx_before_swap?: (elt: Element, detail: { tasks: HtmxSwapTask[] }) => void;
    /** After a swap is done, every morph in it included. */
    htmx_after_swap?: (elt: Element, detail: object) => void;
  }

  /** The detail of htmx 4's htmx:confirm event. */
  interface HtmxConfirmDetail {
    ctx: HtmxRequestContext;
    issueRequest(): void;
    dropRequest(): void;
  }

  /** SortableJS, as much as we use of it. */
  interface SortableEvent extends Event {
    item: HTMLElement;
    oldIndex?: number;
    newIndex?: number;
  }

  interface SortableOptions {
    handle?: string;
    animation?: number;
    ghostClass?: string;
    chosenClass?: string;
    onStart?: (ev: SortableEvent) => void;
    onEnd?: (ev: SortableEvent) => void;
  }

  interface SortableInstance {
    destroy(): void;
  }

  interface SortableStatic {
    create(el: HTMLElement, options: SortableOptions): SortableInstance;
    get(el: HTMLElement): SortableInstance | undefined;
  }

  /** The toast options shadcn-templ's toast manager takes. */
  interface TemplToastOptions {
    title?: string;
    description?: string;
    type?: 'success' | 'error' | 'warning' | 'info';
    /** Milliseconds, or below zero to stay until dismissed. */
    timeout?: number;
  }

  /** The shadcn-templ component scripts' globals. */
  interface Templ {
    dialog: {
      open(target: string | Element, trigger?: Element | null): void;
      close(target: string | Element): void;
      isOpen(target: string | Element): boolean;
    };
    drawer: {
      open(target: string | Element): void;
      close(target: string | Element): void;
      isOpen(target: string | Element): boolean;
    };
    toast: {
      add(options: TemplToastOptions): string;
    };
  }

  interface Window {
    Alpine: Alpine;
    templ: Templ;
  }

  const htmx: Htmx;
  const Sortable: SortableStatic;
}

export {};
