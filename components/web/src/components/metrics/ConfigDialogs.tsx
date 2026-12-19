import { useEffect, useId, useState, type ReactNode } from "react";
import { AlertCircle, FolderTree, Gauge } from "lucide-react";
import Dialog from "@/components/Dialog";
import { fieldClass } from "./format";
import {
  filterDisplayName,
  listFilters,
  type SavedFilter,
} from "@/lib/filters";
import {
  ApiError,
  eligibleParents,
  errorMessage,
  getMetricCatalog,
  listProjects,
  projectPath,
  type MetricInput,
  type MetricSummary,
  type MetricTypeDefinition,
  type Project,
  type ProjectInput,
  type ProjectSummary,
} from "@/lib/projects";

export function Field({
  label,
  children,
  hint,
}: {
  label: string;
  children: (id: string) => ReactNode;
  hint?: ReactNode;
}) {
  const id = useId();
  return (
    <div className="space-y-1.5">
      <label
        htmlFor={id}
        className="block text-sm font-medium text-(--stitch-on-surface)"
      >
        {label}
      </label>
      {children(id)}
      {hint && (
        <p className="text-xs text-(--stitch-on-surface-subtle)">{hint}</p>
      )}
    </div>
  );
}

export function ErrorPanel({ error }: { error: unknown }) {
  if (!error) return null;
  const diagnostics =
    error instanceof ApiError ? (error.body.diagnostics ?? []) : [];
  return (
    <div
      role="alert"
      className="space-y-1 rounded-md border border-(--status-failure-border) bg-(--status-failure-soft) p-3 text-sm text-(--status-failure)"
    >
      <div className="flex items-center gap-2 font-medium">
        <AlertCircle className="h-4 w-4 shrink-0" />
        {errorMessage(error, "Request failed")}
      </div>
      {diagnostics.length > 0 && (
        <ul className="list-disc space-y-0.5 pl-10 text-xs">
          {diagnostics.map((diagnostic, index) => (
            <li key={index}>{diagnostic.message}</li>
          ))}
        </ul>
      )}
    </div>
  );
}

export function ProjectDialog({
  title,
  confirmLabel,
  project,
  defaultParentId,
  onClose,
  onSave,
}: {
  title: string;
  confirmLabel: string;
  project?: Project;
  defaultParentId?: string | null;
  onClose: () => void;
  onSave: (input: ProjectInput) => Promise<void>;
}) {
  const [name, setName] = useState(project?.name ?? "");
  const [description, setDescription] = useState(project?.description ?? "");
  const [parentId, setParentId] = useState<string>(
    project ? (project.parentId ?? "") : (defaultParentId ?? ""),
  );
  const [projects, setProjects] = useState<ProjectSummary[] | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);

  useEffect(() => {
    listProjects()
      .then((list) => setProjects(list.projects))
      .catch((failure) => setError(failure));
  }, []);

  const parents = projects
    ? eligibleParents(projects, project?.id ?? null)
        .map((candidate) => ({
          id: candidate.id,
          label: projectPath(projects, candidate),
        }))
        .sort((left, right) => left.label.localeCompare(right.label))
    : [];

  const save = async () => {
    setSaving(true);
    setError(null);
    try {
      await onSave({
        name: name.trim(),
        description: description.trim() || null,
        parentId: parentId || null,
      });
    } catch (failure) {
      setError(failure);
      setSaving(false);
    }
  };

  return (
    <Dialog
      title={title}
      icon={<FolderTree className="h-5 w-5" />}
      size="lg"
      disabled={saving}
      confirmDisabled={saving || !name.trim()}
      onConfirm={() => void save()}
      onCancel={() => !saving && onClose()}
      onSuccessButtonContent={saving ? "Saving…" : confirmLabel}
    >
      <div className="space-y-4">
        <Field label="Name">
          {(id) => (
            <input
              id={id}
              className={fieldClass}
              value={name}
              maxLength={200}
              autoFocus
              onChange={(event) => setName(event.target.value)}
            />
          )}
        </Field>
        <Field label="Description">
          {(id) => (
            <textarea
              id={id}
              className={fieldClass}
              rows={2}
              value={description}
              onChange={(event) => setDescription(event.target.value)}
            />
          )}
        </Field>
        <Field
          label="Parent project"
          hint="Nesting is organizational: a parent does not inherit or roll up its children's metrics."
        >
          {(id) => (
            <select
              id={id}
              className={fieldClass}
              value={parentId}
              disabled={!projects}
              onChange={(event) => setParentId(event.target.value)}
            >
              <option value="">None (top level)</option>
              {parents.map((parent) => (
                <option key={parent.id} value={parent.id}>
                  {parent.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        <ErrorPanel error={error} />
      </div>
    </Dialog>
  );
}

export function MetricDialog({
  title,
  confirmLabel,
  metric,
  onClose,
  onSave,
}: {
  title: string;
  confirmLabel: string;
  metric?: MetricSummary;
  onClose: () => void;
  onSave: (input: MetricInput & { projectId?: string }) => Promise<void>;
}) {
  const [name, setName] = useState(metric?.name ?? "");
  const [description, setDescription] = useState(metric?.description ?? "");
  const [filterId, setFilterId] = useState(metric?.filterId ?? "");
  const [type, setType] = useState(metric?.type ?? "");
  const [projectId, setProjectId] = useState(metric?.projectId ?? "");
  const [filters, setFilters] = useState<SavedFilter[] | null>(null);
  const [types, setTypes] = useState<MetricTypeDefinition[]>([]);
  const [projects, setProjects] = useState<ProjectSummary[] | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);

  useEffect(() => {
    listFilters()
      .then(setFilters)
      .catch((failure) => setError(failure));
    getMetricCatalog()
      .then((catalog) => {
        setTypes(catalog.types);
        setType((current) => current || catalog.types[0]?.id || "");
      })
      .catch((failure) => setError(failure));
    if (metric) {
      listProjects()
        .then((list) => setProjects(list.projects))
        .catch((failure) => setError(failure));
    }
  }, [metric]);

  const selectedType = types.find((candidate) => candidate.id === type);
  const runFilters = (filters ?? []).filter(
    (filter) => filter.scope === (selectedType?.scope ?? "runs"),
  );

  const save = async () => {
    setSaving(true);
    setError(null);
    try {
      await onSave({
        name: name.trim(),
        description: description.trim() || null,
        filterId,
        type,
        ...(metric && projectId !== metric.projectId ? { projectId } : {}),
      });
    } catch (failure) {
      setError(failure);
      setSaving(false);
    }
  };

  return (
    <Dialog
      title={title}
      icon={<Gauge className="h-5 w-5" />}
      size="lg"
      disabled={saving}
      confirmDisabled={saving || !name.trim() || !filterId || !type}
      onConfirm={() => void save()}
      onCancel={() => !saving && onClose()}
      onSuccessButtonContent={saving ? "Saving…" : confirmLabel}
    >
      <div className="space-y-4">
        <Field label="Name">
          {(id) => (
            <input
              id={id}
              className={fieldClass}
              value={name}
              maxLength={200}
              autoFocus
              onChange={(event) => setName(event.target.value)}
            />
          )}
        </Field>
        <Field
          label="Metric type"
          hint={
            metric
              ? "The type of an existing metric cannot change; create a new metric instead."
              : selectedType?.description
          }
        >
          {(id) => (
            <select
              id={id}
              className={fieldClass}
              value={type}
              disabled={Boolean(metric) || types.length === 0}
              onChange={(event) => setType(event.target.value)}
            >
              {types.map((candidate) => (
                <option key={candidate.id} value={candidate.id}>
                  {candidate.displayName}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field
          label="Filter"
          hint="The saved filter selects the runs this metric measures. Changing it recalculates history against the new population."
        >
          {(id) => (
            <select
              id={id}
              className={fieldClass}
              value={filterId}
              disabled={!filters}
              onChange={(event) => setFilterId(event.target.value)}
            >
              <option value="" disabled>
                {filters && runFilters.length === 0
                  ? "No saved run filters — create one in Filters"
                  : "Select a filter"}
              </option>
              {runFilters.map((filter) => (
                <option key={filter.id} value={filter.id}>
                  {filterDisplayName(filter)}
                </option>
              ))}
            </select>
          )}
        </Field>
        {metric && (
          <Field
            label="Project"
            hint="Moving a metric changes where it is organized, not what it measures."
          >
            {(id) => (
              <select
                id={id}
                className={fieldClass}
                value={projectId}
                disabled={!projects}
                onChange={(event) => setProjectId(event.target.value)}
              >
                {(projects ?? [])
                  .map((candidate) => ({
                    id: candidate.id,
                    label: projectPath(projects ?? [], candidate),
                  }))
                  .sort((left, right) => left.label.localeCompare(right.label))
                  .map((candidate) => (
                    <option key={candidate.id} value={candidate.id}>
                      {candidate.label}
                    </option>
                  ))}
              </select>
            )}
          </Field>
        )}
        <Field label="Description">
          {(id) => (
            <textarea
              id={id}
              className={fieldClass}
              rows={2}
              value={description}
              onChange={(event) => setDescription(event.target.value)}
            />
          )}
        </Field>
        <ErrorPanel error={error} />
      </div>
    </Dialog>
  );
}
