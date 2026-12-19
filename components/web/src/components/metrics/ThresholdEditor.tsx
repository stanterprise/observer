import { useState } from "react";
import { History, ShieldCheck } from "lucide-react";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/Card";
import { ErrorPanel, Field } from "./ConfigDialogs";
import { describeThreshold, fieldClass, formatTime } from "./format";
import {
  appendThreshold,
  type MetricTypeDefinition,
  type ThresholdVersion,
} from "@/lib/projects";

const unitLabel: Record<MetricTypeDefinition["unit"], string> = {
  percent: "%",
  count: "count",
  milliseconds: "ms",
};

export function ThresholdEditor({
  metricId,
  type,
  versions,
  onChanged,
}: {
  metricId: string;
  type: MetricTypeDefinition;
  versions: ThresholdVersion[];
  onChanged: () => Promise<void>;
}) {
  const latest = versions.at(-1);
  const active = latest && !latest.disabled ? latest : undefined;
  const [direction, setDirection] = useState<"higher" | "lower">(
    active?.direction ?? (type.defaultDirection || "higher"),
  );
  const [a, setA] = useState(active?.a?.toString() ?? "");
  const [b, setB] = useState(active?.b?.toString() ?? "");
  const [c, setC] = useState(active?.c?.toString() ?? "");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const submit = async (disabled: boolean) => {
    setSaving(true);
    setError(null);
    setNotice(null);
    try {
      const expectedSequence = latest?.sequence ?? 0;
      await appendThreshold(
        metricId,
        disabled
          ? { disabled: true, expectedSequence }
          : {
              disabled: false,
              direction,
              a: Number(a),
              b: Number(b),
              c: Number(c),
              expectedSequence,
            },
      );
      setNotice(
        disabled
          ? "Grading disabled from now on. Earlier grades keep their policies."
          : "New policy saved. It applies from now on; earlier periods keep their policies.",
      );
    } catch (failure) {
      setError(failure);
    } finally {
      setSaving(false);
      await onChanged();
    }
  };

  const numbersValid = [a, b, c].every(
    (value) => value.trim() !== "" && Number.isFinite(Number(value)),
  );
  const orderHint =
    direction === "higher"
      ? "Higher is better: A > B > C. Values below C grade D."
      : "Lower is better: A < B < C. Values above C grade D.";

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-lg">
          <ShieldCheck className="h-5 w-5 text-(--stitch-primary)" />
          Thresholds
        </CardTitle>
        <p className="text-sm text-(--stitch-on-surface-muted)">
          Each change creates a new version effective from now. Historical
          points keep the policy that was active at their end.
        </p>
      </CardHeader>
      <CardContent className="space-y-4">
        <p className="text-sm text-(--stitch-on-surface)">
          <span className="font-medium">Current: </span>
          {latest
            ? describeThreshold(latest, type.unit)
            : "Unrated — no policy configured"}
        </p>
        <div className="grid gap-3 sm:grid-cols-4">
          <Field label="Direction">
            {(id) => (
              <select
                id={id}
                className={fieldClass}
                value={direction}
                onChange={(event) =>
                  setDirection(event.target.value as "higher" | "lower")
                }
              >
                <option value="higher">Higher is better</option>
                <option value="lower">Lower is better</option>
              </select>
            )}
          </Field>
          {(
            [
              ["A cutoff", a, setA],
              ["B cutoff", b, setB],
              ["C cutoff", c, setC],
            ] as const
          ).map(([label, value, setValue]) => (
            <Field key={label} label={`${label} (${unitLabel[type.unit]})`}>
              {(id) => (
                <input
                  id={id}
                  className={fieldClass}
                  inputMode="decimal"
                  value={value}
                  onChange={(event) => setValue(event.target.value)}
                />
              )}
            </Field>
          ))}
        </div>
        <p className="text-xs text-(--stitch-on-surface-subtle)">{orderHint}</p>
        <div className="flex flex-wrap gap-2">
          <button
            type="button"
            disabled={saving || !numbersValid}
            onClick={() => void submit(false)}
            className="inline-flex items-center gap-2 rounded-md bg-(--stitch-primary) px-4 py-2 text-sm font-medium text-(--stitch-on-primary) transition-all hover:brightness-105 disabled:opacity-60"
          >
            {saving ? "Saving…" : "Save new version"}
          </button>
          {active && (
            <button
              type="button"
              disabled={saving}
              onClick={() => void submit(true)}
              className="inline-flex items-center gap-2 rounded-md border border-(--stitch-outline) px-4 py-2 text-sm font-medium text-(--stitch-on-surface) hover:bg-(--stitch-surface-highest) disabled:opacity-60"
            >
              Disable grading
            </button>
          )}
        </div>
        {notice && (
          <p role="status" className="text-sm text-(--status-success)">
            {notice}
          </p>
        )}
        <ErrorPanel error={error} />
        {versions.length > 0 && (
          <div className="space-y-2">
            <h3 className="flex items-center gap-1.5 text-sm font-medium text-(--stitch-on-surface)">
              <History className="h-4 w-4" />
              Version history
            </h3>
            <ol className="divide-y divide-(--stitch-outline) rounded-md border border-(--stitch-outline) text-sm">
              {[...versions].reverse().map((version) => (
                <li
                  key={version.id}
                  className="flex flex-wrap items-center justify-between gap-2 px-3 py-2"
                >
                  <span className="text-(--stitch-on-surface)">
                    v{version.sequence} ·{" "}
                    {describeThreshold(version, type.unit)}
                  </span>
                  <span className="text-xs text-(--stitch-on-surface-subtle)">
                    effective {formatTime(version.effectiveFrom)}
                  </span>
                </li>
              ))}
            </ol>
          </div>
        )}
      </CardContent>
    </Card>
  );
}
