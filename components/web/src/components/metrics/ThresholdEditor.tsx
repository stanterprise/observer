import { useState } from "react";
import { History, ShieldCheck, Trash2 } from "lucide-react";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/Card";
import { ErrorPanel, Field } from "./ConfigDialogs";
import {
  activeVersionIndex,
  describeThreshold,
  fieldClass,
  formatTime,
  toLocalInput,
} from "./format";
import {
  appendThreshold,
  deleteThreshold,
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
  const [effective, setEffective] = useState("");
  const [confirmDelete, setConfirmDelete] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const activeIndex = activeVersionIndex(versions);
  const current = activeIndex >= 0 ? versions[activeIndex] : undefined;

  const effectiveDate = effective ? new Date(effective) : null;
  const effectiveError =
    effectiveDate && Number.isNaN(effectiveDate.getTime())
      ? "Enter a valid date and time."
      : effectiveDate &&
          latest &&
          effectiveDate.getTime() <= Date.parse(latest.effectiveFrom)
        ? `Must be after the latest version (${formatTime(latest.effectiveFrom)}).`
        : !effectiveDate && latest && activeIndex < versions.length - 1
          ? `v${latest.sequence} is scheduled for ${formatTime(latest.effectiveFrom)}. Choose a date after it, or delete it to apply a change now.`
          : null;

  const run = async (action: () => Promise<string>) => {
    setSaving(true);
    setError(null);
    setNotice(null);
    try {
      setNotice(await action());
    } catch (failure) {
      setError(failure);
    } finally {
      setSaving(false);
      setConfirmDelete(null);
      await onChanged();
    }
  };

  const submit = (disabled: boolean) =>
    run(async () => {
      const common = {
        expectedSequence: latest?.sequence ?? 0,
        ...(effectiveDate
          ? { effectiveFrom: effectiveDate.toISOString() }
          : {}),
      };
      await appendThreshold(
        metricId,
        disabled
          ? { disabled: true, ...common }
          : {
              disabled: false,
              direction,
              a: Number(a),
              b: Number(b),
              c: Number(c),
              ...common,
            },
      );
      const when = effectiveDate
        ? `from ${formatTime(effectiveDate.toISOString())}`
        : "from now on";
      setEffective("");
      return disabled
        ? `Grading disabled ${when}. Earlier periods keep their policies.`
        : `New policy saved. It applies ${when}; earlier periods keep their policies.`;
    });

  const remove = (version: ThresholdVersion) =>
    run(async () => {
      await deleteThreshold(metricId, version.id);
      return `Deleted v${version.sequence}. The previous version now covers its period.`;
    });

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
          Each change creates a new version, effective from now or from a date
          you choose after the latest version. Historical points keep the policy
          that was active at their end. Deleting a version extends the previous
          one over its period.
        </p>
      </CardHeader>
      <CardContent className="space-y-4">
        <p className="text-sm text-(--stitch-on-surface)">
          <span className="font-medium">Current: </span>
          {current
            ? describeThreshold(current, type.unit)
            : "Unrated — no policy in effect"}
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
        <div className="max-w-xs">
          <Field
            label="Effective from (optional)"
            hint={
              effectiveError ? (
                <span role="alert" className="text-(--status-failure)">
                  {effectiveError}
                </span>
              ) : (
                "Leave empty to apply now. A future date schedules the change."
              )
            }
          >
            {(id) => (
              <input
                id={id}
                type="datetime-local"
                className={fieldClass}
                value={effective}
                min={latest ? toLocalInput(latest.effectiveFrom) : undefined}
                aria-invalid={effectiveError ? true : undefined}
                onChange={(event) => setEffective(event.target.value)}
              />
            )}
          </Field>
        </div>
        <div className="flex flex-wrap gap-2">
          <button
            type="button"
            disabled={saving || !numbersValid || Boolean(effectiveError)}
            onClick={() => void submit(false)}
            className="inline-flex items-center gap-2 rounded-md bg-(--stitch-primary) px-4 py-2 text-sm font-medium text-(--stitch-on-primary) transition-all hover:brightness-105 disabled:opacity-60"
          >
            {saving ? "Saving…" : "Save new version"}
          </button>
          {active && (
            <button
              type="button"
              disabled={saving || Boolean(effectiveError)}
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
              {versions
                .map((version, index) => ({ version, index }))
                .reverse()
                .map(({ version, index }) => (
                  <li
                    key={version.id}
                    className="flex flex-wrap items-center justify-between gap-2 px-3 py-2"
                  >
                    <span className="flex items-center gap-2 text-(--stitch-on-surface)">
                      v{version.sequence} ·{" "}
                      {describeThreshold(version, type.unit)}
                      {index === activeIndex && (
                        <span className="rounded-full bg-(--status-success-soft) px-2 py-0.5 text-xs text-(--status-success)">
                          current
                        </span>
                      )}
                      {index > activeIndex && (
                        <span className="rounded-full bg-(--status-running-soft) px-2 py-0.5 text-xs text-(--status-running)">
                          scheduled
                        </span>
                      )}
                    </span>
                    <span className="flex items-center gap-2 text-xs text-(--stitch-on-surface-subtle)">
                      effective {formatTime(version.effectiveFrom)}
                      {confirmDelete === version.id ? (
                        <>
                          <button
                            type="button"
                            disabled={saving}
                            onClick={() => void remove(version)}
                            className="rounded-md bg-(--status-failure) px-2 py-1 font-medium text-white disabled:opacity-60"
                          >
                            Delete v{version.sequence}
                          </button>
                          <button
                            type="button"
                            onClick={() => setConfirmDelete(null)}
                            className="rounded-md px-2 py-1 text-(--stitch-on-surface) hover:bg-(--stitch-surface-highest)"
                          >
                            Cancel
                          </button>
                        </>
                      ) : (
                        <button
                          type="button"
                          disabled={saving}
                          onClick={() => setConfirmDelete(version.id)}
                          aria-label={`Delete threshold version ${version.sequence}`}
                          title="Delete this version"
                          className="inline-flex h-7 w-7 items-center justify-center rounded-md hover:bg-(--stitch-surface-highest) hover:text-(--status-failure) disabled:opacity-60"
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </button>
                      )}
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
