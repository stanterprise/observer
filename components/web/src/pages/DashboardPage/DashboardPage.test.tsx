import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { FavoriteToggle } from "@/components/metrics/FavoriteToggle";
import { RefreshProvider } from "@/lib/refresh";
import { DashboardPage } from "./DashboardPage";

afterEach(() => vi.unstubAllGlobals());

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status });

const project = (id: string, name: string, favorite: boolean) => ({
  id,
  parentId: null,
  name,
  description: null,
  favorite,
  childCount: 0,
  metricCount: 0,
  createdAt: "2026-12-01T00:00:00Z",
  updatedAt: "2026-12-01T00:00:00Z",
});

it("shows favorite projects and one table with live runs above recent runs", async () => {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes("/metrics/types")) {
      return json({
        types: [],
        windows: [],
        defaultWindow: "7d",
        anchorGranularitySeconds: 300,
      });
    }
    if (url.includes("/projects/p-fav")) {
      return json({
        ...project("p-fav", "Checkout", true),
        ancestors: [],
        children: [],
        metrics: [],
      });
    }
    if (url.includes("/projects?view=favorites")) {
      return json({
        projects: [project("p-fav", "Checkout", true)],
        truncated: true,
      });
    }
    if (url.includes("/runs?status=RUNNING")) {
      return json({
        runs: [
          {
            id: "run-1",
            name: "Nightly e2e",
            createdAt: "2026-12-18T00:00:00Z",
            statistics: {
              total: 10,
              passed: 3,
              failed: 1,
              running: 2,
              pending: 4,
            },
          },
        ],
      });
    }
    if (url.includes("/runs?excludeStatus=RUNNING")) {
      return json({
        runs: [
          {
            id: "run-2",
            name: "Latest finished",
            status: "FAILED",
            createdAt: "2026-12-19T00:00:00Z",
            statistics: { total: 3, passed: 2, failed: 1 },
          },
          {
            id: "run-1",
            name: "Nightly e2e",
            status: "PASSED",
            createdAt: "2026-12-18T00:00:00Z",
          },
          {
            id: "run-3",
            name: "Earlier finished",
            status: "PASSED",
            createdAt: "2026-12-17T00:00:00Z",
          },
        ],
      });
    }
    return json({}, 404);
  });
  vi.stubGlobal("fetch", fetchMock);

  render(
    <RefreshProvider>
      <MemoryRouter>
        <DashboardPage />
      </MemoryRouter>
    </RefreshProvider>,
  );

  expect(
    await screen.findByRole("link", { name: "Checkout" }),
  ).toBeInTheDocument();
  expect(screen.queryByText("Search")).not.toBeInTheDocument();
  expect(
    screen.getByText("Only the first 2,000 favorite projects are shown."),
  ).toBeInTheDocument();
  const table = within(screen.getByRole("table", { name: "Test runs" }));
  expect(
    await table.findByRole("link", { name: "Nightly e2e" }),
  ).toHaveAttribute("href", "/runs/run-1");
  expect(table.getAllByRole("link").map((link) => link.textContent)).toEqual([
    "Nightly e2e",
    "Latest finished",
    "Earlier finished",
  ]);
  expect(
    table.getByRole("progressbar", { name: "Nightly e2e progress" }),
  ).toHaveAttribute("aria-valuenow", "4");
  expect(table.getAllByRole("progressbar")).toHaveLength(1);
  expect(
    table.getAllByRole("status", { name: "Test status: completed" }),
  ).toHaveLength(2);
  const runsUrl = fetchMock.mock.calls
    .map(([input]) => String(input))
    .find((url) => url.includes("/runs?"));
  expect(runsUrl).toContain("status=RUNNING");
  expect(runsUrl).toContain("updatedSince=");
});

it.each([
  { activeStatus: 200, message: "No runs in progress." },
  { activeStatus: 503, message: "Failed to load runs (503)" },
])(
  "shows recent runs when the active request returns $activeStatus without rows",
  async ({ activeStatus, message }) => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.includes("/runs?excludeStatus=RUNNING")) {
          return json({
            runs: [{ id: "done", name: "Previous run", status: "PASSED" }],
          });
        }
        if (url.includes("/runs?status=RUNNING")) {
          return json({ runs: [] }, activeStatus);
        }
        if (url.includes("/projects?view=favorites"))
          return json({ projects: [] });
        if (url.includes("/metrics/types"))
          return json({ types: [], windows: [] });
        return json({}, 404);
      }),
    );
    render(
      <RefreshProvider>
        <MemoryRouter>
          <DashboardPage />
        </MemoryRouter>
      </RefreshProvider>,
    );
    const table = within(screen.getByRole("table", { name: "Test runs" }));
    expect(
      await table.findByRole("link", { name: "Previous run" }),
    ).toBeInTheDocument();
    expect(table.getByText(message)).toBeInTheDocument();
  },
);

it("saves a favorite and reverts it when the request fails", async () => {
  const fetchMock = vi
    .fn()
    .mockResolvedValueOnce(json(project("p1", "Web", true)))
    .mockResolvedValueOnce(json({ error: "boom" }, 500));
  vi.stubGlobal("fetch", fetchMock);
  const onChange = vi.fn();
  render(
    <FavoriteToggle
      projectId="p1"
      projectName="Web"
      favorite={false}
      onChange={onChange}
    />,
  );

  const star = screen.getByRole("button", { name: "Add Web to favorites" });
  fireEvent.click(star);
  await waitFor(() => expect(onChange).toHaveBeenCalledWith(true));
  expect(star).toHaveAttribute("aria-pressed", "true");
  const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
  expect(init.method).toBe("PATCH");
  expect(JSON.parse(String(init.body))).toEqual({ favorite: true });

  fireEvent.click(star);
  await waitFor(() => expect(star).toHaveAttribute("aria-pressed", "true"));
  await waitFor(() => expect(star).not.toBeDisabled());
  expect(onChange).toHaveBeenCalledTimes(1);
});
