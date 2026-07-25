import { useEffect, useState } from 'react';
import {
  Badge,
  Box,
  Button,
  EmptyState,
  MaximizeIcon,
  Panel,
  Spinner,
  Stack,
  Terminal,
  TerminalIcon,
  Text,
  useLiveQuery,
  useT,
  type ServiceContextProps,
} from '@holistic/ui';
import type { ShellStatus } from './types';

// The user's fullscreen choice, remembered per device (like theme/locale) so holistic can
// restore the same view on reload or when the user returns to this tab — no backend needed.
const FULLSCREEN_KEY = 'remshel:fullscreen';

function readFullscreen(): boolean {
  try {
    return localStorage.getItem(FULLSCREEN_KEY) === '1';
  } catch {
    return false;
  }
}

// The remshel console. Whether the shell is available is read from the backend's `status`
// (which reads the user's login shell — the single source of truth). When enabled, it mounts
// the SDK Terminal, which bridges a WebSocket to a login shell running AS this user. All
// user-facing text comes from the shared @holistic/ui i18n engine (see ./i18n).
//
// Fullscreen expands the terminal to fill the whole content area (edge-to-edge, full height).
// The service tabs live in the shell sidebar, outside this region, so they stay reachable —
// the user can switch tabs without leaving fullscreen. Toggling only restyles the container,
// so the live WebSocket session is preserved (the SDK Terminal refits itself on resize).
export function Console({ api, ui }: ServiceContextProps) {
  const t = useT();
  const status = useLiveQuery<ShellStatus>(() => api.get<ShellStatus>('status'), 15000);
  const [ended, setEnded] = useState<string | null>(null);
  const [fullscreen, setFullscreen] = useState(readFullscreen);

  useEffect(() => {
    try {
      localStorage.setItem(FULLSCREEN_KEY, fullscreen ? '1' : '0');
    } catch {
      /* ignore */
    }
  }, [fullscreen]);

  if (!status.data) {
    return status.loading ? <Spinner /> : <Text color="danger">{t('remshel.statusError')}</Text>;
  }

  if (!status.data.enabled) {
    return (
      <Panel className="p-6">
        <EmptyState
          icon={<TerminalIcon />}
          title={t('remshel.disabledTitle')}
          description={t('remshel.disabledDesc')}
        />
      </Panel>
    );
  }

  return (
    <Stack gap={fullscreen ? 2 : 3} className={fullscreen ? 'h-full p-2' : undefined}>
      <Stack direction="row" align="center" justify="between" gap={3}>
        <Stack gap={1}>
          <Stack direction="row" align="center" gap={2}>
            <Text variant="subhead" weight="semibold">
              {t('service.remshel')}
            </Text>
            <Badge variant="neutral">{status.data.user}</Badge>
            <Badge variant="neutral">{status.data.shell}</Badge>
          </Stack>
          {!fullscreen && (
            <Text variant="footnote" color="secondary">
              {t('remshel.subtitle')}
            </Text>
          )}
        </Stack>
        <Stack direction="row" align="center" gap={2}>
          {ended && (
            <Button variant="secondary" size="sm" onClick={() => setEnded(null)}>
              {t('remshel.reconnect')}
            </Button>
          )}
          <Button
            variant="secondary"
            size="sm"
            iconLeft={fullscreen ? undefined : <MaximizeIcon className="h-4 w-4" />}
            onClick={() => setFullscreen((f) => !f)}
          >
            {t(fullscreen ? 'remshel.exitFullscreen' : 'remshel.enterFullscreen')}
          </Button>
        </Stack>
      </Stack>

      <Box className={fullscreen ? 'min-h-0 flex-1' : undefined}>
        {ended ? (
          <Panel className="p-6">
            <EmptyState icon={<TerminalIcon />} title={t('remshel.endedTitle')} description={ended} />
          </Panel>
        ) : (
          <Terminal
            url={api.url('pty')}
            height={fullscreen ? '100%' : '70vh'}
            onError={(m) => ui.toast({ title: t('remshel.errorToast'), description: m, variant: 'error' })}
            onClose={({ code, reason }) =>
              setEnded(reason ? t('remshel.closedReason', { reason }) : t('remshel.closedCode', { code }))
            }
          />
        )}
      </Box>
    </Stack>
  );
}
