import { useRef, useState, type ComponentRef, type FormEvent } from 'react';
import { isAxiosError } from 'axios';
import api from '@/lib/api';
import { apiErrorMessage } from '@/lib/apiError';
import { useAuth } from '@/lib/auth';
import { formatDate } from '@/lib/format';
import { useI18n } from '@/lib/i18n';
import { announceRestore, cancelRestoreNotice, waitForRestart } from '@/lib/restore';
import {
  Alert,
  Button,
  Card,
  CardBody,
  CardHeader,
  DownloadIcon,
  Field,
  Input,
  PageHeader,
  Spinner,
  UploadIcon,
  useConfirm,
} from '@/components/ui';

/** The API answers failed downloads with JSON, which axios hands over as a blob. */
async function readBlobError(err: unknown): Promise<unknown> {
  if (isAxiosError(err) && err.response?.data instanceof Blob) {
    try {
      err.response.data = JSON.parse(await err.response.data.text());
    } catch {
      // Not JSON (e.g. a proxy error page); the fallback message applies.
    }
  }
  return err;
}

function saveFile(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = name;
  link.click();
  // Some browsers start the download after the click returns.
  setTimeout(() => URL.revokeObjectURL(url), 60_000);
}

function DownloadCard({ disabled }: { disabled: boolean }) {
  const { t } = useI18n();
  const [password, setPassword] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [success, setSuccess] = useState(false);

  const handleDownload = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError('');
    setSuccess(false);
    try {
      const res = await api.post<Blob>('/backup', { password }, { responseType: 'blob' });
      const name = /filename="([^"]+)"/.exec(String(res.headers['content-disposition']))?.[1];
      saveFile(res.data, name ?? 'sms-gateway-backup.tar.gz');
      setPassword('');
      setSuccess(true);
    } catch (err) {
      setError(apiErrorMessage(await readBlobError(err), t('backup.downloadFailed')));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Card>
      <CardHeader title={t('backup.downloadTitle')} description={t('backup.downloadBody')} />
      <CardBody>
        <form onSubmit={handleDownload} className="space-y-4">
          <Alert tone="warning">{t('backup.secretWarning')}</Alert>
          {error && <Alert>{error}</Alert>}
          {success && <Alert tone="success">{t('backup.downloaded')}</Alert>}
          <Field label={t('backup.password')} htmlFor="downloadPassword">
            <Input
              id="downloadPassword"
              type="password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              required
              autoComplete="current-password"
            />
          </Field>
          <Button
            type="submit"
            loading={busy}
            disabled={disabled}
            className="w-full sm:w-auto"
            icon={<DownloadIcon className="h-4 w-4" />}
          >
            {busy ? t('backup.downloading') : t('backup.download')}
          </Button>
        </form>
      </CardBody>
    </Card>
  );
}

function RestoreCard({ onRestarting }: { onRestarting: (backupDate: string | null) => void }) {
  const { t } = useI18n();
  const { confirm, dialog } = useConfirm();
  const [file, setFile] = useState<File | null>(null);
  const [password, setPassword] = useState('');
  const [progress, setProgress] = useState<number | null>(null);
  const [error, setError] = useState('');
  const fileInput = useRef<ComponentRef<'input'>>(null);

  const handleRestore = async (e: FormEvent) => {
    e.preventDefault();
    if (!file) return;
    setError('');
    const confirmed = await confirm({
      title: t('backup.confirmTitle'),
      description: t('backup.confirmBody', { file: file.name }),
      confirmLabel: t('backup.restore'),
    });
    if (!confirmed) return;

    // The server checks the password before it stores the file, so it goes first.
    const form = new FormData();
    form.append('password', password);
    form.append('file', file);

    setProgress(0);
    let backupDate: string;
    try {
      const res = await api.post<{ backup_created_at: string }>('/backup/restore', form, {
        headers: { 'Content-Type': 'multipart/form-data' },
        onUploadProgress: (event) => setProgress(event.progress ?? 0),
      });
      backupDate = res.data.backup_created_at;
    } catch (err) {
      setError(
        isAxiosError(err) && err.response?.status === 413 && !err.response.data?.code
          ? t('backup.proxyLimit')
          : apiErrorMessage(err, t('backup.restoreFailed')),
      );
      return;
    } finally {
      setProgress(null);
      setPassword('');
    }

    onRestarting(backupDate);
    // A restored database closes every session, which sends this page to the
    // login; the notice waits for it there.
    announceRestore();
    const outcome = await waitForRestart();
    if (outcome === 'restored') return;
    cancelRestoreNotice();
    onRestarting(null);
    setFile(null);
    if (fileInput.current) fileInput.current.value = '';
    setError(t(outcome === 'unchanged' ? 'backup.notApplied' : 'backup.noAnswer'));
  };

  const uploading = progress !== null;

  return (
    <Card>
      <CardHeader title={t('backup.restoreTitle')} description={t('backup.restoreBody')} />
      <CardBody>
        <form onSubmit={handleRestore} className="space-y-4">
          <ul className="list-disc space-y-1 pl-5 text-sm text-fg-muted">
            <li>{t('backup.noteReplaced')}</li>
            <li>{t('backup.noteSessions')}</li>
            <li>{t('backup.noteQueue')}</li>
            <li>{t('backup.noteConfig')}</li>
          </ul>
          {error && <Alert>{error}</Alert>}
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={t('backup.file')} htmlFor="backupFile">
              <Input
                ref={fileInput}
                id="backupFile"
                type="file"
                accept=".gz,.tgz,application/gzip"
                onChange={(e) => setFile(e.target.files?.[0] ?? null)}
                required
                disabled={uploading}
                className="file:mr-3 file:rounded-md file:border-0 file:bg-surface-hover file:px-2 file:py-0.5 file:text-sm file:font-medium file:text-fg"
              />
            </Field>
            <Field label={t('backup.password')} htmlFor="restorePassword">
              <Input
                id="restorePassword"
                type="password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                required
                disabled={uploading}
                autoComplete="current-password"
              />
            </Field>
          </div>
          <Button
            type="submit"
            variant="danger"
            loading={uploading}
            className="w-full sm:w-auto"
            icon={<UploadIcon className="h-4 w-4" />}
          >
            {!uploading
              ? t('backup.restore')
              : progress < 1
                ? t('backup.uploading', { percent: Math.round(progress * 100) })
                : t('backup.checking')}
          </Button>
        </form>
      </CardBody>
      {dialog}
    </Card>
  );
}

export default function Backup() {
  const { user } = useAuth();
  const { t } = useI18n();
  const [restarting, setRestarting] = useState<string | null>(null);

  if (!user?.is_admin) {
    return (
      <div className="space-y-6">
        <PageHeader title={t('nav.backup')} />
        <Alert>{t('common.adminOnly')}</Alert>
      </div>
    );
  }

  return (
    <div className="space-y-6">
      <PageHeader title={t('nav.backup')} description={t('backup.description')} />
      {restarting && (
        <div
          role="status"
          className="flex items-center gap-3 rounded-lg border border-primary/30 bg-primary-soft px-3.5 py-3 text-sm text-primary-soft-fg"
        >
          <Spinner className="h-4 w-4 shrink-0" />
          <span className="min-w-0">
            {t('backup.restarting', { date: formatDate(restarting) })}
          </span>
        </div>
      )}
      <DownloadCard disabled={restarting !== null} />
      {/* Hidden rather than unmounted: it is still waiting for the server. */}
      <div className={restarting ? 'hidden' : undefined}>
        <RestoreCard onRestarting={setRestarting} />
      </div>
    </div>
  );
}
