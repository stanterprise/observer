import { useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { Gauge, LoaderCircle, Star } from "lucide-react";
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
import { RecentRuns } from "./RecentRuns";

export function DashboardPage() {
  const [projects, setProjects] = useState<ProjectSummary[] | null>(null);
  const [listError, setListError] = useState<string | null>(null);
  const [truncated, setTruncated] = useState(false);
  const controls = useScorecardControls();

  useEffect(() => {
    listProjects("favorites")
      .then((list) => {
        setProjects(list.projects);
        setTruncated(list.truncated);
      })
      .catch((failure) =>
        setListError(errorMessage(failure, "Failed to load projects")),
      );
  }, []);

  const favorites = useMemo(
    () =>
      flattenProjectTree(projects ?? []).filter(
        ({ project }) => project.favorite,
      ),
    [projects],
  );

  const unfavorite = (projectId: string) =>
    setProjects(
      (current) =>
        current?.map((project) =>
          project.id === projectId ? { ...project, favorite: false } : project,
        ) ?? null,
    );

  return (
    <div className="space-y-10">
      <PageTitle title="Dashboard" />
      <section className="space-y-6" aria-labelledby="favorites-heading">
        <div className="flex flex-wrap items-center justify-between gap-4">
          <div className="space-y-1">
            <div className="flex items-center gap-2">
              <Gauge className="h-6 w-6 text-(--stitch-primary)" />
              <h1
                id="favorites-heading"
                className="text-3xl font-bold text-(--stitch-on-surface)"
              >
                Dashboard
              </h1>
            </div>
            <p className="text-(--stitch-on-surface-muted)">
              Favorite projects, runs in progress, and recent test runs.
            </p>
          </div>
          {controls.catalog && favorites.length > 0 && (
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
        {truncated && (
          <p role="status" className="text-sm text-(--status-warning)">
            Only the first 2,000 favorite projects are shown.
          </p>
        )}

        {projects === null && !listError ? (
          <div className="flex items-center gap-2 text-sm text-(--stitch-on-surface-muted)">
            <LoaderCircle className="h-4 w-4 animate-spin" />
            Loading favorite projects…
          </div>
        ) : favorites.length === 0 ? (
          <Card>
            <CardContent className="space-y-2 py-10 text-center text-(--stitch-on-surface-muted)">
              <p className="flex items-center justify-center gap-2 font-medium text-(--stitch-on-surface)">
                <Star className="h-4 w-4" aria-hidden="true" />
                No favorite projects yet
              </p>
              <p className="text-sm">
                Star projects on{" "}
                <Link to="/projects" className="text-(--stitch-primary)">
                  Projects
                </Link>{" "}
                or{" "}
                <Link to="/scorecards" className="text-(--stitch-primary)">
                  Scorecards
                </Link>{" "}
                to follow their metrics here.
              </p>
            </CardContent>
          </Card>
        ) : (
          <div className="space-y-8">
            {favorites.map(({ project }) => (
              <ProjectScorecard
                key={project.id}
                projectId={project.id}
                preset={controls.preset}
                anchor={controls.anchor}
                types={controls.types}
                onFavoriteChange={(favorite) =>
                  !favorite && unfavorite(project.id)
                }
              />
            ))}
          </div>
        )}
      </section>

      <RecentRuns />
    </div>
  );
}
