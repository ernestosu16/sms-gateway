import { useCallback, useEffect, useState } from 'react';
import { apiErrorMessage } from '@/lib/apiError';
import api from '@/lib/api';
import { useAuth } from '@/lib/auth';
import { copyToClipboard } from '@/lib/clipboard';
import { formatDate } from '@/lib/format';
import { useI18n } from '@/lib/i18n';
import { loadUpdates, waitForUpdate, type UpdateStatus } from '@/lib/updates';
import type { MessageKey } from '@/locales/en';
import {
  Alert,
  Badge,
  Button,
  Card,
  CardBody,
  CardHeader,
  CopyIcon,
  DownloadIcon,
  LoadingState,
  PageHeader,
  RefreshIcon,
  Spinner,
  useConfirm,
} from '@/components/ui';

/** How to update an installation that cannot do it itself. */
const MANUAL: Record<
  NonNullable<UpdateStatus['blocker']>,
  { text: MessageKey; command?: string }
> = {
  docker: {
    text: 'updates.manualDocker',
    command: 'docker compose pull && docker compose up -d',
  },
  read_only: {
    text: 'updates.manualReadOnly',
    command:
      'curl -fsSL https://raw.githubusercontent.com/ernestosu16/sms-gateway/main/install.sh | sudo bash',
  },
  platform: { text: 'updates.manualPlatform' },
  dev_build: { text: 'updates.manualDevBuild' },
};

function Command({ command }: { command: string }) {
  const { t } = useI18n();
  const [result, setResult] = useState<MessageKey | null>(null);

  const handleCopy = async () => {
    try {
      await copyToClipboard(command);
      setResult('common.copied');
    } catch {
      setResult('common.copyFailed');
    }
  };

  return (
    <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
      <code className="min-w-0 flex-1 rounded-lg bg-surface-hover px-3 py-2 font-mono text-xs break-words text-fg">
        {command}
      </code>
      <Button
        variant="secondary"
        onClick={() => void handleCopy()}
        icon={<CopyIcon className="h-4 w-4" />}
      >
        <span aria-live="polite">{t(result ?? 'common.copy')}</span>
      </Button>
    </div>
  );
}

function UpdatesCard() {
  const { t } = useI18n();
  const { confirm, dialog } = useConfirm();
  const [status, setStatus] = useState<UpdateStatus | null>(null);
  const [checking, setChecking] = useState(true);
  const [installing, setInstalling] = useState(false);
  const [error, setError] = useState('');

  const check = useCallback(
    async (refresh: boolean) => {
      setChecking(true);
      setError('');
      try {
        const next = await loadUpdates(refresh);
        setStatus(next);
        // Started earlier or from another browser.
        if (next.installing) setInstalling(true);
      } catch (err) {
        setError(apiErrorMessage(err, t('updates.checkFailed')));
      } finally {
        setChecking(false);
      }
    },
    [t],
  );

  useEffect(() => {
    void check(false);
    // Once per visit, not again when the language changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const current = status?.current_version;
  useEffect(() => {
    if (!installing || !current) return;
    const abort = new AbortController();
    void waitForUpdate(current, abort.signal).then((outcome) => {
      if (outcome === null) return;
      if (outcome === 'updated') {
        // The new version brings its own web UI.
        window.location.reload();
        return;
      }
      setInstalling(false);
      setError(t(outcome === 'failed' ? 'updates.installFailed' : 'updates.noAnswer'));
    });
    return () => abort.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [installing, current]);

  const handleInstall = async () => {
    if (!status?.latest_version) return;
    setError('');
    const confirmed = await confirm({
      title: t('updates.confirmTitle', { version: status.latest_version }),
      description: t('updates.confirmBody'),
      confirmLabel: t('updates.install'),
      tone: 'primary',
    });
    if (!confirmed) return;
    try {
      await api.post('/updates/install');
      setInstalling(true);
    } catch (err) {
      setError(apiErrorMessage(err, t('updates.installFailed')));
    }
  };

  if (!status) {
    return error ? <Alert>{error}</Alert> : <LoadingState label={t('updates.checking')} />;
  }

  const manual = status.blocker && MANUAL[status.blocker];

  return (
    <Card>
      <CardHeader
        title={
          <span className="flex flex-wrap items-center gap-2">
            {status.available
              ? t('updates.availableTitle', { version: status.latest_version ?? '' })
              : t('updates.versionTitle')}
            {status.available && <Badge tone="primary">{t('updates.new')}</Badge>}
          </span>
        }
        actions={
          <Button
            variant="secondary"
            onClick={() => void check(true)}
            loading={checking}
            disabled={installing}
            className="w-full sm:w-auto"
            icon={<RefreshIcon className="h-4 w-4" />}
          >
            {t('updates.check')}
          </Button>
        }
      />
      <CardBody className="space-y-4">
        {error && <Alert>{error}</Alert>}
        {!error && status.install_failed && !installing && (
          <Alert>{t('updates.installFailed')}</Alert>
        )}
        {status.check_failed && <Alert tone="warning">{t('updates.checkFailed')}</Alert>}
        {installing && (
          <div
            role="status"
            className="flex items-center gap-3 rounded-lg border border-primary/30 bg-primary-soft px-3.5 py-3 text-sm text-primary-soft-fg"
          >
            <Spinner className="h-4 w-4 shrink-0" />
            <span className="min-w-0">{t('updates.installing')}</span>
          </div>
        )}

        <dl className="grid gap-4 text-sm sm:grid-cols-2">
          <div className="min-w-0">
            <dt className="text-fg-muted">{t('updates.current')}</dt>
            <dd className="mt-0.5 font-mono break-words text-fg">{status.current_version}</dd>
          </div>
          {status.latest_version && (
            <div className="min-w-0">
              <dt className="text-fg-muted">{t('updates.latest')}</dt>
              <dd className="mt-0.5 break-words text-fg">
                <span className="font-mono">{status.latest_version}</span>
                {status.published_at && (
                  <span className="text-fg-muted"> · {formatDate(status.published_at)}</span>
                )}
              </dd>
            </div>
          )}
        </dl>

        {status.release_url && (
          <a
            href={status.release_url}
            target="_blank"
            rel="noreferrer"
            className="inline-block text-sm font-medium text-primary hover:underline"
          >
            {t('updates.releaseNotes')}
          </a>
        )}

        {!status.available && !status.check_failed && status.blocker !== 'dev_build' && (
          <Alert tone="success">{t('updates.upToDate')}</Alert>
        )}

        {manual && (status.available || status.blocker === 'dev_build') && (
          <div className="space-y-3">
            <p className="text-sm text-fg-muted">{t(manual.text)}</p>
            {manual.command && <Command command={manual.command} />}
          </div>
        )}

        {status.available && !manual && (
          <Button
            onClick={() => void handleInstall()}
            loading={installing}
            className="w-full sm:w-auto"
            icon={<DownloadIcon className="h-4 w-4" />}
          >
            {t('updates.install')}
          </Button>
        )}
      </CardBody>
      {dialog}
    </Card>
  );
}

export default function Updates() {
  const { user } = useAuth();
  const { t } = useI18n();

  return (
    <div className="space-y-6">
      <PageHeader
        title={t('nav.updates')}
        description={user?.is_admin ? t('updates.description') : undefined}
      />
      {user?.is_admin ? <UpdatesCard /> : <Alert>{t('common.adminOnly')}</Alert>}
    </div>
  );
}
