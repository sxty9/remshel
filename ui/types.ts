// Shapes returned by the backend under /api/services/remshel/.

export interface ShellStatus {
  service: string;
  version: string;
  user: string;
  /** True when the user is shell-entitled (login shell != nologin) — the single source of truth. */
  enabled: boolean;
  /** The login shell that would run (e.g. /bin/bash), or the disabling shell (nologin). */
  shell: string;
}

/** One shell session = one tab. The shell lives in the daemon, so it outlives this page: it
 *  survives switching to another service, and a reload re-attaches to it. */
export interface SessionMeta {
  id: string;
  title: string;
  shell: string;
  createdAt: string;
  /** Whether a terminal is currently connected to it (another window may hold it). */
  attached: boolean;
}

export interface SessionList {
  sessions: SessionMeta[];
  /** How many sessions the user may keep open (REMSHEL_MAX_SESSIONS). */
  max: number;
}

/** WebSocket close codes the daemon sends. They tell us how to WORD things — never whether a
 *  session still exists: an abrupt drop delivers no code at all (1006) and the browser's own
 *  close delivers 1005, so `GET sessions` is always the authority. */
export const CLOSE_EXITED = 4001; // the shell itself ended — the tab is done
export const CLOSE_REPLACED = 4002; // another window took this session over
export const CLOSE_TERMINATED = 4003; // the session was ended (closed, idle timeout, revoked, restart)
export const CLOSE_RESYNC = 4004; // only this connection was dropped — the shell is still there
