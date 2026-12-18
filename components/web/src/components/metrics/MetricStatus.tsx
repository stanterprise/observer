import { Link } from "react-router-dom";
import { AlertCircle, Clock, LoaderCircle, RefreshCw } from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import { cn } from "@/lib/utils";
import { formatTime } from "./format";
import {
  formatMetricValue,
  type Evaluation,
  type MetricEvaluation,
  type MetricSummary,
  type MetricTypeDefinition,
} from "@/lib/projects";
import {
  useMetricEvaluation,
  type MetricEvaluationState,
} from "@/lib/useMetricEvaluation";

const gradeStyles: Record<string, string> = {
  good: "border-(--status-success-border) bg-(--status-success-soft) text-(--status-success)",
  okay: "border-(--status-running-border) bg-(--status-running-soft) text-(--status-running)",
  danger:
    "border-(--status-warning-border) bg-(--status-warning-soft) text-(--status-warning)",
  bad: "border-(--status-failure-border) bg-(--status-failure-soft) text-(--status-failure)",
};

const stateLabels: Record<Evaluation["state"], string> = {
  good: "Good",
  okay: "Okay",
  danger: "Danger",
  bad: "Bad",
  unrated: "Unrated",
  no_data: "No data",
};

export function GradeBadge({
  evaluation,
  size = "md",
}: {
  evaluation?: Evaluation;
  size?: "sm" | "md";
}) {
  if (!evaluation) return null;
  const graded = Boolean(evaluation.grade);
  const label = graded
    ? `Grade ${evaluation.grade}: ${stateLabels[evaluation.state]}`
    : stateLabels[evaluation.state];
  const title = evaluation.policyEffectiveFrom
    ? `${label} · policy effective ${new Date(evaluation.policyEffectiveFrom).toLocaleString()} · as of ${new Date(evaluation.asOf).toLocaleString()}`
    : label;
  return (
    <span
      title={title}
      aria-label={label}
      className={cn(
        "inline-flex shrink-0 items-center justify-center rounded-md border font-semibold",
        size === "md"
          ? "h-9 min-w-9 px-2 text-lg"
          : "h-6 min-w-6 px-1.5 text-xs",
        graded
          ? gradeStyles[evaluation.state]
          : "border-(--status-neutral-border) bg-(--status-neutral-soft) text-(--status-neutral)",
        !graded && size === "md" && "text-xs uppercase tracking-wide",
      )}
    >
      {graded ? evaluation.grade : stateLabels[evaluation.state]}
    </span>
  );
}

/** Freshness, calculation and cutoff details; each state is rendered distinctly. */
export function CalculationStatus({
  evaluation,
}: {
  evaluation: MetricEvaluation;
}) {
  const { calculation, window } = evaluation;
  const parts = [`Data cutoff ${formatTime(window.cutoff)}`];
  if (calculation.calculatedAt) {
    parts.push(`calculated ${formatTime(calculation.calculatedAt)}`);
  }
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-(--stitch-on-surface-subtle)">
      {calculation.freshness === "stale" && (
        <span className="inline-flex items-center gap-1 font-medium text-(--status-warning)">
          <Clock className="h-3.5 w-3.5" aria-hidden="true" />
          Stale
        </span>
      )}
      {calculation.state === "refreshing" && (
        <span className="inline-flex items-center gap-1 text-(--stitch-primary)">
          <RefreshCw className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          Refreshing
        </span>
      )}
      {calculation.state === "error" && (
        <span
          className="inline-flex items-center gap-1 font-medium text-(--status-failure)"
          title={calculation.error}
        >
          <AlertCircle className="h-3.5 w-3.5" aria-hidden="true" />
          Last refresh failed
        </span>
      )}
      <span>{parts.join(" · ")}</span>
    </div>
  );
}

export function MetricValue({
  evaluation,
  unit,
  className,
}: {
  evaluation?: MetricEvaluation;
  unit: MetricTypeDefinition["unit"];
  className?: string;
}) {
  const summary = evaluation?.summary;
  return (
    <span
      className={cn(
        "font-bold tabular-nums",
        summary?.status === "ok"
          ? "text-(--stitch-on-surface)"
          : "text-(--stitch-on-surface-subtle)",
        className,
      )}
    >
      {!summary
        ? "—"
        : summary.status === "no_data"
          ? "No data"
          : formatMetricValue(summary.value, unit)}
    </span>
  );
}

/** Loading, pending, error and previous-window notices for an evaluation. */
export function EvaluationNotices({
  state,
  onRetry,
}: {
  state: MetricEvaluationState;
  onRetry?: () => void;
}) {
  return (
    <>
      {!state.evaluation && state.previous && (
        <p className="text-xs text-(--status-warning)">
          Showing the previous window (cutoff{" "}
          {formatTime(state.previous.window.cutoff)}) while the current one
          loads.
        </p>
      )}
      {state.loading && (
        <p
          role="status"
          className="inline-flex items-center gap-1.5 text-xs text-(--stitch-on-surface-muted)"
        >
          <LoaderCircle
            className="h-3.5 w-3.5 animate-spin"
            aria-hidden="true"
          />
          {state.pendingMessage ?? "Loading…"}
        </p>
      )}
      {state.error && (
        <p
          role="alert"
          className="flex flex-wrap items-center gap-1.5 text-xs text-(--status-failure)"
        >
          <AlertCircle className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>{state.error}</span>
          {onRetry && (
            <button
              type="button"
              onClick={onRetry}
              className="font-medium text-(--stitch-primary) underline-offset-2 hover:underline"
            >
              Retry
            </button>
          )}
        </p>
      )}
    </>
  );
}

export function MetricCard({
  metric,
  type,
  state,
  onRetry,
}: {
  metric: MetricSummary;
  type?: MetricTypeDefinition;
  state: MetricEvaluationState;
  onRetry?: () => void;
}) {
  const shown = state.evaluation ?? state.previous;
  const summary = shown?.summary;
  return (
    <Card className="h-full">
      <CardContent className="flex h-full flex-col gap-3 py-4">
        <div className="flex items-start justify-between gap-3">
          <div className="min-w-0 space-y-0.5">
            <Link
              to={`/metrics/${encodeURIComponent(metric.id)}`}
              className="block truncate font-semibold text-(--stitch-on-surface) hover:text-(--stitch-primary)"
            >
              {metric.name}
            </Link>
            <p className="truncate text-xs text-(--stitch-on-surface-muted)">
              {type?.displayName ?? metric.type} ·{" "}
              {metric.filterName?.trim() || "Untitled filter"}
            </p>
          </div>
          <GradeBadge evaluation={summary?.evaluation} />
        </div>
        <div className="flex items-baseline gap-2">
          <MetricValue
            evaluation={shown}
            unit={type?.unit ?? shown?.unit ?? "count"}
            className="text-3xl"
          />
          {summary?.status === "ok" && (
            <span className="text-xs text-(--stitch-on-surface-subtle)">
              {summary.matchedRunCount.toLocaleString()} runs
            </span>
          )}
        </div>
        <div className="mt-auto space-y-1">
          <EvaluationNotices state={state} onRetry={onRetry} />
          {shown && <CalculationStatus evaluation={shown} />}
        </div>
      </CardContent>
    </Card>
  );
}

export function LiveMetricCard({
  metric,
  type,
  preset,
  anchor,
}: {
  metric: MetricSummary;
  type?: MetricTypeDefinition;
  preset: string;
  anchor: string;
}) {
  const state = useMetricEvaluation(metric.id, preset, anchor);
  return (
    <MetricCard
      metric={metric}
      type={type}
      state={state}
      onRetry={state.retry}
    />
  );
}

/** Window preset selector plus the shared data cutoff and an "update" action. */
export function WindowControls({
  windows,
  preset,
  onPresetChange,
  anchor,
  onAdvance,
}: {
  windows: { id: string; label: string }[];
  preset: string;
  onPresetChange: (preset: string) => void;
  anchor: string;
  onAdvance: () => void;
}) {
  return (
    <div className="flex flex-wrap items-center gap-2 text-sm">
      <label className="sr-only" htmlFor="metric-window">
        Window
      </label>
      <select
        id="metric-window"
        value={preset}
        onChange={(event) => onPresetChange(event.target.value)}
        className="rounded-md border border-(--stitch-outline) bg-(--stitch-surface-low) px-3 py-2 text-sm text-(--stitch-on-surface) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)"
      >
        {windows.map((window) => (
          <option key={window.id} value={window.id}>
            {window.label}
          </option>
        ))}
      </select>
      <span
        className="text-xs text-(--stitch-on-surface-subtle)"
        title="All metrics on this page share one data cutoff (UTC, 5-minute slots)."
      >
        Cutoff {formatTime(anchor)}
      </span>
      <button
        type="button"
        onClick={onAdvance}
        className="inline-flex items-center gap-1.5 rounded-md px-2 py-1.5 text-xs font-medium text-(--stitch-primary) hover:bg-(--stitch-primary-soft)"
        title="Move the cutoff to now"
      >
        <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
        Update
      </button>
    </div>
  );
}
