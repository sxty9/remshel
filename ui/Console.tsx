import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Badge,
  Box,
  Button,
  EmptyState,
  IconButton,
  Input,
  MaximizeIcon,
  Panel,
  PlusIcon,
  ScrollArea,
  Spinner,
  Stack,
  Terminal,
  TerminalIcon,
  Text,
  XIcon,
  cn,
  useLiveQuery,
  useT,
  type ServiceContextProps,
} from '@holisdk/ui';
import {
  CLOSE_EXITED,
  CLOSE_REPLACED,
  CLOSE_TERMINATED,
  type SessionList,
  type SessionMeta,
  type ShellStatus,
} from './types';

// The remshel console: several shells side by side, each of them outliving this page.
//
// The shells live in the daemon, not in the browser: a tab is an ATTACHMENT to a session the
// backend keeps running. That is what makes both features work — the user can open a second
// tab without losing the first, and switching to another dashboard service (which unmounts
// this whole component and closes every socket) leaves the shells running, so coming back
// re-attaches and the server replays the screen.
//
// Two consequences shape the code below:
//   • `GET sessions` is the ONLY authority on what exists. A WebSocket close code cannot tell
//     us "the shell exited" apart from "you navigated away" — an abrupt drop carries no code
//     at all — so every close is followed by a re-read of the list.
//   • The Terminal's onClose therefore MUST NOT mutate anything server-side. The SDK fires it
//     on unmount too (its cleanup closes the socket), so deleting a session there would wipe
//     out every shell the moment the user switched services — precisely what this feature
//     exists to prevent.

const activeKey = (username: string) => `remshel.activeSession.${username}`;
const fullscreenKey = (username: string) => `remshel.fullscreen.${username}`;

// A translator's call signature — enough for `errorText`, which is a plain module function.
type Translate = (key: string, vars?: Record<string, string | number>) => string;

// Say what actually went wrong. The client must never INVENT a reason — a UI that reports every
// failure as "you have too many sessions" sends the user hunting for tabs that do not exist. The
// daemon answers with an HTTP status for each case (and the shell SDK surfaces it on the error),
// so translate that, and only fall back to the daemon's own text when we do not recognise it.
function errorText(t: Translate, e: unknown, max: number): string {
  const status = typeof e === 'object' && e !== null && 'status' in e ? Number((e as { status: unknown }).status) : 0;
  switch (status) {
    case 409:
      return t('remshel.errTooMany', { max });
    case 403:
      return t('remshel.errNoShell');
    case 503:
      return t('remshel.errRestarting');
    case 404:
      // The daemon has no session routes: the backend was not rebuilt after the update, so it is
      // older than this dashboard. Nothing the user can click will fix that — say so plainly.
      return t('remshel.errOldDaemon');
    default:
      return e instanceof Error && e.message ? e.message : t('remshel.errUnknown');
  }
}

// sessionStorage, not localStorage: two dashboard windows should each keep their own tab.
function readActive(username: string): string | null {
  try {
    return window.sessionStorage.getItem(activeKey(username));
  } catch {
    return null; // private mode / storage disabled — the first tab is a fine default
  }
}
function writeActive(username: string, id: string): void {
  try {
    window.sessionStorage.setItem(activeKey(username), id);
  } catch {
    /* not worth surfacing */
  }
}

// Fullscreen is a per-window VIEW choice, so it rides the same sessionStorage as the active tab:
// a reload restores it (Zustandserhalt beim Reload), yet a second dashboard window keeps its own.
function readFullscreen(username: string): boolean {
  try {
    return window.sessionStorage.getItem(fullscreenKey(username)) === '1';
  } catch {
    return false;
  }
}
function writeFullscreen(username: string, on: boolean): void {
  try {
    window.sessionStorage.setItem(fullscreenKey(username), on ? '1' : '0');
  } catch {
    /* not worth surfacing */
  }
}

export function Console({ api, ui, user }: ServiceContextProps) {
  const t = useT();
  const status = useLiveQuery<ShellStatus>(() => api.get<ShellStatus>('status'), 15000);

  // The tab list is OWNED here, never polled: a poll in flight during a create/close would
  // hand back the stale list, unmount a live Terminal and drop its connection.
  const [sessions, setSessions] = useState<SessionMeta[] | null>(null);
  const [max, setMax] = useState(8);
  const [activeId, setActiveId] = useState<string | null>(null);
  const [opened, setOpened] = useState<string[]>([]); // tabs whose Terminal has been mounted (lazy, then kept)
  const [epochs, setEpochs] = useState<Record<string, number>>({}); // bumping one re-attaches that tab
  const [lost, setLost] = useState<Record<string, number>>({}); // tab id → close code of a connection that ended
  const [renaming, setRenaming] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [bootError, setBootError] = useState<string | null>(null); // why the tab list could not be loaded
  const [bootTry, setBootTry] = useState(0); // a real dep, so "Try again" can re-arm the effect
  const [focusNonce, setFocusNonce] = useState(0);
  const [fullscreen, setFullscreen] = useState(() => readFullscreen(user.username));

  const alive = useRef(true);
  const booting = useRef(false); // in-flight latch (not a permanent one — a failure must be retryable)
  const epochRef = useRef(epochs);
  epochRef.current = epochs;
  const hosts = useRef<Record<string, HTMLElement | null>>({});

  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);

  // Remember the fullscreen choice for this window so a reload comes back to the same view.
  useEffect(() => {
    writeFullscreen(user.username, fullscreen);
  }, [user.username, fullscreen]);

  const apply = useCallback(
    (list: SessionList) => {
      const ids = new Set(list.sessions.map((s) => s.id));
      setSessions(list.sessions);
      setMax(list.max);
      // Forget state belonging to sessions that are gone (the shell exited, or another window
      // closed the tab), and keep the rest untouched.
      setOpened((prev) => prev.filter((id) => ids.has(id)));
      setLost((prev) => Object.fromEntries(Object.entries(prev).filter(([id]) => ids.has(id))));
      setActiveId((cur) => {
        if (cur && ids.has(cur)) return cur;
        const stored = readActive(user.username);
        if (stored && ids.has(stored)) return stored; // came back to the service / reloaded the page
        return list.sessions[0]?.id ?? null;
      });
    },
    [user.username],
  );

  const refresh = useCallback(async () => {
    try {
      const list = await api.get<SessionList>('sessions');
      if (alive.current) apply(list);
    } catch {
      /* transient: keep the tabs we have rather than tearing live terminals down */
    }
  }, [api, apply]);

  // Bootstrap. `sessions/ensure` returns the user's tabs and opens the first shell only if they
  // have none — server-side and atomic, so a double-mount (React StrictMode) or a second window
  // cannot mint duplicate shells.
  //
  // The latch is per-attempt, never permanent. A failed bootstrap must not leave the user staring
  // at "no sessions" while their shells are alive in the daemon — nothing else here would ever
  // re-fetch the list, so the failure would outlive the outage that caused it.
  useEffect(() => {
    if (!status.data?.enabled) {
      booting.current = false; // shell access was revoked; a re-grant bootstraps afresh
      return;
    }
    if (booting.current || sessions) return;
    booting.current = true;
    void (async () => {
      try {
        const list = await api.post<SessionList>('sessions/ensure');
        if (alive.current) {
          apply(list);
          setBootError(null);
        }
      } catch (e) {
        if (alive.current) setBootError(errorText(t, e, max));
      } finally {
        booting.current = false;
      }
    })();
  }, [status.data?.enabled, bootTry, sessions, api, apply, max, t]);

  // Keep activeId inside the list at all times. Everything downstream keys off it — which tab is
  // highlighted, which Terminal is mounted, which one is visible — so an id that is not in the list
  // would mount nothing and show an empty pane.
  useEffect(() => {
    if (!sessions?.length) return;
    setActiveId((cur) => (cur && sessions.some((s) => s.id === cur) ? cur : sessions[0].id));
  }, [sessions]);

  // Show a tab: mount its Terminal on first use (keeping it mounted afterwards, so switching
  // back is instant and xterm keeps its scrollback), remember it, and put the cursor in it.
  // focusNonce re-runs this when the tab did not change but the focus was lost anyway — renaming
  // a tab unmounts the <Input> the user was typing in, and toggling fullscreen moves focus onto
  // that button, so focus would fall to the page body and the next keystrokes would silently go
  // nowhere instead of into the shell.
  useEffect(() => {
    if (!activeId) return;
    writeActive(user.username, activeId);
    setOpened((prev) => (prev.includes(activeId) ? prev : [...prev, activeId]));
    const raf = requestAnimationFrame(() => {
      // The SDK Terminal exposes no focus handle, so we reach for xterm's keyboard sink inside
      // our own wrapper. Best-effort: if it is not there, the user's first click focuses it.
      hosts.current[activeId]?.querySelector('textarea')?.focus();
    });
    return () => cancelAnimationFrame(raf);
  }, [activeId, user.username, focusNonce]);

  const newTab = useCallback(async () => {
    setBusy(true);
    try {
      const created = await api.post<SessionMeta>('sessions');
      if (!alive.current) return;
      // Insert what the daemon just handed us instead of waiting for the list: if that GET failed,
      // activeId would point at a session the tab strip does not know about, and the terminal area
      // would render blank with no tab to click back to.
      setSessions((prev) => (prev?.some((s) => s.id === created.id) ? prev : [...(prev ?? []), created]));
      setActiveId(created.id);
      void refresh(); // best-effort reconcile (picks up `max` and other windows' tabs)
    } catch (e) {
      ui.toast({ title: t('remshel.newFailedTitle'), description: errorText(t, e, max), variant: 'error' });
    } finally {
      if (alive.current) setBusy(false);
    }
  }, [api, refresh, ui, max, t]);

  const closeTab = useCallback(
    async (s: SessionMeta) => {
      const ok = await ui.confirm({
        title: t('remshel.closeConfirmTitle', { title: s.title }),
        description: t('remshel.closeConfirmDesc'),
        danger: true,
        confirmLabel: t('remshel.close'),
      });
      if (!ok) return;
      try {
        await api.del(`sessions/${encodeURIComponent(s.id)}`);
      } catch (e) {
        ui.toast({ title: t('remshel.closeFailedTitle'), description: errorText(t, e, max), variant: 'error' });
      }
      await refresh();
    },
    [api, refresh, ui, max, t],
  );

  const rename = useCallback(
    async (id: string, title: string) => {
      setRenaming(null);
      const trimmed = title.trim();
      if (!trimmed) return;
      try {
        await api.put(`sessions/${encodeURIComponent(id)}`, { title: trimmed });
      } catch (e) {
        ui.toast({ title: t('remshel.renameFailedTitle'), description: errorText(t, e, max), variant: 'error' });
      }
      await refresh();
    },
    [api, refresh, ui, max, t],
  );

  // A tab's socket ended. This runs on unmount too (the SDK closes the socket), so it only ever
  // records what happened and re-reads the list — never a server mutation. The epoch guard drops
  // the late close event of a socket we have already replaced, which would otherwise flip a
  // freshly reconnected terminal back to "disconnected".
  const onSocketClose = useCallback(
    (id: string, epoch: number, code: number) => {
      if (!alive.current || (epochRef.current[id] ?? 0) !== epoch) return;
      // The shell itself is over (the user typed `exit`, or the session was closed/reaped): the
      // session is already gone server-side, so the refresh simply removes the tab. Offering
      // "reconnect" here would promise a shell that no longer exists.
      if (code !== CLOSE_EXITED && code !== CLOSE_TERMINATED) {
        setLost((prev) => ({ ...prev, [id]: code }));
      }
      void refresh(); // still listed ⇒ offer to re-attach; gone ⇒ the tab disappears
    },
    [refresh],
  );

  const reconnect = useCallback((id: string) => {
    setLost(({ [id]: _gone, ...rest }) => rest);
    setEpochs((prev) => ({ ...prev, [id]: (prev[id] ?? 0) + 1 })); // new key ⇒ the SDK re-attaches
  }, []);

  // Put the cursor back in the shell after an interaction that destroyed the focused element.
  const refocus = useCallback(() => setFocusNonce((n) => n + 1), []);

  if (!status.data) {
    return status.loading ? <Spinner /> : <Text color="danger">{t('remshel.statusError')}</Text>;
  }

  if (!status.data.enabled) {
    return (
      <Panel className="p-6">
        <EmptyState icon={<TerminalIcon />} title={t('remshel.disabledTitle')} description={t('remshel.disabledDesc')} />
      </Panel>
    );
  }

  // The bootstrap failed. Say so — and say that the shells themselves are fine — instead of the
  // "no sessions" empty state, which would claim the opposite of the truth.
  if (!sessions && bootError) {
    return (
      <Panel className="p-6">
        <EmptyState
          icon={<TerminalIcon />}
          title={t('remshel.bootErrorTitle')}
          description={bootError}
          action={
            <Button
              variant="primary"
              size="sm"
              onClick={() => {
                setBootError(null);
                setBootTry((n) => n + 1);
              }}
            >
              {t('remshel.retry')}
            </Button>
          }
        />
      </Panel>
    );
  }

  if (!sessions) {
    return <Spinner />;
  }

  // Never render a tab id that is not in the list: an activeId pointing at a session the strip does
  // not know about would hide every terminal behind visibility:hidden and leave a blank pane.
  const activeSession = sessions.find((s) => s.id === activeId) ?? sessions[0] ?? null;

  // The masthead (title + who/where + the blurb). Hidden in fullscreen to hand every pixel to the
  // shell — the tab strip below carries the fullscreen toggle, so nothing here is load-bearing.
  const header = (
    <Stack gap={1}>
      <Stack direction="row" align="center" gap={2}>
        <Text variant="subhead" weight="semibold">
          {t('remshel.title')}
        </Text>
        <Badge variant="neutral">{status.data.user}</Badge>
        <Badge variant="neutral">{status.data.shell}</Badge>
      </Stack>
      <Text variant="footnote" color="secondary">
        {t('remshel.subtitle')}
      </Text>
    </Stack>
  );

  // The session tab strip. It stays put in both views, so the user switches shells while fullscreen
  // just as they do normally. The fullscreen toggle lives at its right edge, outside the scroll
  // region, so it is always reachable no matter how many tabs are open.
  const tabBar = (
    <Stack direction="row" align="center" gap={2}>
      <ScrollArea className="min-w-0 flex-1">
        <Stack direction="row" align="center" gap={1} className="pb-1">
          {sessions.map((s) => {
            const active = s.id === activeSession?.id;
            return (
              <Stack
                key={s.id}
                direction="row"
                align="center"
                className={cn(
                  'shrink-0 rounded-sm border',
                  active ? 'border-separator bg-surface-raised' : 'border-transparent',
                )}
              >
                {renaming === s.id ? (
                  <Input
                    autoFocus
                    defaultValue={s.title}
                    className="h-8 w-40"
                    // Blur means the user clicked somewhere else on purpose — do NOT pull the focus
                    // back into the terminal there. The keyboard paths are the ones that destroy
                    // the focused element while the user is still typing, so only they refocus.
                    onBlur={(e) => void rename(s.id, e.currentTarget.value)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') {
                        void rename(s.id, e.currentTarget.value);
                        refocus();
                      }
                      if (e.key === 'Escape') {
                        setRenaming(null);
                        refocus();
                      }
                    }}
                  />
                ) : (
                  <Button
                    size="sm"
                    variant="ghost"
                    className={cn('max-w-[14rem]', !active && 'text-text-secondary')}
                    iconLeft={<TerminalIcon className="h-4 w-4" />}
                    onClick={() => setActiveId(s.id)}
                    onDoubleClick={() => setRenaming(s.id)}
                    title={t('remshel.tabTitleHint', { title: s.title })}
                  >
                    {s.title}
                  </Button>
                )}
                <IconButton size="sm" label={t('remshel.closeTabLabel', { title: s.title })} onClick={() => void closeTab(s)}>
                  <XIcon className="h-4 w-4" />
                </IconButton>
              </Stack>
            );
          })}
          <IconButton
            size="sm"
            label={sessions.length >= max ? t('remshel.maxReached', { max }) : t('remshel.newTab')}
            disabled={busy || sessions.length >= max}
            onClick={() => void newTab()}
          >
            <PlusIcon className="h-4 w-4" />
          </IconButton>
        </Stack>
      </ScrollArea>
      {/* An accent-lit toggle (no separate "minimize" glyph exists in the SDK): the highlight IS
          the on-state. Refocus after, since the click moved the cursor out of the shell onto it. */}
      <IconButton
        size="sm"
        variant={fullscreen ? 'primary' : 'ghost'}
        label={t(fullscreen ? 'remshel.exitFullscreen' : 'remshel.enterFullscreen')}
        onClick={() => {
          setFullscreen((f) => !f);
          refocus();
        }}
      >
        <MaximizeIcon className="h-4 w-4" />
      </IconButton>
    </Stack>
  );

  // Every opened tab stays mounted and stacked; the inactive ones are hidden with visibility, NOT
  // display:none — a display:none xterm cannot measure its character cell and comes back blank.
  // visibility:hidden keeps the layout (so the fit addon sizes it correctly) and takes it out of
  // the focus order. In fullscreen the area flex-fills the overlay; otherwise it is a fixed 70vh.
  const terminalArea = (
    <Box
      className={fullscreen ? 'min-h-0 flex-1' : undefined}
      style={fullscreen ? { position: 'relative' } : { position: 'relative', height: '70vh', minHeight: 320 }}
    >
      {sessions.length === 0 && (
        <Panel className="flex h-full items-center justify-center">
          <EmptyState
            icon={<TerminalIcon />}
            title={t('remshel.noSessionTitle')}
            description={t('remshel.noSessionDesc')}
            action={
              // `loading` also disables the button (SDK): without it an impatient double-click
              // here starts — and audit-records — a second login shell nobody asked for.
              <Button
                variant="primary"
                size="sm"
                loading={busy}
                iconLeft={<PlusIcon className="h-4 w-4" />}
                onClick={() => void newTab()}
              >
                {t('remshel.newTab')}
              </Button>
            }
          />
        </Panel>
      )}

      {/* A shell that ends by itself (`exit`, Ctrl-D) closes with CLOSE_EXITED and drops out of
          the session list, so its tab simply disappears on the refresh that follows — there is
          nothing to handle here. */}
      {sessions.map((s) => {
        if (!opened.includes(s.id)) return null; // not visited yet — no shell attached, no replay
        const active = s.id === activeSession?.id;
        const code = lost[s.id];
        return (
          <Box
            key={s.id}
            ref={(el: HTMLElement | null) => {
              hosts.current[s.id] = el;
            }}
            aria-hidden={!active}
            style={{ position: 'absolute', inset: 0, visibility: active ? 'visible' : 'hidden' }}
          >
            {code === undefined ? (
              <Terminal
                key={`${s.id}:${epochs[s.id] ?? 0}`}
                url={api.url(`pty?session=${encodeURIComponent(s.id)}`)}
                height="100%"
                onError={(m) => ui.toast({ title: t('remshel.shellErrorTitle', { title: s.title }), description: m, variant: 'error' })}
                onClose={({ code: c }) => onSocketClose(s.id, epochs[s.id] ?? 0, c)}
              />
            ) : (
              <Panel className="flex h-full items-center justify-center">
                <EmptyState
                  icon={<TerminalIcon />}
                  title={code === CLOSE_REPLACED ? t('remshel.replacedTitle') : t('remshel.disconnectedTitle')}
                  description={code === CLOSE_REPLACED ? t('remshel.replacedDesc') : t('remshel.disconnectedDesc')}
                  action={
                    <Button variant="primary" size="sm" onClick={() => reconnect(s.id)}>
                      {code === CLOSE_REPLACED ? t('remshel.takeOver') : t('remshel.reconnect')}
                    </Button>
                  }
                />
              </Panel>
            )}
          </Box>
        );
      })}
    </Box>
  );

  // One root, two looks. Toggling fullscreen only swaps this container's classes — the tab strip
  // and terminal area keep their positions (and their keys) in the tree, so React reconciles them
  // in place and every live shell stays mounted; no reconnect, no lost scrollback. Fullscreen is a
  // fixed, edge-to-edge overlay (bg-bg-base matches the app canvas) at z-40 — deliberately BELOW
  // the SDK's dialogs (z-50) and toasts (z-60) so the close-confirm and error toasts still surface
  // on top. A CSS overlay, not the browser Fullscreen API nor a Modal: both of those reserve ESC
  // to dismiss themselves, and ESC belongs to the shell (vim, less, menus).
  return (
    <Stack gap={fullscreen ? 2 : 3} className={fullscreen ? 'fixed inset-0 z-40 bg-bg-base p-3' : undefined}>
      {!fullscreen && header}
      {tabBar}
      {terminalArea}
    </Stack>
  );
}
