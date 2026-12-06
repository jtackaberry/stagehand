
// UI utility functions
export const Utils = {

  /**
   * Returns the Alpine global, typed.
   *
   * @returns {import('alpinejs').Alpine}
   */
  getAlpine() {
    return window.Alpine;
  },

  /**
   * Types an Alpine component object so that `this` inside its methods sees both its own
   * fields and Alpine's magics ($el, $refs, $watch and so on). It returns the object
   * unchanged: Alpine adds the magics at runtime, so the cast only tells the type checker
   * what will be there.
   *
   * @template T
   * @param {T & ThisType<T & import('alpinejs').Magics<T>>} component
   * @returns {T & import('alpinejs').Magics<T>}
   */
  $alpine(component) {
    return /** @type {T & import('alpinejs').Magics<T>} */ (component);
  },

  /**
   * Asserts that a value is neither null nor undefined and returns it narrowed.
   * Use where an invariant (e.g. "init() has run", "this element is in the
   * template") guarantees presence, so a violation fails loudly right here
   * instead of as an obscure TypeError later.
   *
   * @template T
   * @param {T} value
   * @param {string} [what] - Description of the value, for the error message.
   * @returns {NonNullable<T>}
   */
  required(value, what = 'value') {
    if (value == null) {
      throw new Error(`Expected ${what} to be present, but it was ${value}`);
    }
    return value;
  },

  /**
   * Extracts a displayable message from a caught value, which may be anything
   * (catch clause variables are `unknown`).
   *
   * @param {unknown} err
   * @returns {string}
   */
  errorMessage(err) {
    return err instanceof Error ? err.message : String(err);
  },

};
