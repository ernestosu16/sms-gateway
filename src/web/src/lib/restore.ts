import axios, { isAxiosError } from 'axios';
import api from '@/lib/api';

const NOTICE_KEY = 'sms-gateway.restored';

/** Leaves a notice for the login page, where a restore ends. */
export function announceRestore() {
  sessionStorage.setItem(NOTICE_KEY, '1');
}

export function cancelRestoreNotice() {
  sessionStorage.removeItem(NOTICE_KEY);
}

export function hasRestoreNotice(): boolean {
  return sessionStorage.getItem(NOTICE_KEY) !== null;
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

const POLL_MS = 1500;
// The server may first finish handing an SMS to the modem.
const MAX_WAIT_MS = 180_000;

/**
 * Waits for the server to restart after accepting a backup.
 *
 * A restored database accepts no earlier session, so a session that still
 * works means the server came back with the database it had.
 */
export async function waitForRestart(): Promise<'restored' | 'unchanged' | 'no-answer'> {
  const deadline = Date.now() + MAX_WAIT_MS;
  while (Date.now() < deadline) {
    await sleep(POLL_MS);
    try {
      // A missing modem makes health answer 503, which still means it is up.
      const { data } = await axios.get('/api/v1/health', {
        timeout: 10_000,
        validateStatus: () => true,
      });
      if (data?.database !== 'ok') continue;
      await api.get('/users', { params: { limit: 1 } });
      return 'unchanged';
    } catch (err) {
      // The API client is already leaving for the login page.
      if (isAxiosError(err) && err.response?.status === 401) return 'restored';
    }
  }
  return 'no-answer';
}
