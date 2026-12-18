import { lazy, Suspense, useState } from "react";
import { AlertCircle, Filter } from "lucide-react";
import Dialog from "@/components/Dialog";
import { FilterRequestError, type FilterInput } from "@/lib/filters";

const OqlEditor = lazy(() => import("@/components/OqlEditor/OqlEditor"));

interface FilterDialogProps {
  title: string;
  description?: string;
  confirmLabel: string;
  initialName?: string;
  initialOql: string;
  editableOql?: boolean;
  onSave: (input: FilterInput) => Promise<void>;
  onClose: () => void;
}

export function FilterDialog({
  title,
  description,
  confirmLabel,
  initialName = "",
  initialOql,
  editableOql = false,
  onSave,
  onClose,
}: FilterDialogProps) {
  const [name, setName] = useState(initialName);
  const [oql, setOql] = useState(initialOql);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<FilterRequestError | null>(null);

  const save = async () => {
    if (saving || oql.trim() === "") return;
    setSaving(true);
    setError(null);
    try {
      await onSave({ name, oql });
    } catch (failure) {
      setError(
        failure instanceof FilterRequestError
          ? failure
          : new FilterRequestError(
              failure instanceof Error ? failure.message : "Saving failed",
            ),
      );
      setSaving(false);
    }
  };

  return (
    <Dialog
      title={title}
      description={description}
      icon={<Filter className="h-5 w-5" />}
      size={editableOql ? "xl" : "lg"}
      className="w-[min(100vw-2rem,56rem)]"
      closeOnEscape={!editableOql}
      disabled={saving}
      input={{
        label: "Name (optional)",
        value: name,
        onChange: setName,
        placeholder: "Untitled filter",
        required: false,
        autoFocus: true,
      }}
      onCancel={() => {
        if (!saving) onClose();
      }}
      onConfirm={() => void save()}
      confirmDisabled={oql.trim() === ""}
      onSuccessButtonContent={saving ? "Saving..." : confirmLabel}
    >
      <div className="space-y-2">
        <span
          id="filter-oql-label"
          className="block text-sm font-medium text-(--stitch-on-surface)"
        >
          OQL query
        </span>
        {editableOql ? (
          <Suspense
            fallback={
              <textarea
                value={oql}
                onChange={(event) => setOql(event.target.value)}
                rows={5}
                spellCheck={false}
                aria-labelledby="filter-oql-label"
                className="block w-full rounded-md bg-(--stitch-surface-low) p-3 font-mono text-sm text-(--stitch-on-surface)"
              />
            }
          >
            <OqlEditor
              value={oql}
              onChange={setOql}
              onSubmit={() => void save()}
              labelledBy="filter-oql-label"
            />
          </Suspense>
        ) : (
          <pre
            aria-labelledby="filter-oql-label"
            className="max-h-48 overflow-auto whitespace-pre-wrap break-words rounded-md bg-(--stitch-surface-low) p-3 font-mono text-sm text-(--stitch-on-surface)"
          >
            {oql}
          </pre>
        )}
      </div>
      {error && (
        <div
          role="alert"
          className="space-y-1 rounded-md border border-(--status-failure-border) bg-(--status-failure-soft) p-3 text-sm text-(--status-failure)"
        >
          <div className="flex items-center gap-2 font-medium">
            <AlertCircle className="h-4 w-4 shrink-0" />
            {error.message}
          </div>
          {error.diagnostics.length > 0 && (
            <ul className="space-y-1 pl-6">
              {error.diagnostics.map((diagnostic, index) => (
                <li key={`${diagnostic.code}-${index}`}>
                  {diagnostic.message}{" "}
                  <span className="font-mono text-xs opacity-75">
                    {diagnostic.code}
                  </span>
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
    </Dialog>
  );
}
