import { useState } from "react";
import { Link } from "react-router-dom";
import { Tag, X } from "lucide-react";
import Dialog from "./Dialog";
import { apiUrl } from "@/lib/config";
import type { Marker, TestRun } from "@/types/testRun";
import { markerIdentity, markerStatsLink } from "@/lib/markers";

export type MarkerMutationResult = {
  modified: number;
  runs: { runId: string; markers: Marker[] }[];
  missingRunIds: string[];
};

export function MarkerLabel({ marker }: { marker: Marker }) {
  return (
    <span className="min-w-0 whitespace-pre-wrap [overflow-wrap:anywhere]">
      <span>{marker.key}</span>
      {marker.value !== "" && (
        <>
          <span className="px-1 text-(--stitch-on-surface-muted)">=</span>
          <span className="font-semibold">{marker.value}</span>
        </>
      )}
    </span>
  );
}

export function MarkerChips({ markers }: { markers: Marker[] }) {
  return (
    <div className="flex flex-wrap gap-2">
      {markers.map((marker) => (
        <Link
          key={markerIdentity(marker)}
          to={markerStatsLink(marker)}
          aria-label={`${marker.value === "" ? "Standalone" : "Structured"} marker ${marker.key}${marker.value === "" ? "" : ` equals ${marker.value}`}`}
          className="inline-flex max-w-full min-w-0 items-center gap-1 rounded px-2 py-1 text-xs bg-(--stitch-primary-soft) text-(--stitch-primary) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)"
        >
          <Tag className="h-3 w-3 shrink-0" />
          <MarkerLabel marker={marker} />
        </Link>
      ))}
      {markers.length === 0 && (
        <span className="text-sm text-(--stitch-on-surface-muted)">
          No markers
        </span>
      )}
    </div>
  );
}

export function MarkerEditor({
  runs,
  onUpdated,
}: {
  runs: TestRun[];
  onUpdated: (result: MarkerMutationResult) => void;
}) {
  const [open, setOpen] = useState(false);
  const [key, setKey] = useState("");
  const [value, setValue] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const normalized = { key: key.trim(), value: value.trim() };
  const invalid =
    normalized.key.includes("\0") || normalized.value.includes("\0")
      ? "Markers cannot contain null characters."
      : key.length > 0 && !normalized.key
        ? "A nonempty key is required."
        : null;
  const duplicate =
    runs.length > 0 &&
    runs.every((run) =>
      run.markers.some(
        (marker) => markerIdentity(marker) === markerIdentity(normalized),
      ),
    );
  const stored = new Map<string, Marker>();
  runs.forEach((run) =>
    run.markers.forEach((marker) => stored.set(markerIdentity(marker), marker)),
  );

  const mutate = async (marker: Marker, add: boolean) => {
    setPending(true);
    setError(null);
    setNotice(null);
    try {
      const response = await fetch(apiUrl("/runs/markers"), {
        method: add ? "POST" : "DELETE",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ runIds: runs.map((run) => run.id), marker }),
      });
      if (!response.ok) {
        throw new Error(
          `Failed to ${add ? "add" : "remove"} marker (${response.status})`,
        );
      }
      const result: MarkerMutationResult = await response.json();
      onUpdated(result);
      const changed = `Changed markers on ${result.modified} run${result.modified === 1 ? "" : "s"}.`;
      if (result.missingRunIds.length > 0) {
        setNotice(
          `${changed} Missing runs: ${result.missingRunIds.join(", ")}`,
        );
      } else {
        setNotice(changed);
      }
      if (add && result.runs.length > 0) {
        setKey("");
        setValue("");
      }
    } catch (err) {
      console.error("Marker mutation failed:", err);
      setError(err instanceof Error ? err.message : "Marker mutation failed");
    } finally {
      setPending(false);
    }
  };

  return (
    <div className="space-y-2">
      <button
        type="button"
        onClick={() => setOpen(true)}
        disabled={runs.length === 0}
        className="inline-flex items-center gap-2 rounded px-3 py-2 text-sm bg-(--stitch-primary-soft) text-(--stitch-primary) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)"
      >
        <Tag className="h-4 w-4" />
        Manage Markers
      </button>
      {!open && notice && (
        <p role="status" className="text-sm text-(--stitch-on-surface-muted)">
          {notice}
        </p>
      )}
      {open && (
        <Dialog
          title={`Markers for ${runs.length} run${runs.length === 1 ? "" : "s"}`}
          description="Add a key and optional string value, or remove one existing Marker. Empty values are standalone Markers."
          onCancel={() => {
            if (!pending) setOpen(false);
          }}
          onConfirm={() => void mutate(normalized, true)}
          confirmDisabled={
            !normalized.key || duplicate || pending || invalid !== null
          }
          disabled={pending}
          onSuccessButtonContent={pending ? "Saving..." : "Add Marker"}
          showCloseButton
        >
          <div className="space-y-3">
            <label className="block text-sm">
              Key
              <input
                autoFocus
                value={key}
                onChange={(event) => setKey(event.target.value)}
                disabled={pending}
                className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)"
              />
            </label>
            <label className="block text-sm">
              Value (optional)
              <input
                value={value}
                onChange={(event) => setValue(event.target.value)}
                disabled={pending}
                className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)"
              />
            </label>
            {duplicate && (
              <p
                role="status"
                className="text-sm text-(--stitch-on-surface-muted)"
              >
                Already assigned to every selected run.
              </p>
            )}
            {invalid && (
              <p role="alert" className="text-sm text-(--status-failure)">
                {invalid}
              </p>
            )}
            {error && (
              <p role="alert" className="text-sm text-(--status-failure)">
                {error}
              </p>
            )}
            {notice && (
              <p
                role="status"
                className="text-sm text-(--stitch-on-surface-muted)"
              >
                {notice}
              </p>
            )}
            <div className="max-h-64 overflow-auto space-y-2">
              {[...stored.values()].map((marker) => (
                <div
                  key={markerIdentity(marker)}
                  className="flex items-center justify-between gap-3 rounded bg-(--stitch-surface-low) p-2 text-sm"
                >
                  <MarkerLabel marker={marker} />
                  <button
                    type="button"
                    disabled={pending}
                    onClick={() => void mutate(marker, false)}
                    aria-label={`Remove marker ${marker.key}${marker.value === "" ? "" : ` equals ${marker.value}`} from selected runs`}
                    className="shrink-0 rounded p-2 text-(--status-failure) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)"
                  >
                    <X className="h-4 w-4" />
                  </button>
                </div>
              ))}
            </div>
          </div>
        </Dialog>
      )}
    </div>
  );
}
