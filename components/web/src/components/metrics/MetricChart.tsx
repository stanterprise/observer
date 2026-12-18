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

export function MetricChart({ evaluation }: { evaluation: MetricEvaluation }) {
  const series = evaluation.series ?? [];
  const unit = evaluation.unit;
  const start = Date.parse(evaluation.window.start);
  const end = Date.parse(evaluation.window.cutoff);
  const data: ChartPoint[] = series.map((point) => ({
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
  const yMin = 0;
  const yMax =
    unit === "percent"
      ? 100
      : Math.max(1, ...observed.map((value) => value * 1.15));

  if (data.every((item) => item.value === null)) {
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
          {evaluation.thresholds.flatMap((segment) =>
            segmentBands(segment, yMin, yMax).map((band) => (
              <ReferenceArea
                key={`${segment.versionId}-${segment.from}-${band.grade}`}
                x1={Math.max(start, Date.parse(segment.from))}
                x2={Math.min(end, Date.parse(segment.to))}
                y1={band.y1}
                y2={band.y2}
                fill={bandColors[band.grade]}
                fillOpacity={0.09}
                strokeOpacity={0}
                ifOverflow="hidden"
              />
            )),
          )}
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
            content={({ active, payload }) => {
              const item = payload?.[0]?.payload as ChartPoint | undefined;
              if (!active || !item) return null;
              const { point } = item;
              return (
                <div className="space-y-1 rounded-md border border-(--stitch-outline) bg-(--stitch-surface-card) px-3 py-2 text-xs text-(--stitch-on-surface) shadow-md">
                  <div className="font-medium">
                    {new Date(point.start).toLocaleString()} –{" "}
                    {new Date(point.end).toLocaleString()}
                  </div>
                  <div>
                    {point.status === "no_data"
                      ? "No data"
                      : formatMetricValue(point.value, unit)}
                    {point.evaluation.grade &&
                      ` · grade ${point.evaluation.grade}`}
                    {!point.evaluation.grade &&
                      point.status === "ok" &&
                      " · unrated"}
                  </div>
                  <div className="text-(--stitch-on-surface-muted)">
                    {point.matchedRunCount} runs · {point.sampleCount} samples
                  </div>
                </div>
              );
            }}
          />
          <Line
            type="linear"
            dataKey="value"
            stroke="var(--stitch-primary)"
            strokeWidth={2}
            connectNulls={false}
            isAnimationActive={false}
            dot={(props: {
              cx?: number;
              cy?: number;
              payload?: ChartPoint;
              index?: number;
            }) => {
              const { cx, cy, payload, index } = props;
              if (
                cx === undefined ||
                cy === undefined ||
                payload?.value === null
              ) {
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
                  r={3.5}
                  fill={color}
                  stroke="var(--stitch-surface-card)"
                  strokeWidth={1}
                />
              );
            }}
          />
        </ComposedChart>
      </ResponsiveContainer>
    </div>
  );
}
