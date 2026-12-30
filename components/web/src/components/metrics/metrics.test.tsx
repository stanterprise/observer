import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import {
  ApiError,
  eligibleParents,
  formatDuration,
  type MetricEvaluation,
  type ProjectSummary,
} from "@/lib/projects";
import { deleteProjectMessage } from "@/pages/ProjectsPage/shared";
import { segmentBands } from "./format";
import { LiveMetricCard, MetricCard } from "./MetricStatus";

afterEach(() => vi.unstubAllGlobals());

it("carries rounded seconds into the next minute and hour", () => {
  expect(formatDuration(119_600)).toBe("2m 0s");
  expect(formatDuration(3_599_600)).toBe("1h 0m");
});

const metric = {
  id: "metric-1",
  projectId: "project-1",
  name: "Nightly pass rate",
  filterId: "filter-1",
  filterName: "Nightly",
  type: "pass_rate",
  calculationRevision: 1,
  sortOrder: 0,
  description: null,
  filterOql: "SELECT runs WHERE marker = 'nightly'",
  projectName: "Web",
  createdAt: "2026-12-01T00:00:00Z",
  updatedAt: "2026-12-01T00:00:00Z",
};

function evaluation(summary: MetricEvaluation["summary"]): MetricEvaluation {
  return {
    metricId: "metric-1",
    type: "pass_rate",
    unit: "percent",
    calculationRevision: 1,
    algorithmVersion: 2,
    window: {
      preset: "7d",
      start: "2026-12-11T00:00:00Z",
      end: "2026-12-18T00:00:00Z",
      resolution: "day",
      anchor: "2026-12-18T00:00:00Z",
      cutoff: "2026-12-18T00:00:00Z",
      open: true,
    },
    relativeFilter: false,
    calculation: {
      state: "ready",
      freshness: "fresh",
      calculatedAt: "2026-12-18T00:00:00Z",
    },
    summary,
    thresholds: [],
  };
}

function renderCard() {
  return render(
    <MemoryRouter>
      <LiveMetricCard
        metric={metric}
        preset="7d"
        anchor="2026-12-18T00:00:00Z"
      />
    </MemoryRouter>,
  );
}

it("retries a pending calculation and then shows the graded value", async () => {
  const ready = evaluation({
    status: "ok",
    value: 97.5,
    sampleCount: 2,
    matchedRunCount: 4,
    evaluation: { grade: "B", state: "okay", asOf: "2026-12-18T00:00:00Z" },
  });
  const fetchMock = vi
    .fn()
    .mockResolvedValueOnce(
      new Response(
        JSON.stringify({ error: "calculation pending", code: "pending" }),
        {
          status: 202,
          headers: { "Retry-After": "1" },
        },
      ),
    )
    .mockResolvedValueOnce(new Response(JSON.stringify(ready)));
  vi.stubGlobal("fetch", fetchMock);
  renderCard();

  expect(await screen.findByRole("status")).toBeInTheDocument();
  expect(screen.queryByText("0%")).not.toBeInTheDocument();
  expect(
    await screen.findByText("B", {}, { timeout: 3000 }),
  ).toBeInTheDocument();
  expect(screen.getByText("97.5%")).toBeInTheDocument();
  expect(fetchMock).toHaveBeenCalledTimes(2);
});

it("labels the average and preserves fractional counts on the badge", () => {
  const ready = {
    ...evaluation({
      status: "ok",
      value: 2.1,
      sampleCount: 10,
      matchedRunCount: 18,
      evaluation: { grade: "B", state: "okay", asOf: "2026-12-18T00:00:00Z" },
    }),
    type: "flaky_test_count",
    unit: "count" as const,
  };
  render(
    <MemoryRouter>
      <MetricCard
        metric={{ ...metric, type: ready.type, name: "Flakies" }}
        state={{ evaluation: ready, loading: false }}
      />
    </MemoryRouter>,
  );
  expect(screen.getByText("Average")).toBeInTheDocument();
  expect(screen.getByText("2.1")).toBeInTheDocument();
  expect(
    screen.getByRole("img", { name: "Grade B: Okay" }),
  ).toBeInTheDocument();
});

it("shows no data instead of a zero rate for an empty population", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(
      async () =>
        new Response(
          JSON.stringify(
            evaluation({
              status: "no_data",
              value: null,
              sampleCount: 0,
              matchedRunCount: 0,
              evaluation: { state: "no_data", asOf: "2026-12-18T00:00:00Z" },
            }),
          ),
        ),
    ),
  );
  renderCard();
  await waitFor(() =>
    expect(screen.getAllByText("No data").length).toBeGreaterThan(0),
  );
  expect(screen.queryByText("0%")).not.toBeInTheDocument();
});

it("orders and clamps threshold bands and skips disabled policies", () => {
  const higher = {
    from: "2026-12-01T00:00:00Z",
    to: "2026-12-10T12:00:00Z",
    versionId: "v1",
    sequence: 1,
    disabled: false,
  };
  expect(
    segmentBands(
      { ...higher, direction: "higher", a: 99, b: 95, c: 90 },
      80,
      100,
    ),
  ).toEqual([
    { grade: "A", y1: 99, y2: 100 },
    { grade: "B", y1: 95, y2: 99 },
    { grade: "C", y1: 90, y2: 95 },
    { grade: "D", y1: 80, y2: 90 },
  ]);
  expect(
    segmentBands({ ...higher, direction: "lower", a: 1, b: 3, c: 5 }, 0, 4).map(
      (band) => band.grade,
    ),
  ).toEqual(["A", "B", "C"]);
  expect(segmentBands({ ...higher, disabled: true }, 0, 100)).toEqual([]);
});

it("excludes a project and its descendants from eligible parents", () => {
  const base = {
    createdAt: "",
    updatedAt: "",
    description: null,
    favorite: false,
    metricCount: 0,
    childCount: 0,
    parentId: null,
  };
  const projects: ProjectSummary[] = [
    { ...base, id: "root", name: "Root" },
    { ...base, id: "child", name: "Child", parentId: "root" },
    { ...base, id: "grandchild", name: "Grandchild", parentId: "child" },
    { ...base, id: "other", name: "Other" },
  ];
  expect(
    eligibleParents(projects, "child")
      .map((project) => project.id)
      .sort(),
  ).toEqual(["other", "root"]);
});

it("names what blocks a project deletion", () => {
  const failure = new ApiError(
    409,
    {
      error: "project is not empty",
      code: "project_not_empty",
      children: 2,
      metrics: 1,
    },
    "failed",
  );
  expect(deleteProjectMessage(failure)).toMatch(/2 sub-projects and 1 metric/);
});
