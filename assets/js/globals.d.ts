// Globals that the vendored libraries define on window, typed for our scripts.
import type { Alpine } from 'alpinejs';

declare global {
  interface Window {
    Alpine: Alpine;
  }
}

export {};
