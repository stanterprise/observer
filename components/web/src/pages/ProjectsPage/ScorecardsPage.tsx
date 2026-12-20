import { useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { LayoutDashboard, LoaderCircle } from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import { PageTitle } from "@/components/PageTitle";
import { WindowControls } from "@/components/metrics/MetricStatus";
import { ProjectScorecard } from "@/components/metrics/ProjectScorecard";
import {
  errorMessage,
  flattenProjectTree,
  listProjects,
  type ProjectSummary,
} from "@/lib/projects";
import { useScorecardControls } from "@/lib/useMetricEvaluation";

export function ScorecardsPage() {
  const [projects, setProjects] = useState<ProjectSummary[] | null>(null);
  const [listError, setListError] = useState<string | null>(null);
  const controls = useScorecardControls();

  useEffect(() => {
    listProjects()
      .then((list) => setProjects(list.projects))
      .catch((failure) =>
        setListError(errorMessage(failure, "Failed to load projects")),
      );
  }, []);

  const ordered = useMemo(() => flattenProjectTree(projects ?? []), [projects]);
  const withMetrics = ordered.filter(({ project }) => project.metricCount > 0);
  const hidden = ordered.length - withMetrics.length;

  return (
    <div className="space-y-6">
      <PageTitle title="Scorecards" />
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <LayoutDashboard className="h-6 w-6 text-(--stitch-primary)" />
            <h1 className="text-3xl font-bold text-(--stitch-on-surface)">
              Scorecards
            </h1>
          </div>
          <p className="text-(--stitch-on-surface-muted)">
            Quality metrics for every project. Each grade is independent; there
            is no combined project grade. Star a project to show it on the
            Dashboard.
          </p>
        </div>
        {controls.catalog && (
          <WindowControls
            windows={controls.catalog.windows}
            preset={controls.preset}
            onPresetChange={controls.setPreset}
            anchor={controls.anchor}
            onAdvance={controls.advance}
          />
        )}
      </div>

      {(listError || controls.catalogError) && (
        <p role="alert" className="text-sm text-(--status-failure)">
          {listError ?? controls.catalogError}
        </p>
      )}

      {projects === null && !listError ? (
        <div className="flex items-center gap-2 text-sm text-(--stitch-on-surface-muted)">
          <LoaderCircle className="h-4 w-4 animate-spin" />
          Loading projects…
        </div>
      ) : withMetrics.length === 0 ? (
        <Card>
          <CardContent className="space-y-2 py-16 text-center text-(--stitch-on-surface-muted)">
            <p className="font-medium text-(--stitch-on-surface)">
              No metrics yet
            </p>
            <p className="text-sm">
              <Link to="/projects" className="text-(--stitch-primary)">
                Open a project
              </Link>{" "}
              and add metrics to see scorecards here.
            </p>
          </CardContent>
        </Card>
      ) : (
        <div className="space-y-8">
          {withMetrics.map(({ project }) => (
            <ProjectScorecard
              key={project.id}
              projectId={project.id}
              preset={controls.preset}
              anchor={controls.anchor}
              types={controls.types}
            />
          ))}
          {hidden > 0 && (
            <p className="text-xs text-(--stitch-on-surface-subtle)">
              {hidden} project{hidden === 1 ? "" : "s"} without metrics{" "}
              {hidden === 1 ? "is" : "are"} not shown.
            </p>
          )}
        </div>
      )}
    </div>
  );
}
