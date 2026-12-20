import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  currentAnchor,
  errorMessage,
  evaluateMetric,
  getMetricCatalog,
  type MetricCatalog,
  type MetricEvaluation,
} from "@/lib/projects";

export type MetricEvaluationState = {
  /** Latest result for the requested window and anchor. */
  evaluation?: MetricEvaluation;
  /**
   * A result for an earlier anchor/window shown while the current one loads.
   * It is labelled with its own window, never presented as current.
   */
  previous?: MetricEvaluation;
  loading: boolean;
  pendingMessage?: string;
  error?: string;
};

const MAX_PENDING_ATTEMPTS = 8;
const MAX_REFRESHING_POLLS = 3;
const MAX_BACKOFF_MS = 30_000;

export function backoffDelay(retryAfterMs: number, attempt: number): number {
  return Math.min(
    MAX_BACKOFF_MS,
    Math.max(retryAfterMs, 1000 * 2 ** Math.min(attempt - 1, 5)),
  );
}

/**
 * Loads a Metric evaluation for one shared anchor. Pending (202) and overload (503)
 * responses are retried with bounded backoff; stale results being refreshed in the
 * background are re-polled a few times. Nothing is fabricated while waiting.
 */
export function useMetricEvaluation(
  metricId: string | undefined,
  preset: string,
  anchor: string,
) {
  const [state, setState] = useState<MetricEvaluationState>({
    loading: true,
  });
  const [manual, setManual] = useState(0);
  const [retries, setRetries] = useState(0);
  const lastManual = useRef(0);

  useEffect(() => {
    if (!metricId) return;
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    let pendingAttempts = 0;
    let refreshingPolls = 0;
    let refresh = manual > lastManual.current;
    lastManual.current = manual;

    setState((previous) => {
      const shown = previous.evaluation ?? previous.previous;
      return {
        loading: true,
        previous: shown && shown.metricId === metricId ? shown : undefined,
      };
    });

    const attempt = async () => {
      try {
        const outcome = await evaluateMetric(
          metricId,
          { preset, anchor, refresh },
          controller.signal,
        );
        refresh = false;
        if (controller.signal.aborted) return;
        if (outcome.kind === "pending") {
          pendingAttempts += 1;
          if (pendingAttempts > MAX_PENDING_ATTEMPTS) {
            setState((previous) => ({
              ...previous,
              loading: false,
              pendingMessage: undefined,
              error: "The calculation is still pending. Try again in a moment.",
            }));
            return;
          }
          setState((previous) => ({
            ...previous,
            evaluation: outcome.evaluation?.summary
              ? outcome.evaluation
              : previous.evaluation,
            loading: true,
            pendingMessage: outcome.message,
            error: undefined,
          }));
          timer = setTimeout(
            () => void attempt(),
            backoffDelay(outcome.retryAfterMs, pendingAttempts),
          );
          return;
        }
        const evaluation = outcome.evaluation;
        setState({ evaluation, loading: false });
        if (
          evaluation.calculation.state === "refreshing" &&
          refreshingPolls < MAX_REFRESHING_POLLS
        ) {
          refreshingPolls += 1;
          timer = setTimeout(
            () => void attempt(),
            backoffDelay(
              (evaluation.calculation.retryAfterSeconds ?? 5) * 1000,
              refreshingPolls + 1,
            ),
          );
        }
      } catch (failure) {
        if (controller.signal.aborted) return;
        setState((previous) => ({
          ...previous,
          loading: false,
          pendingMessage: undefined,
          error: errorMessage(failure, "Failed to evaluate metric"),
        }));
      }
    };
    void attempt();
    return () => {
      controller.abort();
      if (timer) clearTimeout(timer);
    };
  }, [metricId, preset, anchor, manual, retries]);

  const requestRefresh = useCallback(() => setManual((value) => value + 1), []);
  const retry = useCallback(() => setRetries((value) => value + 1), []);
  return { ...state, requestRefresh, retry };
}

/**
 * One rolling anchor shared by every Metric on a page so a dashboard refresh is
 * consistent and equivalent requests reuse the server cache. It only advances on
 * request or when a hidden tab becomes visible again after the anchor slot passed.
 */
export function useSharedAnchor(granularitySeconds = 300) {
  const [anchor, setAnchor] = useState(() => currentAnchor(granularitySeconds));
  const advance = useCallback(
    () => setAnchor(currentAnchor(granularitySeconds)),
    [granularitySeconds],
  );
  useEffect(() => {
    const onVisible = () => {
      if (document.visibilityState === "visible") advance();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, [advance]);
  return { anchor, advance };
}

export function useMetricCatalog() {
  const [catalog, setCatalog] = useState<MetricCatalog | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    let active = true;
    getMetricCatalog()
      .then((value) => active && setCatalog(value))
      .catch(
        (failure) =>
          active &&
          setError(errorMessage(failure, "Failed to load metric types")),
      );
    return () => {
      active = false;
    };
  }, []);
  return { catalog, error };
}

/** Catalog, window preset and shared anchor for a page of metric cards. */
export function useScorecardControls() {
  const { catalog, error } = useMetricCatalog();
  const [preset, setPreset] = useState<string | null>(null);
  const { anchor, advance } = useSharedAnchor(
    catalog?.anchorGranularitySeconds,
  );
  const types = useMemo(
    () => new Map((catalog?.types ?? []).map((type) => [type.id, type])),
    [catalog],
  );
  return {
    catalog,
    catalogError: error,
    preset: preset ?? catalog?.defaultWindow ?? "30d",
    setPreset,
    anchor,
    advance,
    types,
  };
}
