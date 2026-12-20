import type { TestRun } from "@/types/testRun";

/** Runs with no stats activity for this long are treated as abandoned and hidden. */
export const ACTIVE_RUN_WINDOW_MS = 24 * 60 * 60 * 1000;
export const ACTIVE_RUN_LIMIT = 20;

export function formatAgo(value: string | undefined, now = Date.now()) {
  if (!value) return "";
  const seconds = Math.max(0, Math.round((now - Date.parse(value)) / 1000));
  if (seconds < 60) return "just now";
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `${minutes}m ago`;
  const hours = Math.round(minutes / 60);
  return hours < 24 ? `${hours}h ago` : `${Math.round(hours / 24)}d ago`;
}

export function runProgress(run: TestRun) {
  const stats = run.statistics;
  const total = stats?.total ?? run.totalTests ?? 0;
  const open =
    (stats?.running ?? 0) + (stats?.pending ?? 0) + (stats?.notRun ?? 0);
  const done = Math.max(0, Math.min(total, total - open));
  const failed =
    (stats?.failed ?? 0) +
    (stats?.broken ?? 0) +
    (stats?.timedout ?? 0) +
    (stats?.interrupted ?? 0);
  return {
    total,
    done,
    passed: stats?.passed ?? 0,
    failed,
    running: stats?.running ?? 0,
    percent: total > 0 ? Math.round((done / total) * 100) : 0,
  };
}
