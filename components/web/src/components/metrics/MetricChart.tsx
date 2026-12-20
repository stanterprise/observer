import {
  CartesianGrid,
  ComposedChart,
  Line,
  ReferenceArea,
  ReferenceLine,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from "recharts";
import {
  formatMetricValue,
  type MetricEvaluation,
  type SeriesPoint,
} from "@/lib/projects";
import { bandColors, segmentBands, stateColors } from "./format";

type ChartPoint = {
  x: number;
  value: number | null;
  point: SeriesPoint;
};

function formatAxisTime(value: number, resolution: string) {
  const date = new Date(value);
  return resolution === "hour"
    ? date.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" })
    : date.toLocaleDateString(undefined, { month: "short", day: "numeric" });
}

/** Shared plot model: points, time domain and a y-range covering values and cutoffs. */
function chartModel(evaluation: MetricEvaluation, fit = false) {
  const unit = evaluation.unit;
  const start = Date.parse(evaluation.window.start);
  const end = Date.parse(evaluation.window.cutoff);
  const data: ChartPoint[] = (evaluation.series ?? []).map((point) => ({
    x: Date.parse(point.start),
    value: point.status === "ok" ? point.value : null,
    point,
  }));
  const cutoffs = evaluation.thresholds.flatMap((segment) =>
    segment.disabled ? [] : [segment.a, segment.b, segment.c],
  );
  const observed = [...data.map((item) => item.value), ...cutoffs].filter(
    (value): value is number => typeof value === "number",
  );
  let yMin = 0;
  let yMax =
    unit === "percent"
      ? 100
      : Math.max(1, ...observed.map((value) => value * 1.15));
  if (fit && observed.length > 0) {
    // Zoom to the observed values and cutoffs so small changes stay visible.
    const low = Math.min(...observed);
    const high = Math.max(...observed);
    const pad = (high - low || Math.max(Math.abs(high) * 0.1, 1)) * 0.15;
    yMin = Math.max(0, low - pad);
    yMax = unit === "percent" ? Math.min(100, high + pad) : high + pad;
  }
  return {
    unit,
    start,
    end,
    data,
    yMin,
    yMax,
    empty: data.every((item) => item.value === null),
  };
}

/** Threshold grade regions per policy segment, so policy changes show as steps. */
function thresholdAreas(
  evaluation: MetricEvaluation,
  model: ReturnType<typeof chartModel>,
  opacity: number,
) {
  return evaluation.thresholds.flatMap((segment) =>
    segmentBands(segment, model.yMin, model.yMax).map((band) => (
      <ReferenceArea
        key={`${segment.versionId}-${segment.from}-${band.grade}`}
        x1={Math.max(model.start, Date.parse(segment.from))}
        x2={Math.min(model.end, Date.parse(segment.to))}
        y1={band.y1}
        y2={band.y2}
        fill={bandColors[band.grade]}
        fillOpacity={opacity}
        strokeOpacity={0}
        ifOverflow="hidden"
      />
    )),
  );
}

function gradeDot(radius: number) {
  return function GradeDot(props: {
    cx?: number;
    cy?: number;
    payload?: ChartPoint;
    index?: number;
  }) {
    const { cx, cy, payload, index } = props;
    if (cx === undefined || cy === undefined || payload?.value === null) {
      return <g key={`dot-${index}`} />;
    }
    const color =
      stateColors[payload?.point.evaluation.state ?? ""] ??
      "var(--stitch-primary)";
    return (
      <circle
        key={`dot-${index}`}
        cx={cx}
        cy={cy}
        r={radius}
        fill={color}
        stroke="var(--stitch-surface-card)"
        strokeWidth={1}
      />
    );
  };
}

function PointTooltip({
  item,
  unit,
  compact,
}: {
  item?: ChartPoint;
  unit: MetricEvaluation["unit"];
  compact?: boolean;
}) {
  if (!item) return null;
  const { point } = item;
  return (
    <div className="space-y-1 rounded-md border border-(--stitch-outline) bg-(--stitch-surface-card) px-3 py-2 text-xs text-(--stitch-on-surface) shadow-md">
      <div className="font-medium">
        {compact
          ? new Date(point.start).toLocaleDateString(undefined, {
              month: "short",
              day: "numeric",
              hour: "numeric",
            })
          : `${new Date(point.start).toLocaleString()} – ${new Date(point.end).toLocaleString()}`}
      </div>
      <div>
        {point.status === "no_data"
          ? "No data"
          : formatMetricValue(point.value, unit)}
        {point.evaluation.grade && ` · grade ${point.evaluation.grade}`}
        {!point.evaluation.grade && point.status === "ok" && " · unrated"}
      </div>
      <div className="text-(--stitch-on-surface-muted)">
        {point.matchedRunCount} runs
        {!compact && ` · ${point.sampleCount} samples`}
      </div>
    </div>
  );
}

/** Compact trend for scorecards: values over the window on top of threshold bands. */
export function MetricSparkline({
  evaluation,
}: {
  evaluation: MetricEvaluation;
}) {
  const model = chartModel(evaluation, true);
  if (model.empty) {
    return (
      <div className="flex h-full items-center justify-center text-xs text-(--stitch-on-surface-subtle)">
        No data in this window
      </div>
    );
  }
  return (
    <div className="h-full w-full" data-testid="metric-sparkline">
      <ResponsiveContainer width="100%" height="100%">
        <ComposedChart
          data={model.data}
          margin={{ top: 4, right: 4, bottom: 4, left: 4 }}
        >
          {thresholdAreas(evaluation, model, 0.16)}
          {evaluation.thresholds
            .filter((segment) => Date.parse(segment.from) > model.start)
            .map((segment) => (
              <ReferenceLine
                key={`change-${segment.versionId}-${segment.from}`}
                x={Date.parse(segment.from)}
                stroke="var(--stitch-on-surface-subtle)"
                strokeDasharray="2 3"
              />
            ))}
          <XAxis
            dataKey="x"
            type="number"
            scale="time"
            domain={[model.start, model.end]}
            hide
          />
          <YAxis domain={[model.yMin, model.yMax]} hide />
          <Tooltip
            cursor={{ stroke: "var(--stitch-outline)" }}
            content={({ active, payload }) =>
              active ? (
                <PointTooltip
                  item={payload?.[0]?.payload as ChartPoint | undefined}
                  unit={model.unit}
                  compact
                />
              ) : null
            }
          />
          <Line
            type="linear"
            dataKey="value"
            stroke="var(--stitch-primary)"
            strokeWidth={1.75}
            connectNulls
            isAnimationActive={false}
            dot={gradeDot(2.25)}
          />
        </ComposedChart>
      </ResponsiveContainer>
    </div>
  );
}

export function MetricChart({ evaluation }: { evaluation: MetricEvaluation }) {
  const model = chartModel(evaluation);
  const { unit, start, end, data, yMin, yMax } = model;

  if (model.empty) {
    return (
      <div className="flex h-64 items-center justify-center text-sm text-(--stitch-on-surface-muted)">
        No eligible observations in this window.
      </div>
    );
  }

  return (
    <div className="h-72 w-full" data-testid="metric-chart">
      <ResponsiveContainer width="100%" height="100%">
        <ComposedChart
          data={data}
          margin={{ top: 8, right: 16, bottom: 0, left: 8 }}
        >
          <CartesianGrid strokeDasharray="3 3" stroke="var(--stitch-outline)" />
          {thresholdAreas(evaluation, model, 0.09)}
          {evaluation.thresholds
            .filter((segment) => Date.parse(segment.from) > start)
            .map((segment) => (
              <ReferenceLine
                key={`change-${segment.versionId}-${segment.from}`}
                x={Date.parse(segment.from)}
                stroke="var(--stitch-on-surface-subtle)"
                strokeDasharray="2 4"
              />
            ))}
          <XAxis
            dataKey="x"
            type="number"
            scale="time"
            domain={[start, end]}
            tickFormatter={(value: number) =>
              formatAxisTime(value, evaluation.window.resolution)
            }
            stroke="var(--stitch-on-surface-subtle)"
            fontSize={12}
          />
          <YAxis
            domain={[yMin, yMax]}
            tickFormatter={(value: number) => formatMetricValue(value, unit)}
            stroke="var(--stitch-on-surface-subtle)"
            fontSize={12}
            width={72}
          />
          <Tooltip
            content={({ active, payload }) =>
              active ? (
                <PointTooltip
                  item={payload?.[0]?.payload as ChartPoint | undefined}
                  unit={unit}
                />
              ) : null
            }
          />
          <Line
            type="linear"
            dataKey="value"
            stroke="var(--stitch-primary)"
            strokeWidth={2}
            connectNulls={false}
            isAnimationActive={false}
            dot={gradeDot(3.5)}
          />
        </ComposedChart>
      </ResponsiveContainer>
    </div>
  );
}
