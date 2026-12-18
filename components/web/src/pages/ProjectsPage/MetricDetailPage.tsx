import { useCallback, useEffect, useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import {
  AlertCircle,
  ChevronRight,
  Gauge,
  Info,
  LoaderCircle,
  Pencil,
  RotateCw,
  Trash2,
} from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import Dialog from "@/components/Dialog";
import { PageTitle } from "@/components/PageTitle";
import { MetricDialog } from "@/components/metrics/ConfigDialogs";
import { MetricChart } from "@/components/metrics/MetricChart";
import {
  CalculationStatus,
  EvaluationNotices,
  GradeBadge,
  MetricValue,
  WindowControls,
} from "@/components/metrics/MetricStatus";
import { ThresholdEditor } from "@/components/metrics/ThresholdEditor";
import { exploreLink } from "@/lib/filters";
import {
  ApiError,
  deleteMetric,
  errorMessage,
  formatMetricValue,
  getMetric,
  listThresholds,
  updateMetric,
  type MetricSummary,
  type ThresholdVersion,
} from "@/lib/projects";
import {
  useMetricCatalog,
  useMetricEvaluation,
  useSharedAnchor,
} from "@/lib/useMetricEvaluation";
import { iconButton, secondaryButton } from "./shared";

export function MetricDetailPage() {
  const { metricId = "" } = useParams();
  const navigate = useNavigate();
  const [metric, setMetric] = useState<MetricSummary | null>(null);
  const [versions, setVersions] = useState<ThresholdVersion[]>([]);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [notFound, setNotFound] = useState(false);
  const [editing, setEditing] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const { catalog, error: catalogError } = useMetricCatalog();
  const [preset, setPreset] = useState<string | null>(null);
  const { anchor, advance } = useSharedAnchor(
    catalog?.anchorGranularitySeconds,
  );
  const activePreset = preset ?? catalog?.defaultWindow ?? "30d";
  const state = useMetricEvaluation(
    metric ? metric.id : undefined,
    activePreset,
    anchor,
  );

  useEffect(() => {
    let active = true;
    Promise.all([getMetric(metricId), listThresholds(metricId)])
      .then(([loaded, thresholds]) => {
        if (!active) return;
        setMetric(loaded);
        setVersions(thresholds);
        setLoadError(null);
      })
      .catch((failure) => {
        if (!active) return;
        if (failure instanceof ApiError && failure.status === 404) {
          setNotFound(true);
        } else {
          setLoadError(errorMessage(failure, "Failed to load metric"));
        }
      });
    return () => {
      active = false;
    };
  }, [metricId]);

  const { retry } = state;
  const reloadThresholds = useCallback(async () => {
    setVersions(await listThresholds(metricId).catch(() => versions));
    retry();
  }, [metricId, retry, versions]);

  if (notFound) {
    return (
      <div className="space-y-4 py-16 text-center text-(--stitch-on-surface-muted)">
        <PageTitle title="Metric not found" />
        <p className="font-medium text-(--stitch-on-surface)">
          Metric not found
        </p>
        <Link to="/projects" className="text-(--stitch-primary)">
          Back to projects
        </Link>
      </div>
    );
  }
  if (!metric) {
    return (
      <div className="flex items-center justify-center gap-2 py-16 text-(--stitch-on-surface-muted)">
        {loadError ? (
          <span role="alert" className="text-(--status-failure)">
            {loadError}
          </span>
        ) : (
          <>
            <LoaderCircle className="h-5 w-5 animate-spin" />
            Loading metric…
          </>
        )}
      </div>
    );
  }

  const type = catalog?.types.find((candidate) => candidate.id === metric.type);
  const unit = type?.unit ?? "count";
  const shown = state.evaluation ?? state.previous;
  const summary = shown?.summary;

  return (
    <div className="space-y-6">
      <PageTitle title={metric.name} />
      <nav
        aria-label="Breadcrumb"
        className="flex flex-wrap items-center gap-1 text-sm text-(--stitch-on-surface-muted)"
      >
        <Link to="/projects" className="hover:text-(--stitch-primary)">
          Projects
        </Link>
        <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
        <Link
          to={`/projects/${encodeURIComponent(metric.projectId)}`}
          className="hover:text-(--stitch-primary)"
        >
          {metric.projectName}
        </Link>
      </nav>

      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 space-y-1">
          <div className="flex items-center gap-2">
            <Gauge className="h-6 w-6 shrink-0 text-(--stitch-primary)" />
            <h1 className="truncate text-3xl font-bold text-(--stitch-on-surface)">
              {metric.name}
            </h1>
          </div>
          <p className="text-sm text-(--stitch-on-surface-muted)">
            {type?.displayName ?? metric.type} of runs matching{" "}
            <Link
              to={exploreLink(metric.filterOql)}
              className="font-medium text-(--stitch-primary)"
              title={metric.filterOql}
            >
              {metric.filterName?.trim() || "Untitled filter"}
            </Link>
          </p>
          {metric.description && (
            <p className="text-sm text-(--stitch-on-surface-muted)">
              {metric.description}
            </p>
          )}
        </div>
        <div className="flex items-center gap-1">
          <button
            type="button"
            className={iconButton}
            aria-label="Edit metric"
            title="Edit or move"
            onClick={() => setEditing(true)}
          >
            <Pencil className="h-4 w-4" />
          </button>
          <button
            type="button"
            className={`${iconButton} hover:text-(--status-failure)`}
            aria-label="Delete metric"
            title="Delete"
            onClick={() => setConfirmDelete(true)}
          >
            <Trash2 className="h-4 w-4" />
          </button>
        </div>
      </div>

      {(loadError || catalogError) && (
        <p role="alert" className="text-sm text-(--status-failure)">
          {loadError ?? catalogError}
        </p>
      )}

      <div className="flex flex-wrap items-center justify-between gap-3">
        {catalog && (
          <WindowControls
            windows={catalog.windows}
            preset={activePreset}
            onPresetChange={setPreset}
            anchor={anchor}
            onAdvance={advance}
          />
        )}
        <button
          type="button"
          className={secondaryButton}
          onClick={state.requestRefresh}
          disabled={state.loading}
          title="Recalculate now (limited to once a minute per window)"
        >
          <RotateCw className="h-4 w-4" />
          Recalculate
        </button>
      </div>

      <Card>
        <CardContent className="space-y-4 py-5">
          <div className="flex flex-wrap items-center gap-4">
            <GradeBadge evaluation={summary?.evaluation} />
            <MetricValue evaluation={shown} unit={unit} className="text-4xl" />
            {summary?.status === "ok" && (
              <dl className="flex flex-wrap gap-x-5 gap-y-1 text-sm text-(--stitch-on-surface-muted)">
                <div>
                  <dt className="inline">Runs: </dt>
                  <dd className="inline tabular-nums text-(--stitch-on-surface)">
                    {summary.matchedRunCount.toLocaleString()}
                  </dd>
                </div>
                <div>
                  <dt className="inline">Samples: </dt>
                  <dd className="inline tabular-nums text-(--stitch-on-surface)">
                    {summary.sampleCount.toLocaleString()}
                  </dd>
                </div>
                {summary.numerator !== undefined &&
                  summary.denominator !== undefined &&
                  unit === "percent" && (
                    <div>
                      <dt className="inline">Ratio: </dt>
                      <dd className="inline tabular-nums text-(--stitch-on-surface)">
                        {formatMetricValue(summary.numerator, "count")} /{" "}
                        {formatMetricValue(summary.denominator, "count")}
                      </dd>
                    </div>
                  )}
              </dl>
            )}
          </div>
          {summary?.status === "no_data" && (
            <p className="text-sm text-(--stitch-on-surface-muted)">
              No eligible finalized runs matched this filter in the window. This
              is not graded.
            </p>
          )}
          {summary?.status === "ok" && !summary.evaluation.grade && (
            <p className="text-sm text-(--stitch-on-surface-muted)">
              Unrated: no active threshold policy at the window cutoff.
            </p>
          )}
          <EvaluationNotices state={state} onRetry={state.retry} />
          {shown && <CalculationStatus evaluation={shown} />}
          {shown && <MetricChart evaluation={shown} />}
          <p className="flex items-start gap-1.5 text-xs text-(--stitch-on-surface-subtle)">
            <Info className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            Values are recalculated with the metric’s current filter and
            definition, not as originally observed. Threshold bands and grades
            use the policy version active at each point’s end. Times are UTC
            buckets; only finalized runs are counted.
          </p>
        </CardContent>
      </Card>

      {type && (
        <ThresholdEditor
          key={versions.at(-1)?.id ?? "none"}
          metricId={metric.id}
          type={type}
          versions={versions}
          onChanged={reloadThresholds}
        />
      )}

      {editing && (
        <MetricDialog
          title="Edit metric"
          confirmLabel="Save"
          metric={metric}
          onClose={() => setEditing(false)}
          onSave={async (input) => {
            const updated = await updateMetric(metric.id, {
              name: input.name,
              description: input.description,
              filterId: input.filterId,
              ...(input.projectId ? { projectId: input.projectId } : {}),
            });
            setMetric(updated);
            setEditing(false);
            retry();
          }}
        />
      )}
      {confirmDelete && (
        <Dialog
          title="Delete metric"
          text={`Delete “${metric.name}”? Its threshold history and cached results are removed. The filter and test data are not affected.`}
          icon={<AlertCircle className="h-5 w-5" />}
          confirmVariant="danger"
          disabled={deleting}
          onConfirm={async () => {
            setDeleting(true);
            try {
              await deleteMetric(metric.id);
              navigate(`/projects/${encodeURIComponent(metric.projectId)}`);
            } catch (failure) {
              setLoadError(errorMessage(failure, "Failed to delete metric"));
              setConfirmDelete(false);
              setDeleting(false);
            }
          }}
          onCancel={() => {
            if (!deleting) setConfirmDelete(false);
          }}
          onSuccessButtonContent={deleting ? "Deleting..." : "Delete"}
        />
      )}
    </div>
  );
}
