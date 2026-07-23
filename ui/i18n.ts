// Messages for remshel, authored in English (US) — the canonical source. Registered on
// import (see index.tsx); the holistic SDK owns the i18n machinery (registerMessages +
// useT), so the service consumes one shared engine instead of hardcoding strings. German
// and Japanese are added downstream by the nightly translation run. The shell shows the
// localized `service.remshel` label in the sidebar, falling back to the plugin displayName.
import { registerMessages } from '@holistic/ui';

registerMessages({
  'en-US': {
    'service.remshel': 'Remote Shell',

    'remshel.statusError': 'Status could not be loaded.',
    'remshel.disabledTitle': 'Shell access is disabled',
    'remshel.disabledDesc':
      'No login shell is enabled for your account. An administrator can enable shell access under “Rights”.',
    'remshel.title': 'Remote Shell',
    'remshel.subtitle': 'Runs with exactly your rights. The session is fully recorded.',
    'remshel.reconnect': 'Reconnect',
    'remshel.enterFullscreen': 'Fullscreen',
    'remshel.exitFullscreen': 'Exit fullscreen',
    'remshel.endedTitle': 'Session ended',
    'remshel.closedWithReason': 'Connection closed: {reason}',
    'remshel.closedWithCode': 'The shell exited (code {code}).',
    'remshel.shellError': 'Shell error',
  },
});
