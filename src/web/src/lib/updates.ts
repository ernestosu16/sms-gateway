import { useEffect, useState } from 'react';
import api from '@/lib/api';

export interface UpdateStatus {
  current_version: string;
  /** Absent when no release could be read. */
  latest_version?: string;
  release_url?: string;
  published_at?: string;
  available: boolean;
  check_failed: boolean;
  /** Why the gateway cannot install the update itself; absent when it can. */
  blocker?: 'docker' | 'platform' | 'dev_build' | 'read_only';
  installing: boolean;
  install_failed: boolean;
}

export async function loadUpdates(refresh = false): Promise<UpdateStatus> {
  const { data } = await api.get<UpdateStatus>('/updates', {
    params: refresh ? { refresh: true } : undefined,
  });
  return data;
}

/** Whether a newer release exists, checked once per page load. */
export function useUpdateAvailable(enabled: boolean): boolean {
  const [available, setAvailable] = useState(false);
  useEffect(() => {
    if (!enabled) return;
    let active = true;
    loadUpdates()
      .then((s) => active && setAvailable(s.available))
      .catch(() => {
        // Only a hint; the Updates page reports failed checks.
      });
    return () => {
      active = false;
    };
  }, [enabled]);
  return enabled && available;
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

const POLL_MS = 2000;
// The server allows 30 minutes for the download, then restarts.
const MAX_WAIT_MS = 35 * 60_000;

/**
 * Waits for an installation to end. The server stops answering while it
 * restarts, so failed requests are expected; the new version answering is what
 * marks success. Resolves to null when signal aborts.
 */
export async function waitForUpdate(
  previous: string,
  signal: AbortSignal,
): Promise<'updated' | 'failed' | 'no-answer' | null> {
  const deadline = Date.now() + MAX_WAIT_MS;
  while (Date.now() < deadline) {
    await sleep(POLL_MS);
    if (signal.aborted) return null;
    try {
      const { data } = await api.get<UpdateStatus>('/updates', { timeout: 15_000, signal });
      if (data.current_version !== previous) return 'updated';
      if (!data.installing) return 'failed';
    } catch {
      // Restarting.
    }
  }
  return signal.aborted ? null : 'no-answer';
}
