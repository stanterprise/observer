import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { Link, MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { apiUrl } from "@/lib/config";
import { useRefresh } from "@/lib/refresh";
import { TestDetailPage } from "./TestDetailPage";

vi.mock("@/lib/refresh", () => ({
  useRefresh: vi.fn(),
}));

afterEach(() => vi.unstubAllGlobals());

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
