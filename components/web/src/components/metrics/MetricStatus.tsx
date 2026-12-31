import { Link } from "react-router-dom";
import { AlertCircle, Clock, LoaderCircle, RefreshCw } from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import { cn } from "@/lib/utils";
import { formatCompactTime, formatTime } from "./format";
import { MetricSparkline } from "./MetricChart";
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

/** Full cutoff and calculation times, for tooltips. */
function calculationDetail(evaluation: MetricEvaluation) {
  const { calculation, window } = evaluation;
  const parts = [`Data up to ${formatTime(window.cutoff)}`];
  if (calculation.calculatedAt) {
    parts.push(`calculated ${formatTime(calculation.calculatedAt)}`);
  }
  return parts.join(" · ");
}

/** Stale, refreshing and failed-refresh markers; renders nothing for a fresh result. */
function FreshnessMarkers({
  evaluation,
  iconOnly = false,
}: {
  evaluation: MetricEvaluation;
  iconOnly?: boolean;
}) {
  const { calculation } = evaluation;
  const marker = (text: string) =>
    iconOnly ? <span className="sr-only">{text}</span> : text;
  return (
    <>
      {calculation.freshness === "stale" && (
        <span
          className="inline-flex items-center gap-1 font-medium text-(--status-warning)"
          title={`Stale · ${calculationDetail(evaluation)}`}
        >
          <Clock className="h-3.5 w-3.5" aria-hidden="true" />
          {marker("Stale")}
        </span>
      )}
      {calculation.state === "refreshing" && (
        <span
          className="inline-flex items-center gap-1 text-(--stitch-primary)"
          title="Refreshing in the background"
        >
          <RefreshCw className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
          {marker("Refreshing")}
        </span>
      )}
      {calculation.state === "error" && (
        <span
          className="inline-flex items-center gap-1 font-medium text-(--status-failure)"
          title={calculation.error ?? "Last refresh failed"}
        >
          <AlertCircle className="h-3.5 w-3.5" aria-hidden="true" />
          {marker("Last refresh failed")}
        </span>
      )}
    </>
  );
}

/** Compact freshness line: state markers plus one short "updated" time; details on hover. */
export function CalculationStatus({
  evaluation,
}: {
  evaluation: MetricEvaluation;
}) {
  const updated =
    evaluation.calculation.calculatedAt ?? evaluation.window.cutoff;
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-(--stitch-on-surface-subtle)">
      <FreshnessMarkers evaluation={evaluation} />
      <span title={calculationDetail(evaluation)}>
        Updated {formatCompactTime(updated)}
      </span>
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
          : formatMetricValue(summary.value, unit, 2)}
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
          Showing the previous result (as of{" "}
          {formatCompactTime(state.previous.window.cutoff)}) while the current
          one loads.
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

/** Large grade letter (3 parts) over the current value (1 part). */
function GradeBlock({
  evaluation,
  unit,
  loading,
}: {
  evaluation?: MetricEvaluation;
  unit: MetricTypeDefinition["unit"];
  loading: boolean;
}) {
  const summary = evaluation?.summary;
  const grade = summary?.evaluation;
  const graded = Boolean(grade?.grade);
  const label = grade
    ? graded
      ? `Grade ${grade.grade}: ${stateLabels[grade.state]}`
      : stateLabels[grade.state]
    : "Not calculated yet";
  const title = [
    label,
    summary?.status === "ok" && "Average of chart readings",
    summary?.status === "ok" &&
      `${summary.matchedRunCount.toLocaleString()} runs`,
    evaluation && calculationDetail(evaluation),
  ]
    .filter(Boolean)
    .join(" · ");
  return (
    <div
      title={title}
      className={cn(
        "flex h-full min-w-0 flex-col overflow-hidden rounded-md border",
        graded && grade
          ? gradeStyles[grade.state]
          : "border-(--status-neutral-border) bg-(--status-neutral-soft) text-(--status-neutral)",
      )}
    >
      <div
        className="flex flex-3 items-center justify-center"
        aria-label={label}
        role="img"
      >
        {!evaluation && loading ? (
          <LoaderCircle className="h-6 w-6 animate-spin" aria-hidden="true" />
        ) : graded ? (
          <span className="text-6xl leading-none font-bold" aria-hidden="true">
            {grade?.grade}
          </span>
        ) : (
          <span
            className="text-[11px] font-semibold uppercase tracking-wide"
            aria-hidden="true"
          >
            {grade ? stateLabels[grade.state] : "—"}
          </span>
        )}
      </div>
      <div className="flex flex-1 flex-col items-center justify-center border-t border-current/20 bg-(--stitch-surface-card)/60 px-1">
        {summary?.status === "ok" && (
          <span className="text-[11px] leading-none font-medium text-(--stitch-on-surface-muted)">
            Average
          </span>
        )}
        <MetricValue
          evaluation={evaluation}
          unit={unit}
          className="max-w-full truncate text-sm"
        />
      </div>
    </div>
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
          {shown && (
            <div className="flex shrink-0 items-center gap-2 text-xs">
              <FreshnessMarkers evaluation={shown} iconOnly />
            </div>
          )}
        </div>
        <div className="grid h-36 grid-cols-[7fr_2fr] gap-3">
          <div className="min-w-0 rounded-md bg-(--stitch-surface-low)">
            {shown && <MetricSparkline evaluation={shown} />}
          </div>
          <GradeBlock
            evaluation={shown}
            unit={type?.unit ?? shown?.unit ?? "count"}
            loading={state.loading}
          />
        </div>
        <EvaluationNotices state={state} onRetry={onRetry} />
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
        title={`All metrics on this page include data up to ${formatTime(anchor)} (5-minute slots).`}
      >
        as of {formatCompactTime(anchor)}
      </span>
      <button
        type="button"
        onClick={onAdvance}
        className="inline-flex items-center gap-1.5 rounded-md px-2 py-1.5 text-xs font-medium text-(--stitch-primary) hover:bg-(--stitch-primary-soft)"
        title="Include data up to now"
      >
        <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
        Update
      </button>
    </div>
  );
}
