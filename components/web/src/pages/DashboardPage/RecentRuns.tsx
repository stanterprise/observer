import { useEffect, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { AlertCircle, LoaderCircle, Play } from "lucide-react";
import { Badge } from "@/components/Badge";
import { Card, CardContent } from "@/components/Card";
import { apiUrl, config } from "@/lib/config";
import { useRefresh } from "@/lib/refresh";
import type { TestRun } from "@/types/testRun";
import { getRunLifecycleStatus } from "@/utils/runStatus";
import {
  ACTIVE_RUN_LIMIT,
  ACTIVE_RUN_WINDOW_MS,
  formatAgo,
  runProgress,
} from "./runProgress";

const RECENT_RUN_LIMIT = 10;

function RunRow({ run, active }: { run: TestRun; active: boolean }) {
  const progress = runProgress(run);
  const activity = run.statistics?.updatedAt ?? run.updatedAt;
  return (
    <tr
      role="row"
      className="grid gap-2 px-4 py-3 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)_12rem] sm:items-center sm:gap-4"
    >
      <td role="cell" className="min-w-0">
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
      </td>
      <td role="cell" className="space-y-1">
        {active ? (
          <>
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
              {progress.done.toLocaleString()} /{" "}
              {progress.total.toLocaleString()} tests · {progress.percent}%
            </p>
          </>
        ) : (
          <div className="flex flex-wrap items-center gap-2">
            <Badge status={getRunLifecycleStatus(run.status)} />
            <span className="text-xs text-(--stitch-on-surface-muted)">
              {progress.total.toLocaleString()} tests
            </span>
          </div>
        )}
      </td>
      <td
        role="cell"
        className="flex flex-wrap items-center gap-3 text-xs font-semibold tabular-nums"
      >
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
        {active && (
          <span className="text-(--status-running)" title="Running now">
            {progress.running} running
          </span>
        )}
      </td>
    </tr>
  );
}

async function loadRuns(query: URLSearchParams, signal: AbortSignal) {
  const response = await fetch(apiUrl(`/runs?${query}`), { signal });
  if (!response.ok) {
    throw new Error(`Failed to load runs (${response.status})`);
  }
  const data = (await response.json()) as { runs: TestRun[] };
  if (!Array.isArray(data.runs)) {
    throw new Error("Invalid runs response");
  }
  return data.runs;
}

function RunGroup({
  result,
  active = false,
  activeIds,
  children,
}: {
  result: PromiseSettledResult<TestRun[]> | undefined;
  active?: boolean;
  activeIds?: Set<string>;
  children: ReactNode;
}) {
  const runs =
    result?.status === "fulfilled"
      ? result.value.filter((run) => !activeIds?.has(run.id))
      : [];
  return (
    <tbody role="rowgroup" className="block divide-y divide-(--stitch-outline)">
      <tr role="row" className="block">
        <th
          role="rowheader"
          scope="rowgroup"
          colSpan={3}
          className="block bg-(--stitch-surface-low) px-4 py-2 text-left text-sm font-semibold text-(--stitch-on-surface)"
        >
          {children}
        </th>
      </tr>
      {runs.map((run) => (
        <RunRow key={run.id} run={run} active={active} />
      ))}
      {runs.length === 0 && (
        <tr role="row" className="block">
          <td
            role="cell"
            colSpan={3}
            className="block px-4 py-4 text-sm text-(--stitch-on-surface-muted)"
          >
            {result?.status === "rejected" ? (
              <p
                role="alert"
                className="flex items-center gap-2 text-(--status-failure)"
              >
                <AlertCircle className="h-4 w-4" aria-hidden="true" />
                {result.reason instanceof Error
                  ? result.reason.message
                  : "Failed to load runs"}
              </p>
            ) : result === undefined ? (
              <p className="flex items-center gap-2">
                <LoaderCircle
                  className="h-4 w-4 animate-spin"
                  aria-hidden="true"
                />
                Loading runs…
              </p>
            ) : (
              <p>{active ? "No runs in progress." : "No recent runs."}</p>
            )}
          </td>
        </tr>
      )}
    </tbody>
  );
}

export function RecentRuns() {
  const { autoRefreshEnabled } = useRefresh();
  const [[active, recent], setResults] = useState<
    [PromiseSettledResult<TestRun[]>?, PromiseSettledResult<TestRun[]>?]
  >([]);

  useEffect(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    const load = async () => {
      const activeQuery = new URLSearchParams({
        status: "RUNNING",
        updatedSince: new Date(Date.now() - ACTIVE_RUN_WINDOW_MS).toISOString(),
        limit: String(ACTIVE_RUN_LIMIT),
      });
      const recentQuery = new URLSearchParams({
        excludeStatus: "RUNNING",
        limit: String(RECENT_RUN_LIMIT),
      });
      const results = await Promise.allSettled([
        loadRuns(activeQuery, controller.signal),
        loadRuns(recentQuery, controller.signal),
      ]);
      if (controller.signal.aborted) return;

      setResults(results);
      if (autoRefreshEnabled) {
        timer = window.setTimeout(load, config.pollingIntervalMs);
      }
    };
    void load();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [autoRefreshEnabled]);

  const activeRuns = active?.status === "fulfilled" ? active.value : [];

  return (
    <section className="space-y-3" aria-labelledby="test-runs-heading">
      <div className="flex items-baseline justify-between gap-3">
        <h2
          id="test-runs-heading"
          className="flex items-center gap-2 text-xl font-semibold text-(--stitch-on-surface)"
        >
          Test runs
        </h2>
        <Link to="/runs" className="text-sm text-(--stitch-primary)">
          All runs
        </Link>
      </div>
      <Card>
        <CardContent className="p-0">
          <table
            role="table"
            className="block w-full"
            aria-labelledby="test-runs-heading"
          >
            <thead className="sr-only">
              <tr>
                <th scope="col">Run</th>
                <th scope="col">Progress or status</th>
                <th scope="col">Test results</th>
              </tr>
            </thead>
            <RunGroup result={active} active>
              <span className="flex items-center gap-2">
                <Play
                  className="h-4 w-4 text-(--status-running)"
                  aria-hidden="true"
                />
                Runs in progress
                {activeRuns.length > 0 && (
                  <span className="rounded-full bg-(--status-running-soft) px-2 py-0.5 text-xs text-(--status-running)">
                    {activeRuns.length}
                    {activeRuns.length === ACTIVE_RUN_LIMIT && "+"}
                  </span>
                )}
              </span>
            </RunGroup>
            <RunGroup
              result={recent}
              activeIds={new Set(activeRuns.map((run) => run.id))}
            >
              Recent runs
            </RunGroup>
          </table>
        </CardContent>
      </Card>
    </section>
  );
}
