import { describe, expect, it, vi } from 'vitest'

// framed.ts reads `window` when it loads: a page on its own, here.
const page = { location: { origin: 'https://chat.example.com' }, open: vi.fn() } as unknown as Window & {
  open: ReturnType<typeof vi.fn>
}
Object.assign(page, { top: page, self: page })
vi.stubGlobal('window', page)
const { framed, isFramed, openOwnPage } = await import('../src/lib/framed.ts')

describe('the app in a frame', () => {
  it('is on its own page when it is the top window', () => {
    expect(framed).toBe(false)
    expect(isFramed(page)).toBe(false)
  })

  it('is framed when another window is on top, even one it may not look at', () => {
    const inner = { self: {} as Window, top: {} as Window } as Window
    expect(isFramed(inner)).toBe(true)
    const guarded = {
      self: {} as Window,
      get top(): Window {
        throw new DOMException('Blocked a frame from accessing a cross-origin frame.', 'SecurityError')
      },
    } as Window
    expect(isFramed(guarded)).toBe(true)
  })

  it('opens what a frame can’t do on the app’s own origin, in a new tab, without a way back to the frame', () => {
    openOwnPage('/?settings=keys')
    expect(page.open).toHaveBeenCalledWith('https://chat.example.com/?settings=keys', '_blank', 'noopener')
    // A path that names another site still stays on this one.
    openOwnPage('//evil.example/x')
    expect(page.open).toHaveBeenLastCalledWith('https://chat.example.com/', '_blank', 'noopener')
  })
})
