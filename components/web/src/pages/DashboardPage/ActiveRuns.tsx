import { useCallback, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { AlertCircle, LoaderCircle, Play } from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import { apiUrl, config } from "@/lib/config";
import { useRefresh } from "@/lib/refresh";
import type { TestRun } from "@/types/testRun";
import {
  ACTIVE_RUN_LIMIT,
  ACTIVE_RUN_WINDOW_MS,
  formatAgo,
  runProgress,
} from "./runProgress";

function RunRow({ run }: { run: TestRun }) {
  const progress = runProgress(run);
  const activity = run.statistics?.updatedAt ?? run.updatedAt;
  return (
    <li className="grid gap-2 px-4 py-3 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)_auto] sm:items-center sm:gap-4">
      <div className="min-w-0">
        <Link
          to={`/runs/${encodeURIComponent(run.id)}`}
          className="block truncate font-medium text-(--stitch-on-surface) hover:text-(--stitch-primary)"
        >
          {run.name || run.id}
        </Link>
        <p className="text-xs text-(--stitch-on-surface-subtle)">
          Started {formatAgo(run.createdAt)} · last activity{" "}
          {formatAgo(activity)}
        </p>
      </div>
      <div className="space-y-1">
        <div
          className="h-2 overflow-hidden rounded-full bg-(--stitch-surface-highest)"
          role="progressbar"
          aria-label={`${run.name || run.id} progress`}
          aria-valuemin={0}
          aria-valuemax={progress.total}
          aria-valuenow={progress.done}
        >
          <div
            className="h-full rounded-full bg-(--status-running) transition-[width]"
            style={{ width: `${progress.percent}%` }}
          />
        </div>
        <p className="text-xs text-(--stitch-on-surface-muted)">
          {progress.done.toLocaleString()} / {progress.total.toLocaleString()}{" "}
          tests · {progress.percent}%
        </p>
      </div>
      <div className="flex items-center gap-3 text-xs font-semibold tabular-nums">
        <span className="text-(--status-success)" title="Passed">
          {progress.passed} passed
        </span>
        <span
          className={
            progress.failed > 0
              ? "text-(--status-failure)"
              : "text-(--stitch-on-surface-subtle)"
          }
          title="Failed, broken, timed out or interrupted"
        >
          {progress.failed} failed
        </span>
        <span className="text-(--status-running)" title="Running now">
          {progress.running} running
        </span>
      </div>
    </li>
  );
}

/** Runs still in progress, newest first; polls while auto refresh is on. */
export function ActiveRuns() {
  const { autoRefreshEnabled } = useRefresh();
  const [runs, setRuns] = useState<TestRun[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  const load = useCallback(async (signal?: AbortSignal) => {
    const query = new URLSearchParams({
      status: "RUNNING",
      updatedSince: new Date(Date.now() - ACTIVE_RUN_WINDOW_MS).toISOString(),
      limit: String(ACTIVE_RUN_LIMIT),
    });
    try {
      const response = await fetch(apiUrl(`/runs?${query}`), { signal });
      if (!response.ok) {
        throw new Error(`Failed to load runs (${response.status})`);
      }
      const data = (await response.json()) as { runs?: TestRun[] };
      setRuns(data.runs ?? []);
      setError(null);
    } catch (failure) {
      if (signal?.aborted) return;
      setError(
        failure instanceof Error ? failure.message : "Failed to load runs",
      );
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal);
    if (!autoRefreshEnabled) return () => controller.abort();
    const timer = window.setInterval(
      () => void load(controller.signal),
      config.pollingIntervalMs,
    );
    return () => {
      controller.abort();
      window.clearInterval(timer);
    };
  }, [autoRefreshEnabled, load]);

  return (
    <section className="space-y-3" aria-labelledby="active-runs-heading">
      <div className="flex items-baseline justify-between gap-3">
        <h2
          id="active-runs-heading"
          className="flex items-center gap-2 text-xl font-semibold text-(--stitch-on-surface)"
        >
          <Play
            className="h-5 w-5 text-(--status-running)"
            aria-hidden="true"
          />
          Runs in progress
          {runs && runs.length > 0 && (
            <span className="rounded-full bg-(--status-running-soft) px-2 py-0.5 text-xs text-(--status-running)">
              {runs.length}
              {runs.length === ACTIVE_RUN_LIMIT && "+"}
            </span>
          )}
        </h2>
        <Link to="/runs" className="text-sm text-(--stitch-primary)">
          All runs
        </Link>
      </div>
      <Card>
        <CardContent className="p-0">
          {error ? (
            <p
              role="alert"
              className="flex items-center gap-2 px-4 py-4 text-sm text-(--status-failure)"
            >
              <AlertCircle className="h-4 w-4" />
              {error}
            </p>
          ) : runs === null ? (
            <p className="flex items-center gap-2 px-4 py-4 text-sm text-(--stitch-on-surface-muted)">
              <LoaderCircle className="h-4 w-4 animate-spin" />
              Loading runs…
            </p>
          ) : runs.length === 0 ? (
            <p className="px-4 py-6 text-center text-sm text-(--stitch-on-surface-muted)">
              No runs in progress.
            </p>
          ) : (
            <ul className="divide-y divide-(--stitch-outline)">
              {runs.map((run) => (
                <RunRow key={run.id} run={run} />
              ))}
            </ul>
          )}
        </CardContent>
      </Card>
    </section>
  );
}
