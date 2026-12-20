import {
  formatMetricValue,
  type MetricTypeDefinition,
  type ThresholdSegment,
  type ThresholdVersion,
} from "@/lib/projects";

export const fieldClass =
  "block w-full rounded-md border border-(--stitch-outline) bg-(--stitch-surface-low) px-3 py-2 text-sm text-(--stitch-on-surface) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary) disabled:opacity-60";

export function formatTime(value: string) {
  return new Date(value).toLocaleString(undefined, {
    dateStyle: "medium",
    timeStyle: "short",
  });
}

/** Formats an ISO time for a `datetime-local` input in the browser's zone. */
export function toLocalInput(value: string) {
  const date = new Date(value);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

/** Index of the version in effect at `now`, or -1; versions are ordered by sequence. */
export function activeVersionIndex(
  versions: Pick<ThresholdVersion, "effectiveFrom">[],
  now = Date.now(),
) {
  let active = -1;
  versions.forEach((version, index) => {
    if (Date.parse(version.effectiveFrom) <= now) active = index;
  });
  return active;
}

/** Short timestamp: time only for today, no year for the current year. */
export function formatCompactTime(value: string, now = new Date()) {
  const date = new Date(value);
  if (date.toDateString() === now.toDateString()) {
    return date.toLocaleTimeString(undefined, { timeStyle: "short" });
  }
  return date.toLocaleString(undefined, {
    month: "short",
    day: "numeric",
    year: date.getFullYear() === now.getFullYear() ? undefined : "numeric",
    hour: "numeric",
    minute: "2-digit",
  });
}

export const bandColors = {
  A: "var(--status-success)",
  B: "var(--status-running)",
  C: "var(--status-warning)",
  D: "var(--status-failure)",
} as const;

export const stateColors: Record<string, string> = {
  good: bandColors.A,
  okay: bandColors.B,
  danger: bandColors.C,
  bad: bandColors.D,
};

type Band = { grade: keyof typeof bandColors; y1: number; y2: number };

/** Grade regions of one policy segment between yMin and yMax. */
export function segmentBands(
  segment: ThresholdSegment,
  yMin: number,
  yMax: number,
): Band[] {
  if (
    segment.disabled ||
    segment.a === undefined ||
    segment.b === undefined ||
    segment.c === undefined
  ) {
    return [];
  }
  const { a, b, c } = segment;
  const bands: Band[] =
    segment.direction === "lower"
      ? [
          { grade: "A", y1: yMin, y2: a },
          { grade: "B", y1: a, y2: b },
          { grade: "C", y1: b, y2: c },
          { grade: "D", y1: c, y2: yMax },
        ]
      : [
          { grade: "A", y1: a, y2: yMax },
          { grade: "B", y1: b, y2: a },
          { grade: "C", y1: c, y2: b },
          { grade: "D", y1: yMin, y2: c },
        ];
  return bands
    .map((band) => ({
      ...band,
      y1: Math.max(yMin, Math.min(yMax, band.y1)),
      y2: Math.max(yMin, Math.min(yMax, band.y2)),
    }))
    .filter((band) => band.y2 > band.y1);
}

/** A human-readable rule for each grade of a threshold version. */
export function describeThreshold(
  version: Pick<ThresholdVersion, "disabled" | "direction" | "a" | "b" | "c">,
  unit: MetricTypeDefinition["unit"],
): string {
  if (version.disabled || version.a === undefined) return "Grading disabled";
  const f = (value?: number) => formatMetricValue(value ?? null, unit);
  return version.direction === "lower"
    ? `A ≤ ${f(version.a)} · B ≤ ${f(version.b)} · C ≤ ${f(version.c)} · D > ${f(version.c)}`
    : `A ≥ ${f(version.a)} · B ≥ ${f(version.b)} · C ≥ ${f(version.c)} · D < ${f(version.c)}`;
}
