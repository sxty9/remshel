import { useState } from 'react';
import {
  Badge,
  Button,
  EmptyState,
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

// The remshel console. Whether the shell is available is read from the backend's `status`
// (which reads the user's login shell — the single source of truth). When enabled, it mounts
// the SDK Terminal, which bridges a WebSocket to a login shell running AS this user. All
// user-facing text comes from the shared @holistic/ui i18n engine (see ./i18n).
export function Console({ api, ui }: ServiceContextProps) {
  const t = useT();
  const status = useLiveQuery<ShellStatus>(() => api.get<ShellStatus>('status'), 15000);
  const [ended, setEnded] = useState<string | null>(null);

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
    <Stack gap={3}>
      <Stack direction="row" align="center" justify="between" gap={3}>
        <Stack gap={1}>
          <Stack direction="row" align="center" gap={2}>
            <Text variant="subhead" weight="semibold">
              {t('service.remshel')}
            </Text>
            <Badge variant="neutral">{status.data.user}</Badge>
            <Badge variant="neutral">{status.data.shell}</Badge>
          </Stack>
          <Text variant="footnote" color="secondary">
            {t('remshel.subtitle')}
          </Text>
        </Stack>
        {ended && (
          <Button variant="secondary" size="sm" onClick={() => setEnded(null)}>
            {t('remshel.reconnect')}
          </Button>
        )}
      </Stack>

      {ended ? (
        <Panel className="p-6">
          <EmptyState icon={<TerminalIcon />} title={t('remshel.endedTitle')} description={ended} />
        </Panel>
      ) : (
        <Terminal
          url={api.url('pty')}
          height="70vh"
          onError={(m) => ui.toast({ title: t('remshel.errorToast'), description: m, variant: 'error' })}
          onClose={({ code, reason }) =>
            setEnded(reason ? t('remshel.closedReason', { reason }) : t('remshel.closedCode', { code }))
          }
        />
      )}
    </Stack>
  );
}
