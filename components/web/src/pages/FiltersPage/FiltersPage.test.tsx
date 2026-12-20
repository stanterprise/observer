import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { apiUrl } from "@/lib/config";
import { FiltersPage } from "./FiltersPage";

vi.mock("@/components/OqlEditor/OqlEditor", () => ({
  default: (props: {
    value: string;
    onChange: (value: string) => void;
    labelledBy: string;
  }) => (
    <textarea
      aria-labelledby={props.labelledBy}
      value={props.value}
      onChange={(event) => props.onChange(event.target.value)}
    />
  ),
}));

afterEach(() => vi.unstubAllGlobals());

const nightly = {
  id: "filter-1",
  name: "Nightly",
  scope: "runs",
  oql: "SELECT runs WHERE marker = 'nightly'",
  createdAt: "2026-12-01T00:00:00Z",
  updatedAt: "2026-12-01T00:00:00Z",
};
const unnamed = {
  ...nightly,
  id: "filter-2",
  name: null,
  oql: "SELECT runs WHERE name ILIKE 'checkout%'",
};

function renderPage() {
  return render(
    <MemoryRouter>
      <FiltersPage />
    </MemoryRouter>,
  );
}

it("lists filters with Explore links and edits a filter", async () => {
  const fetchMock = vi.fn(async (_url: string, init?: RequestInit) => {
    if (init?.method === "PUT") {
      return new Response(
        JSON.stringify({
          ...nightly,
          ...JSON.parse(String(init.body)),
          updatedAt: "2026-12-02T00:00:00Z",
        }),
      );
    }
    return new Response(JSON.stringify({ filters: [nightly, unnamed] }));
  });
  vi.stubGlobal("fetch", fetchMock);
  renderPage();

  const link = await screen.findByRole("link", { name: "Nightly" });
  expect(
    new URL(link.getAttribute("href")!, "http://x").searchParams.get("q"),
  ).toBe(nightly.oql);
  expect(screen.getByText("Untitled filter")).toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: "Edit Nightly" }));
  fireEvent.change(screen.getByLabelText("Name (optional)"), {
    target: { value: "Nightly prod" },
  });
  fireEvent.change(await screen.findByRole("textbox", { name: "OQL query" }), {
    target: { value: "SELECT runs WHERE marker.env = 'prod'" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));

  expect(
    await screen.findByRole("link", { name: "Nightly prod" }),
  ).toBeInTheDocument();
  expect(screen.getByText(/Updated/)).toBeInTheDocument();
  const [url, init] = fetchMock.mock.calls[1];
  expect(url).toBe(apiUrl("/filters/filter-1"));
  expect(JSON.parse(String(init?.body))).toEqual({
    scope: "runs",
    name: "Nightly prod",
    oql: "SELECT runs WHERE marker.env = 'prod'",
  });
});

it("shows OQL diagnostics when saving fails and deletes after confirmation", async () => {
  const fetchMock = vi.fn(async (_url: string, init?: RequestInit) => {
    if (init?.method === "PUT") {
      return new Response(
        JSON.stringify({
          error: "invalid filter query",
          diagnostics: [
            { code: "syntax_error", message: "WHERE requires a condition" },
          ],
        }),
        { status: 400 },
      );
    }
    if (init?.method === "DELETE") return new Response(null, { status: 204 });
    return new Response(JSON.stringify({ filters: [nightly] }));
  });
  vi.stubGlobal("fetch", fetchMock);
  renderPage();

  fireEvent.click(await screen.findByRole("button", { name: "Edit Nightly" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "WHERE requires a condition",
  );
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));

  fireEvent.click(screen.getByRole("button", { name: "Delete Nightly" }));
  fireEvent.click(screen.getByRole("button", { name: "Delete" }));
  await waitFor(() =>
    expect(
      screen.queryByRole("link", { name: "Nightly" }),
    ).not.toBeInTheDocument(),
  );
  expect(fetchMock).toHaveBeenLastCalledWith(apiUrl("/filters/filter-1"), {
    method: "DELETE",
    headers: undefined,
  });
  expect(screen.getByText("No saved filters yet.")).toBeInTheDocument();
});

it("names the metrics that block deleting a filter", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_url: string, init?: RequestInit) => {
      if (init?.method === "DELETE") {
        return new Response(
          JSON.stringify({
            error: "filter is used by 1 metric; reassign or delete them first",
            code: "filter_in_use",
            totalDependents: 103,
            dependents: [
              {
                metricId: "metric-1",
                metricName: "Nightly pass rate",
                projectId: "project-1",
                projectName: "Web",
              },
            ],
          }),
          { status: 409 },
        );
      }
      return new Response(JSON.stringify({ filters: [nightly] }));
    }),
  );
  renderPage();

  fireEvent.click(
    await screen.findByRole("button", { name: "Delete Nightly" }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Delete" }));
  expect(
    await screen.findByText(/Used by “Nightly pass rate” in Web.*102 more/),
  ).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Nightly" })).toBeInTheDocument();
});
