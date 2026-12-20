import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { Link, MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { apiUrl } from "@/lib/config";
import { useRefresh } from "@/lib/refresh";
import { TestDetailPage } from "./TestDetailPage";

vi.mock("@/lib/refresh", () => ({
  useRefresh: vi.fn(),
}));

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("reloads test details when only the run ID changes with polling disabled", async () => {
  vi.mocked(useRefresh).mockReturnValue({
    autoRefreshEnabled: false,
    setAutoRefreshEnabled: vi.fn(),
    toggleAutoRefresh: vi.fn(),
  });
  const fetchMock = vi.fn(async (url: string) =>
    Response.json(
      url.endsWith("/attachments") ? { attachments: [] } : { tests: [] },
    ),
  );
  vi.stubGlobal("fetch", fetchMock);

  render(
    <MemoryRouter initialEntries={["/runs/first/tests/shared-test"]}>
      <Link to="/runs/second/tests/shared-test">Open second run</Link>
      <Routes>
        <Route path="/runs/:runId/tests/:testId" element={<TestDetailPage />} />
      </Routes>
    </MemoryRouter>,
  );

  await screen.findByText("Test data not found");
  fireEvent.click(screen.getByRole("link", { name: "Open second run" }));

  await waitFor(() =>
    expect(fetchMock.mock.calls.map(([url]) => url)).toContain(
      apiUrl("/runs/second/tests/shared-test"),
    ),
  );
  await screen.findByText("Test data not found");
});

function renderTestDetail(location?: string) {
  vi.mocked(useRefresh).mockReturnValue({
    autoRefreshEnabled: false,
    setAutoRefreshEnabled: vi.fn(),
    toggleAutoRefresh: vi.fn(),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) =>
      Response.json(
        url.endsWith("/attachments")
          ? { attachments: [] }
          : {
              runId: "source-run",
              tests: [
                {
                  id: "source-test",
                  runId: "source-run",
                  title: "Test with source data",
                  status: "PASSED",
                  location,
                },
              ],
            },
      ),
    ),
  );
  render(
    <MemoryRouter initialEntries={["/runs/source-run/tests/source-test"]}>
      <Routes>
        <Route path="/runs/:runId/tests/:testId" element={<TestDetailPage />} />
      </Routes>
    </MemoryRouter>,
  );
}

it.each([
  [true, "Test location copied."],
  [
    false,
    "Could not copy the test location. Select the path to copy it manually.",
  ],
])(
  "reports the result of copying a test location (success: %s)",
  async (success, message) => {
    const location = "/runner/work/sample repo/tests/shop.spec.ts:42:3";
    const writeText = vi.fn(async () => {
      if (!success)
        throw new DOMException("Clipboard denied", "NotAllowedError");
    });
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    renderTestDetail(location);

    expect(await screen.findByText(location)).toBeVisible();
    expect(screen.getAllByText("source-test")).toHaveLength(1);
    fireEvent.click(screen.getByRole("button", { name: "Copy test location" }));

    expect(await screen.findByText(message)).toHaveAttribute("role", "status");
    expect(writeText).toHaveBeenCalledWith(location);
  },
);

it("keeps the test ID in Test Information without offering to copy a missing location", async () => {
  renderTestDetail();

  expect(await screen.findByText("source-test")).toBeVisible();
  expect(
    screen.queryByRole("button", { name: "Copy test location" }),
  ).not.toBeInTheDocument();
});
