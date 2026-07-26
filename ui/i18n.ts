// Messages for this service, authored in English (US) — the canonical source. Registered
// on import (see index.tsx); the holisdk SDK owns the i18n machinery (registerMessages +
// useT), so every service consumes one shared engine instead of hardcoding strings. German
// and Japanese are added downstream by the nightly translation run. The shell shows the
// localized `service.<id>` label in the sidebar, falling back to the plugin's displayName.
//
// Only remshel's OWN console strings live here. The rights-manifest labels (the
// `rights.*.remshel.*` keys) are owned by privleg's catalog i18n — the single access point
// for rights localization — so they are deliberately NOT duplicated here.
import { registerMessages } from '@holisdk/ui';

registerMessages({
  'en-US': {
    'service.remshel': 'Remote Shell',

    // Header
    'remshel.title': 'Remote Shell',
    'remshel.subtitle':
      'Runs with exactly your rights. The session is fully recorded and keeps running when you open another service in the meantime.',

    // Status / access gates
    'remshel.statusError': 'Could not load status.',
    'remshel.disabledTitle': 'Shell access is disabled',
    'remshel.disabledDesc':
      'No login shell is enabled for your account. An administrator can enable shell access under “Rights”.',
    'remshel.bootErrorTitle': 'Sessions could not be loaded',
    'remshel.retry': 'Try again',

    // Errors surfaced from the daemon (keyed off the HTTP status)
    'remshel.errTooMany': 'You already have {max} sessions open. Close one to open a new one.',
    'remshel.errNoShell': 'No login shell is enabled for your account.',
    'remshel.errRestarting': 'The shell service is restarting. Try again in a few seconds.',
    'remshel.errOldDaemon':
      'The shell service is running an older version and does not know about sessions yet. The daemon must be rebuilt and restarted (sudo ./service setup).',
    'remshel.errUnknown': 'Unknown error.',

    // Sessions (tabs)
    'remshel.newTab': 'New session',
    'remshel.maxReached': 'At most {max} sessions at once',
    'remshel.tabTitleHint': '{title} — double-click to rename',
    'remshel.closeTabLabel': 'Close “{title}”',
    'remshel.newFailedTitle': 'Could not open a new session',
    'remshel.closeConfirmTitle': 'Close “{title}”?',
    'remshel.closeConfirmDesc': 'The shell will be terminated. Running programs in this session will be aborted.',
    'remshel.close': 'Close',
    'remshel.closeFailedTitle': 'Session could not be closed',
    'remshel.renameFailedTitle': 'Rename failed',
    'remshel.noSessionTitle': 'No session open',
    'remshel.noSessionDesc': 'Open a new shell session.',
    'remshel.shellErrorTitle': 'Shell error ({title})',

    // Connection state
    'remshel.reconnect': 'Reconnect',
    'remshel.takeOver': 'Take over here',
    'remshel.replacedTitle': 'Opened in another window',
    'remshel.replacedDesc': 'This session is currently being used in another window. You can take it over here.',
    'remshel.disconnectedTitle': 'Connection lost',
    'remshel.disconnectedDesc': 'The session keeps running. Reconnect to follow along again.',

    // Fullscreen
    'remshel.enterFullscreen': 'Fullscreen',
    'remshel.exitFullscreen': 'Exit fullscreen',
  },
});
