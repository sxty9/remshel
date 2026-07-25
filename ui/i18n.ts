// Messages for this service, authored in English (US) — the canonical source. Registered
// on import (see index.tsx); the holistic SDK owns the i18n machinery (registerMessages +
// useT), so every service consumes one shared engine instead of hardcoding strings. German
// and Japanese are added downstream by the nightly translation run. The shell shows the
// localized `service.<id>` label in the sidebar, falling back to the plugin's displayName.
//
// Only remshel's OWN console strings live here. The rights-manifest labels (the
// `rights.*.remshel.*` keys) are owned by privleg's catalog i18n — the single access point
// for rights localization — so they are deliberately NOT duplicated here.
import { registerMessages } from '@holistic/ui';

registerMessages({
  'en-US': {
    'service.remshel': 'Remote Shell',

    // Console
    'remshel.statusError': 'Could not load status.',
    'remshel.disabledTitle': 'Shell access is disabled',
    'remshel.disabledDesc':
      'No login shell is enabled for your account. An administrator can enable shell access under “Rights”.',
    'remshel.subtitle': 'Runs with exactly your rights. The session is fully recorded.',
    'remshel.reconnect': 'Reconnect',
    'remshel.enterFullscreen': 'Fullscreen',
    'remshel.exitFullscreen': 'Exit fullscreen',
    'remshel.endedTitle': 'Session ended',
    'remshel.closedReason': 'Connection closed: {reason}',
    'remshel.closedCode': 'The shell exited (code {code}).',
    'remshel.errorToast': 'Shell error',
  },
});
