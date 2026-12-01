/*
 * The app shown in another site's frame, as a Trioditis home server's shell shows it. There the
 * browser lets it use a passkey only if the page around it allows that, and never lets it make
 * one or ask to show notifications. So those happen on the app's own page, in a tab of its own,
 * which shares this frame's sign-in and unlocked key (the same site's cookies and storage): what
 * the tab does takes effect here too.
 */

/** Whether `w` is in a frame. A parent the browser won't let it look at counts as one. */
export function isFramed(w: Window): boolean {
  try {
    return w.top !== w.self
  } catch {
    return true
  }
}

export const framed = isFramed(window)

/** Opens `path` of this app on its own page, in a new tab; never another site's. */
export function openOwnPage(path = '/') {
  const origin = window.location.origin
  const url = new URL(path, origin)
  window.open(url.origin === origin ? url.href : `${origin}/`, '_blank', 'noopener')
}
