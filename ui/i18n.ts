// Messages for this service, authored in English (US) — the canonical source. Registered
// on import (see index.tsx); the holistic SDK owns the i18n machinery (registerMessages +
// useT), so every service consumes one shared engine instead of hardcoding strings. Other
// locales are added downstream by the nightly translation run; a missing translation falls
// back to English, never to a raw key. The shell shows the localized `service.<id>` label in
// the sidebar, falling back to the plugin's displayName.
//
// Only remshel's OWN console strings live here. The rights-manifest labels (the
// `rights.*.remshel.*` keys) are owned by privleg's catalog i18n — the single access point
// for rights localization — so they are deliberately NOT duplicated here.
import { registerMessages } from '@holisdk/ui';

registerMessages({
  'en-US': {
    'service.remshel': 'Remote Shell',

    // Header
    'remshel.subtitle':
      'Runs with exactly your rights. The session is fully recorded and keeps running when you switch to another service in the meantime.',
    'remshel.statusError': 'Could not load status.',

    // Access gate — no login shell entitled
    'remshel.disabledTitle': 'Shell access is disabled',
    'remshel.disabledDesc':
      'No login shell is enabled for your account. An administrator can enable shell access under “Rights”.',

    // Bootstrap failure (the shells themselves are fine — only the tab list failed to load)
    'remshel.bootErrorTitle': 'Sessions could not be loaded',
    'remshel.retry': 'Try again',

    // Tab strip
    'remshel.newSession': 'New session',
    'remshel.maxReached': 'At most {max} sessions at once',
    'remshel.tabHint': '{title} — double-click to rename',
    'remshel.closeTab': 'Close “{title}”',

    // Close confirmation
    'remshel.closeConfirmTitle': 'Close “{title}”?',
    'remshel.closeConfirmDesc':
      'The shell will be terminated. Running programs in this session will be aborted.',
    'remshel.close': 'Close',

    // Toasts
    'remshel.newSessionFailed': 'Could not open a new session',
    'remshel.closeFailed': 'Session could not be closed',
    'remshel.renameFailed': 'Rename failed',
    'remshel.errorToast': 'Shell error ({title})',

    // Empty state — no session open
    'remshel.noSessionTitle': 'No session open',
    'remshel.noSessionDesc': 'Open a new shell session.',

    // A connection ended but the shell lives — offer to re-attach or take over
    'remshel.replacedTitle': 'Opened in another window',
    'remshel.replacedDesc':
      'This session is currently in use in another window. You can take it over here.',
    'remshel.lostTitle': 'Connection lost',
    'remshel.lostDesc': 'The session keeps running. Reconnect to follow along again.',
    'remshel.takeOver': 'Take over here',
    'remshel.reconnect': 'Reconnect',

    // errorText() — a failed request mapped to a cause, by HTTP status
    'remshel.errTooMany': 'You already have {max} sessions open. Close one to open another.',
    'remshel.errNoShell': 'No login shell is enabled for your account.',
    'remshel.errRestarting': 'The shell service is restarting. Try again in a few seconds.',
    'remshel.errOutdated':
      'The shell service is running an older version and doesn’t know about sessions yet. The daemon must be rebuilt and restarted (sudo ./service setup).',
    'remshel.errUnknown': 'Unknown error.',
  },
});
