import { useEffect, useRef, useState } from "react";

export type RunFetchOptions = {
  silent?: boolean;
  shouldIgnore?: () => boolean;
};

export type RunFetchOutcome = {
  unchanged: boolean;
  finalized: boolean;
  failed?: boolean;
};

const ACTIVE_RUN_MAX_DELAY_MS = 15_000;

type RunFetcher = (
  runId: string,
  options: RunFetchOptions,
) => Promise<RunFetchOutcome>;

function useDocumentVisible(): boolean {
  const [visible, setVisible] = useState(
    () =>
      typeof document === "undefined" || document.visibilityState === "visible",
  );

  useEffect(() => {
    const updateVisibility = () =>
      setVisible(document.visibilityState === "visible");
    document.addEventListener("visibilitychange", updateVisibility);
    updateVisibility();
    return () =>
      document.removeEventListener("visibilitychange", updateVisibility);
  }, []);

  return visible;
}

export function useRunAutoRefresh(
  runId: string | undefined,
  enabled: boolean,
  intervalMs: number,
  fetchRun: RunFetcher,
): void {
  const visible = useDocumentVisible();
  const initializedRunId = useRef<string | undefined>(undefined);

  useEffect(() => {
    if (!runId || !visible) return;
    const needsInitialLoad = initializedRunId.current !== runId;
    if (!enabled && !needsInitialLoad) return;

    let cancelled = false;
    let timerId: number | undefined;
    let delayMs = intervalMs;
    // Unchanged checks are cheap 304s, so keep active runs near-live; polling
    // only stops once a finalized run is confirmed unchanged.
    const maxDelayMs = Math.max(intervalMs, ACTIVE_RUN_MAX_DELAY_MS);

    const poll = async (silent: boolean) => {
      const outcome = await fetchRun(runId, {
        silent,
        shouldIgnore: () => cancelled,
      });
      if (cancelled) return;
      initializedRunId.current = runId;
      if (!enabled) return;

      if (outcome.failed || outcome.unchanged) {
        delayMs = Math.min(delayMs * 2, maxDelayMs);
      } else {
        delayMs = intervalMs;
      }

      if (outcome.finalized && outcome.unchanged) return;
      timerId = window.setTimeout(() => void poll(true), delayMs);
    };

    void poll(false);
    return () => {
      cancelled = true;
      if (timerId !== undefined) window.clearTimeout(timerId);
    };
  }, [enabled, fetchRun, intervalMs, runId, visible]);
}
