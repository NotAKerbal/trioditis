import { api } from '@trioditis/backend/api'
import {
  decodeRecoveryKey,
  generateRecoveryKey,
  newPasswordParams,
  passkeyPrfSalt,
  passwordKey,
  ready,
  SealError,
  toBase64Url,
  unwrapIdentityKey,
  wrapIdentityKey,
  type RecoveryKey,
} from '@trioditis/crypto'
import { Button } from '@trioditis/ui/button'
import { Checkbox } from '@trioditis/ui/checkbox'
import { Dialog, DialogContent, DialogTitle } from '@trioditis/ui/dialog'
import { Input } from '@trioditis/ui/input'
import { Segmented, SegmentedItem } from '@trioditis/ui/segmented'
import { Switch } from '@trioditis/ui/switch'
import { toast } from '@trioditis/ui/toast'
import { cn } from '@trioditis/ui/lib/utils'
import { convexQuery } from '@convex-dev/react-query'
import { useQuery } from '@tanstack/react-query'
import { useAction, useMutation } from 'convex/react'
import {
  Activity,
  ArrowLeft,
  Bell,
  Bot,
  Contact,
  Eye,
  KeyRound,
  Network as NetworkIcon,
  Plug,
  Plus,
  RefreshCw,
  Users,
} from 'lucide-react'
import { useEffect, useRef, useState, type RefObject } from 'react'
import { useSidebarLayout } from '~/data/chats.ts'
import { authClient, derivedAuthPassword } from '~/lib/auth-client.ts'
import { passkeysUnavailable } from '~/lib/desktop.ts'
import { framed } from '~/lib/framed.ts'
import { OwnPageButton } from '~/features/auth/own-page.tsx'
import { errorMessage, sessionChanged } from '~/lib/errors.ts'
import {
  addPasskey,
  evaluatePasskeys,
  NoPrf,
  PasskeyCancelled,
  passkeyBackup,
  type PasskeyBackup,
  type PrfResult,
} from '~/lib/passkeys.ts'
import { setPref, usePrefs } from '~/lib/prefs.ts'
import { proveKey } from '~/lib/proof.ts'
import { backupFields, passwordFields, removePasskeyFields } from '@trioditis/backend/proofFields'
import { useSession } from '~/lib/session.tsx'
import { Accounts } from './accounts-section.tsx'
import { Agents } from './agents-section.tsx'
import type { Login } from './connect-list.tsx'
import { Contacts } from './contacts-section.tsx'
import { Group, Heading, Setting } from './layout.tsx'
import { ServerHealth } from './health-section.tsx'
import { Members } from './members-section.tsx'
import { Networks } from './networks.tsx'
import { Notifications } from './notifications.tsx'
import { Updates } from './updates.tsx'

/** Puts focus back on a control once it's rendered again: an opener a form or reveal replaced. */
const refocus = (ref: RefObject<HTMLElement | null>) => requestAnimationFrame(() => ref.current?.focus())

// Everyone's own settings, then the server's, which only admins see, under their own heading in
// the same list so each is one click away.
export const SETTINGS_SECTIONS = [
  { id: 'appearance', name: 'Appearance', icon: <Eye /> },
  { id: 'notifications', name: 'Notifications', icon: <Bell /> },
  { id: 'accounts', name: 'Accounts', icon: <Plug /> },
  { id: 'keys', name: 'Keys and devices', icon: <KeyRound /> },
  { id: 'agents', name: 'Agents', icon: <Bot /> },
  { id: 'networks', name: 'Networks', icon: <NetworkIcon />, admin: true },
  { id: 'members', name: 'Members', icon: <Users />, admin: true },
  { id: 'contacts', name: 'Contacts', icon: <Contact />, admin: true },
  { id: 'updates', name: 'Updates', icon: <RefreshCw />, admin: true },
  { id: 'health', name: 'Server health', icon: <Activity />, admin: true },
] as const
export type SettingsSection = (typeof SETTINGS_SECTIONS)[number]['id']
const isAdminSection = (s: (typeof SETTINGS_SECTIONS)[number]) => 'admin' in s

/** The settings panel. The gear and the account menu open it; its section is in the URL. */
export function SettingsDialog({
  section,
  connect,
  list,
  start,
  onStarted,
  returnFocus,
  onSectionChange,
}: {
  section: SettingsSection | undefined
  /** Opened to connect a network: Accounts shows the networks at once. */
  connect: boolean
  /** A phone shows the list of sections rather than the section. A wider window shows both. */
  list: boolean
  /** A login chosen in the first-run guide, for Accounts to start; `onStarted` once it has. */
  start: Login | null
  onStarted: () => void
  /**
   * Where focus goes when the dialog closes, if somewhere. Opened from the URL, the dialog has no
   * trigger of its own to give it back to.
   */
  returnFocus?: () => HTMLElement | null
  onSectionChange: (s: SettingsSection | undefined, how?: 'list') => void
}) {
  return (
    <Dialog open={!!section} onOpenChange={(open) => !open && onSectionChange(undefined)}>
      {/* A phone has no room for the list beside a section, nor around a window: it takes the
          whole screen and shows the list or the section. */}
      <DialogContent
        className="flex h-[620px] w-[min(900px,calc(100vw-32px))] max-md:top-0 max-md:left-0 max-md:h-dvh max-md:max-h-none max-md:w-full max-md:translate-x-0 max-md:translate-y-0 max-md:rounded-none"
        aria-describedby={undefined}
        onCloseAutoFocus={(e) => {
          const to = returnFocus?.()
          if (!to) return
          e.preventDefault()
          to.focus()
        }}
      >
        <Panel
          section={section}
          connect={connect}
          list={list}
          start={start}
          onStarted={onStarted}
          onSectionChange={onSectionChange}
        />
      </DialogContent>
    </Dialog>
  )
}

/** What the open dialog shows. */
function Panel({
  section,
  connect,
  list,
  start,
  onStarted,
  onSectionChange,
}: {
  section: SettingsSection | undefined
  connect: boolean
  list: boolean
  start: Login | null
  onStarted: () => void
  onSectionChange: (s: SettingsSection, how?: 'list') => void
}) {
  const session = useSession()
  const isAdmin = session.role === 'admin'
  const own = SETTINGS_SECTIONS.filter((s) => !isAdminSection(s))
  const server = isAdmin ? SETTINGS_SECTIONS.filter(isAdminSection) : []
  // A member who opens an admin section (an old link, say) gets their own settings instead.
  const current = [...own, ...server].find((s) => s.id === section) ?? own[0]!
  const currentItem = useRef<HTMLButtonElement>(null)
  const back = useRef<HTMLButtonElement>(null)
  /**
   * On a phone the list and the section take turns on screen: once the control that had focus has
   * gone with the one now hidden (or focus has dropped to the page), focus moves to the one shown.
   */
  const follow = (to: RefObject<HTMLElement | null>) =>
    requestAnimationFrame(() => {
      const focused = document.activeElement
      const lost = !(focused instanceof HTMLElement) || focused === document.body || !focused.checkVisibility()
      if (lost && to.current?.checkVisibility()) to.current.focus()
    })
  // Opened at the list on a section further down it (the account menu's Admin settings opens
  // Members), the list starts there rather than at the top, where a short screen would hide it.
  // Once, after the dialog has put focus on its first control.
  useEffect(() => {
    const frame = requestAnimationFrame(() => {
      const open = currentItem.current
      if (!list || !open?.checkVisibility()) return
      open.scrollIntoView({ block: 'nearest' })
      open.focus()
    })
    return () => cancelAnimationFrame(frame)
  }, [])
  const item = (s: (typeof SETTINGS_SECTIONS)[number]) => (
    <Button
      variant="bare"
      key={s.id}
      ref={s.id === current.id ? currentItem : undefined}
      type="button"
      aria-current={s.id === current.id ? 'page' : undefined}
      onClick={() => {
        // Choosing the open section again changes nothing, so a list it opened stays as it is;
        // on a phone it shows that section.
        if (s.id === current.id && !list) return
        onSectionChange(s.id)
        follow(back)
      }}
      className={cn(
        'flex h-[34px] shrink-0 items-center gap-2.5 rounded-md px-2.5 text-left font-medium text-muted-foreground hover:bg-rail-hover hover:text-foreground max-md:h-11 [&_svg]:size-4',
        s.id === current.id &&
          'bg-surface font-semibold text-foreground shadow-[0_0_0_1px_var(--border),var(--elevation-sm)] max-md:bg-transparent max-md:font-medium max-md:shadow-none',
      )}
    >
      {s.icon}
      {s.name}
    </Button>
  )
  return (
    <>
      <nav
        className={cn(
          'w-[220px] shrink-0 flex-col gap-0.5 border-r border-border bg-rail overflow-y-auto px-2.5 py-[18px] max-md:w-full max-md:border-r-0 md:flex',
          list ? 'flex' : 'hidden',
        )}
        aria-label="Settings sections"
      >
        <DialogTitle className="mx-2 mb-3.5 text-md">Settings</DialogTitle>
        {own.map(item)}
        {server.length ? (
          <div role="group" aria-labelledby="settings-admin" className="mt-4 flex shrink-0 flex-col gap-0.5">
            <h3
              id="settings-admin"
              className="mx-2.5 mb-1.5 text-xs font-semibold tracking-[0.06em] text-subtle-foreground uppercase"
            >
              Admin
            </h3>
            {server.map(item)}
          </div>
        ) : null}
      </nav>
      <div
        className={cn(
          // Isolated, so the phone's header stacks under the window's close button, not over it; its
          // scroll padding keeps a focused control from scrolling under that header.
          'relative isolate min-w-0 flex-1 overflow-y-auto px-7 pt-14 pb-7 max-md:scroll-pt-14 max-md:px-4',
          list && 'max-md:hidden',
        )}
      >
        {/* On a phone the list isn't beside the section, so the section names itself. It stays at
            the top while the section scrolls, so the way back is always in reach. */}
        <div className="sticky -top-14 z-10 -mx-4 -mt-14 flex h-14 items-start gap-1 bg-surface pt-4 pr-14 pl-2 md:hidden">
          <Button
            ref={back}
            variant="ghost"
            size="icon"
            aria-label="Settings"
            onClick={() => {
              onSectionChange(current.id, 'list')
              follow(currentItem)
            }}
          >
            <ArrowLeft className="size-[18px]" />
          </Button>
          <span className="truncate leading-(--control-md) font-semibold" aria-hidden>
            {current.name}
          </span>
        </div>
        {current.id === 'appearance' ? (
          <Appearance />
        ) : current.id === 'notifications' ? (
          <Notifications />
        ) : current.id === 'accounts' ? (
          <Accounts
            connect={connect}
            start={start}
            onStarted={onStarted}
            onInstall={() => {
              onSectionChange('networks')
              follow(back)
            }}
          />
        ) : current.id === 'agents' ? (
          <Agents />
        ) : current.id === 'networks' ? (
          <Networks />
        ) : current.id === 'members' ? (
          <Members />
        ) : current.id === 'contacts' ? (
          <Contacts />
        ) : current.id === 'updates' ? (
          <Updates />
        ) : current.id === 'health' ? (
          <ServerHealth />
        ) : (
          <Keys />
        )}
      </div>
    </>
  )
}

function Appearance() {
  const prefs = usePrefs()
  const [layout, setLayout] = useSidebarLayout()
  const options = [
    // The drawings show what each layout does; `about` says it for screen readers, which skip them.
    {
      id: 'simple' as const,
      name: 'Simple',
      about: 'Every chat in one list, newest first.',
      drawing: <MiniSimple />,
    },
    {
      id: 'focused' as const,
      name: 'Focused',
      about: 'Unread on top; read, snoozed, scheduled and archived chats fold away.',
      drawing: <MiniFocused />,
    },
  ]
  return (
    <>
      <Heading title="Appearance" />
      <Group>
        <Setting title="Theme">
          <Segmented
            value={prefs.theme}
            onValueChange={(v) => setPref('theme', v as 'system' | 'light' | 'dark')}
            className="w-[240px]"
            aria-label="Theme"
          >
            <SegmentedItem value="system">System</SegmentedItem>
            <SegmentedItem value="light">Light</SegmentedItem>
            <SegmentedItem value="dark">Dark</SegmentedItem>
          </Segmented>
        </Setting>
      </Group>
      <Group title="Chat list">
        <Setting
          title="Layout"
          below={
            <div className="grid grid-cols-2 gap-3" role="radiogroup" aria-label="Sidebar layout">
              {options.map((o) => (
                <Button
                  variant="bare"
                  key={o.id}
                  type="button"
                  role="radio"
                  aria-checked={layout === o.id}
                  onClick={() => setLayout(o.id)}
                  className={cn(
                    'grid gap-1.5 rounded-xl p-3 text-left shadow-[0_0_0_1px_var(--border)] hover:bg-surface-2',
                    layout === o.id && 'bg-primary-soft shadow-[0_0_0_2px_var(--accent-ring)] hover:bg-primary-soft',
                  )}
                >
                  {o.drawing}
                  <span className={cn('font-bold', layout === o.id && 'text-primary-ink')}>{o.name}</span>
                  <span className="sr-only">{o.about}</span>
                </Button>
              ))}
            </div>
          }
        />
        <Setting title="Message previews">
          <Switch
            checked={prefs.previews}
            onCheckedChange={(v) => setPref('previews', v)}
            aria-label="Message previews"
          />
        </Setting>
        <Setting title="Network badges">
          <Switch
            checked={prefs.networkBadges}
            onCheckedChange={(v) => setPref('networkBadges', v)}
            aria-label="Network badges"
          />
        </Setting>
      </Group>
    </>
  )
}

function MiniRow({ unread }: { unread?: boolean }) {
  return (
    <div className="flex h-[13px] shrink-0 items-center gap-1 rounded-[4px] bg-surface px-1.5 shadow-[0_0_0_1px_var(--border)]">
      <i className={cn('size-1.5 shrink-0 rounded-full', unread ? 'bg-primary' : 'bg-border-strong')} />
      <em className={cn('h-[3px] flex-1 rounded-sm', unread ? 'bg-subtle-foreground' : 'bg-border')} />
    </div>
  )
}
function MiniDivider({ label }: { label: string }) {
  return (
    <div className="mx-0.5 flex h-2.5 shrink-0 items-center gap-1 text-[7.5px] font-semibold text-subtle-foreground after:h-px after:flex-1 after:bg-border-strong">
      {label}
    </div>
  )
}
function MiniFocused() {
  return (
    <div
      className="flex h-32 flex-col gap-1 overflow-hidden rounded-lg bg-rail p-2 shadow-[inset_0_0_0_1px_var(--border)]"
      aria-hidden
    >
      <div className="mx-0.5 text-[7.5px] font-bold tracking-[0.06em] text-subtle-foreground">UNREAD</div>
      <MiniRow unread />
      <MiniRow unread />
      <MiniRow unread />
      <MiniDivider label="Read" />
      <MiniDivider label="Snoozed" />
      <MiniDivider label="Scheduled" />
      <MiniDivider label="Archived" />
    </div>
  )
}
function MiniSimple() {
  return (
    <div
      className="flex h-32 flex-col gap-1 overflow-hidden rounded-lg bg-rail p-2 shadow-[inset_0_0_0_1px_var(--border)]"
      aria-hidden
    >
      <MiniRow unread />
      <MiniRow unread />
      <MiniRow />
      <MiniRow unread />
      <MiniRow />
      <MiniRow />
      <MiniRow />
    </div>
  )
}

function Keys() {
  const session = useSession()
  const { data: auth } = authClient.useSession()
  const { data: identity } = useQuery(convexQuery(api.keys.identity, {}))
  const putBackup = useMutation(api.keys.putBackup)
  const changePasswordAction = useAction(api.account.changePassword)
  const [recovery, setRecovery] = useState<RecoveryKey | null>(null)
  const [saved, setSaved] = useState(false)
  const [current, setCurrent] = useState('')
  const [next, setNext] = useState('')
  const [busy, setBusy] = useState<'recovery' | 'password' | null>(null)
  // The key's details and the password form stay closed until asked for.
  const [showKey, setShowKey] = useState(false)
  const [changing, setChanging] = useState(false)
  const recoveryOpener = useRef<HTMLButtonElement>(null)
  const passwordOpener = useRef<HTMLButtonElement>(null)
  // Replacing a backup names the revision it replaces, so two devices can't overwrite each other.
  const revisionOf = (kind: 'password' | 'recovery') => identity?.backups.find((b) => b.kind === kind)?.revision ?? 0

  async function saveRecovery() {
    if (!recovery) return
    setBusy('recovery')
    try {
      const context = { userId: session.userId, kid: session.kid, kind: 'recovery' } as const
      const wrap = wrapIdentityKey(session.keyPair.privateKey, recovery.bytes, context)
      // Open it again from the text the person saved, as makeKeySetup does: the server can't
      // check a wrap, and one that doesn't open would leave them without a recovery key.
      unwrapIdentityKey(wrap, decodeRecoveryKey(recovery.text), context, session.keyPair.publicKey)
      const args = { kind: 'recovery' as const, ...wrap, expectedRevision: revisionOf('recovery') }
      await putBackup({
        ...args,
        proof: await proveKey(session.keyPair, session, 'backup', backupFields(args)),
        sessionId: session.sessionId,
      })
      toast('Your new recovery key is saved. The old one no longer works.')
      setRecovery(null)
      setSaved(false)
      refocus(recoveryOpener)
    } catch (e) {
      // This page's session isn't the browser's any more: start again as whoever's signed in.
      if (sessionChanged(e)) return window.location.reload()
      toast(
        e instanceof SealError
          ? 'The new recovery key didn’t check out on this device, so nothing changed. Try again.'
          : errorMessage(e, 'The new recovery key couldn’t be saved.'),
      )
    }
    setBusy(null)
  }

  /** One action changes the sign-in password and re-wraps the key backup (client-api.md, Changing the password). */
  async function changePassword(e: React.FormEvent) {
    e.preventDefault()
    const email = auth?.user.email
    if (!email) return
    setBusy('password')
    try {
      const currentAuthPassword = await derivedAuthPassword(current, email)
      const newAuthPassword = await derivedAuthPassword(next, email)
      // A fresh salt, and work factors never below the backup being replaced: the server refuses
      // weaker ones, and an account may have been set up with stronger.
      const fresh = newPasswordParams()
      const old = identity?.backups.find((b) => b.kind === 'password')?.params
      const params = {
        ...fresh,
        opslimit: Math.max(fresh.opslimit, old?.opslimit ?? 0),
        memlimit: Math.max(fresh.memlimit, old?.memlimit ?? 0),
      }
      const context = { userId: session.userId, kid: session.kid, kind: 'password' } as const
      const wrappingKey = passwordKey(next, params)
      const wrap = wrapIdentityKey(session.keyPair.privateKey, wrappingKey, context)
      // Opened again, as makeKeyBackup does: it throws a SealError unless it gives back this key.
      unwrapIdentityKey(wrap, wrappingKey, context, session.keyPair.publicKey)
      const newWrap = { ...wrap, params }
      // It returns the backup's new revision; keys.identity brings it here as well.
      const expectedRevision = revisionOf('password')
      await changePasswordAction({
        currentAuthPassword,
        newAuthPassword,
        newWrap,
        proof: await proveKey(session.keyPair, session, 'password', passwordFields({ ...newWrap, expectedRevision })),
        expectedRevision,
        sessionId: session.sessionId,
      })
      toast('Password changed.')
      setCurrent('')
      setNext('')
      setChanging(false)
      refocus(passwordOpener)
    } catch (err) {
      if (sessionChanged(err)) return window.location.reload()
      // The backend's sentence says exactly what state things are in (another device changed
      // it first, or there's no password to change); show it as it is.
      toast(
        err instanceof SealError
          ? 'Your key’s new backup didn’t check out on this device, so nothing changed. Try again.'
          : errorMessage(err, 'Your password couldn’t be changed.'),
      )
    }
    setBusy(null)
  }

  return (
    <>
      <Heading title="Keys and devices" />
      <Group title="Encryption">
        <Setting
          title="Your key"
          below={
            showKey ? (
              <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
                <dt className="text-muted-foreground">Key ID</dt>
                <dd className="font-mono break-all">{session.kid}</dd>
                <dt className="text-muted-foreground">Public key</dt>
                <dd className="font-mono break-all">{toBase64Url(session.keyPair.publicKey)}</dd>
              </dl>
            ) : null
          }
        >
          <Button size="sm" aria-expanded={showKey} onClick={() => setShowKey(!showKey)}>
            {showKey ? 'Hide' : 'Show'}
          </Button>
        </Setting>
        <Setting
          title="Recovery key"
          about="A new one replaces the old."
          below={
            recovery ? (
              <>
                <div className="mb-2 rounded-md bg-surface-2 p-3 text-center font-mono text-base tracking-wide break-all">
                  {recovery.text}
                </div>
                <label className="mb-3 flex items-center gap-2.5 text-sm">
                  {/* Focus lands here when the key opens: saving it is the next step. */}
                  <Checkbox autoFocus checked={saved} onCheckedChange={(checked) => setSaved(checked === true)} />
                  I’ve saved this recovery key somewhere safe.
                </label>
                <div className="flex gap-2">
                  <Button variant="primary" disabled={!saved} loading={busy === 'recovery'} onClick={saveRecovery}>
                    Use this recovery key
                  </Button>
                  <Button
                    variant="ghost"
                    onClick={() => {
                      setRecovery(null)
                      refocus(recoveryOpener)
                    }}
                  >
                    Cancel
                  </Button>
                </div>
              </>
            ) : null
          }
        >
          {recovery ? null : (
            <Button
              ref={recoveryOpener}
              size="sm"
              onClick={() => {
                setRecovery(generateRecoveryKey())
                setSaved(false)
              }}
            >
              Make a new one
            </Button>
          )}
        </Setting>
      </Group>
      <Group title="Sign-in">
        <Setting
          title="Password"
          below={
            changing ? (
              <form className="grid max-w-[360px] gap-2" onSubmit={changePassword}>
                <Input
                  type="password"
                  autoComplete="current-password"
                  placeholder="Current password"
                  required
                  autoFocus
                  value={current}
                  onChange={(e) => setCurrent(e.target.value)}
                  aria-label="Current password"
                />
                <Input
                  type="password"
                  autoComplete="new-password"
                  placeholder="New password, at least 12 characters"
                  minLength={12}
                  required
                  value={next}
                  onChange={(e) => setNext(e.target.value)}
                  aria-label="New password"
                />
                <div className="flex gap-2">
                  <Button type="submit" variant="primary" loading={busy === 'password'}>
                    {busy === 'password' ? 'Changing…' : 'Change password'}
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    disabled={busy === 'password'}
                    onClick={() => {
                      setChanging(false)
                      setCurrent('')
                      setNext('')
                      refocus(passwordOpener)
                    }}
                  >
                    Cancel
                  </Button>
                </div>
              </form>
            ) : null
          }
        >
          {changing ? null : (
            <Button ref={passwordOpener} size="sm" onClick={() => setChanging(true)}>
              Change
            </Button>
          )}
        </Setting>
        <Passkeys backups={identity?.backups} />
      </Group>
    </>
  )
}

/**
 * The person's passkeys: each signs in, and one with a passkey backup also unlocks the key on a
 * new device (lib/passkeys.ts). A backup is made from the passkey's PRF output, which the
 * authenticator gives when the passkey is added, or else the next time it's used.
 */
function Passkeys({ backups }: { backups: PasskeyBackup[] | undefined }) {
  const session = useSession()
  const putBackup = useMutation(api.keys.putBackup)
  const removePasskey = useMutation(api.keys.removePasskey)
  // Read for the page's own session, so another tab's sign-in never shows its passkeys here.
  const passkeys = useQuery(convexQuery(api.keys.passkeys, { sessionId: session.sessionId }))
  const [busy, setBusy] = useState<string | null>(null)
  const [confirming, setConfirming] = useState<string | null>(null)
  // This key's passkey backups, by credential. One for an older key no longer opens anything.
  const backupOf = new Map(
    (backups ?? [])
      .filter((b) => b.kind === 'passkey' && b.kid === session.kid && b.credentialId)
      .map((b) => [b.credentialId!, b]),
  )
  const registered = new Set((passkeys.data ?? []).map((p) => p.credentialId))
  // A backup whose passkey no longer signs in (removed elsewhere) still opens the key with it.
  const unlockOnly = [...backupOf.keys()].filter((id) => passkeys.data && !registered.has(id))

  /** Wraps the key with a passkey's PRF output and stores it as that passkey's backup. */
  async function saveBackup(prf: PrfResult) {
    const backup = await passkeyBackup(session.userId, session.kid, session.keyPair, prf)
    // Replacing names the revision it replaces, 0 for a new one (client-api.md, Keys).
    const args = { ...backup, expectedRevision: backupOf.get(prf.credentialId)?.revision ?? 0 }
    await putBackup({
      ...args,
      proof: await proveKey(session.keyPair, session, 'backup', backupFields(args)),
      sessionId: session.sessionId,
    })
  }

  /** What went wrong, in a toast; a page whose session changed starts again instead. */
  function report(e: unknown, fallback: string) {
    if (sessionChanged(e)) return window.location.reload()
    if (e instanceof PasskeyCancelled) return toast('The passkey prompt was closed. Nothing changed.')
    toast(
      e instanceof NoPrf
        ? `${e.message} It still signs you in.`
        : e instanceof SealError
          ? 'The passkey’s backup didn’t check out on this device, so it wasn’t saved. Try again.'
          : errorMessage(e, fallback),
    )
  }

  async function add() {
    setBusy('add')
    let added: Awaited<ReturnType<typeof addPasskey>>
    try {
      added = await addPasskey(session.sessionId)
    } catch (e) {
      report(e, 'The passkey couldn’t be added.')
      return setBusy(null)
    }
    if (!added.prf) {
      toast('Passkey added. It signs you in. To let it unlock your key too, choose “Use to unlock”.')
      return setBusy(null)
    }
    try {
      await saveBackup({ credentialId: added.credentialId, output: added.prf })
      toast('Passkey added. It signs you in and unlocks your key on a new device.')
    } catch (e) {
      report(
        e,
        'The passkey was added and signs you in, but it couldn’t be set to unlock your key. Try “Use to unlock”.',
      )
    }
    setBusy(null)
  }

  /** Asks a passkey for its PRF output now, and makes its backup from it. */
  async function useToUnlock(credentialId: string) {
    setBusy(credentialId)
    try {
      await ready()
      const prf = await evaluatePasskeys([{ credentialId, prfSalt: toBase64Url(passkeyPrfSalt()) }])
      if (prf.credentialId !== credentialId) throw new Error('A different passkey answered. Try again.')
      await saveBackup(prf)
      toast('This passkey now unlocks your key on a new device.')
    } catch (e) {
      report(e, 'The passkey couldn’t be set to unlock your key.')
    }
    setBusy(null)
  }

  /** Removes the passkey and its backup, together, in one step on the server. */
  async function remove(credentialId: string) {
    setConfirming(null)
    setBusy(credentialId)
    try {
      await removePasskey({
        credentialId,
        proof: await proveKey(session.keyPair, session, 'backup', removePasskeyFields('removePasskey', credentialId)),
        sessionId: session.sessionId,
      })
      toast('Passkey removed.')
    } catch (e) {
      report(e, 'The passkey couldn’t be removed.')
    }
    setBusy(null)
  }

  const row = (credentialId: string, title: string, detail: string, registeredHere: boolean) => {
    const unlocks = backupOf.has(credentialId)
    return (
      <div key={credentialId} className="flex min-h-[60px] flex-wrap items-center gap-x-3 gap-y-2 px-4 py-3">
        <div className="min-w-0 flex-[1_1_10rem]">
          <div className="truncate font-semibold">{title}</div>
          <div className="text-sm text-muted-foreground">
            {detail}
            {unlocks && registeredHere ? ' · Unlocks your key' : ''}
          </div>
        </div>
        {confirming === credentialId ? (
          <>
            <Button size="sm" variant="ghost" onClick={() => setConfirming(null)}>
              Keep
            </Button>
            <Button size="sm" onClick={() => void remove(credentialId)}>
              Remove it
            </Button>
          </>
        ) : (
          <>
            {!unlocks && registeredHere ? (
              // Setting a passkey to unlock asks it for its PRF output, which only the app's own
              // page does (lib/framed.ts).
              framed ? (
                <OwnPageButton path="/?settings=keys" size="sm">
                  Use to unlock
                </OwnPageButton>
              ) : (
                <Button
                  size="sm"
                  loading={busy === credentialId}
                  disabled={busy !== null || !!passkeysUnavailable}
                  onClick={() => void useToUnlock(credentialId)}
                >
                  Use to unlock
                </Button>
              )
            ) : null}
            <Button size="sm" variant="ghost" disabled={busy !== null} onClick={() => setConfirming(credentialId)}>
              Remove
            </Button>
          </>
        )}
      </div>
    )
  }

  // Rows of the sign-in group: the passkeys heading row with Add, then one row per passkey.
  return (
    <>
      <Setting
        title="Passkeys"
        about={
          passkeys.isError || passkeysUnavailable ? (
            <>
              {passkeys.isError ? (
                <span className="block">Your passkeys couldn’t be listed. Reload the page to try again.</span>
              ) : null}
              {passkeysUnavailable ? (
                <span className="block">{passkeysUnavailable} Add them, and set them to unlock, in a browser.</span>
              ) : null}
            </>
          ) : undefined
        }
      >
        {/* A frame can't make a passkey: it's added on the app's own page (lib/framed.ts). */}
        {framed ? (
          <OwnPageButton path="/?settings=keys" size="sm" aria-label="Add a passkey on the app’s own page">
            Add
          </OwnPageButton>
        ) : (
          <Button
            size="sm"
            aria-label="Add a passkey"
            loading={busy === 'add'}
            disabled={busy !== null || !!passkeysUnavailable}
            onClick={() => void add()}
          >
            <Plus className="size-4" /> Add
          </Button>
        )}
      </Setting>
      {(passkeys.data ?? []).map((p) =>
        row(
          p.credentialId,
          p.name || 'Passkey',
          `${p.createdAt ? `Added ${new Date(p.createdAt).toLocaleDateString()}` : 'Added'}${p.backedUp ? ' · Synced' : ''}`,
          true,
        ),
      )}
      {unlockOnly.map((id) => row(id, 'Passkey', 'Unlocks your key, but no longer signs you in.', false))}
    </>
  )
}
