import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { apiUrl } from "@/lib/config";
import ExplorePage from "./ExplorePage";

vi.mock("@/components/OqlEditor/OqlEditor", () => ({
  default: (props: {
    value: string;
    onChange: (value: string) => void;
    onSubmit: () => void;
    labelledBy: string;
  }) => (
    <textarea
      data-testid="oql-editor"
      aria-labelledby={props.labelledBy}
      value={props.value}
      onChange={(event) => props.onChange(event.target.value)}
      onKeyDown={(event) => {
        if (event.ctrlKey && event.key === "Enter") props.onSubmit();
      }}
    />
  ),
}));

afterEach(() => vi.unstubAllGlobals());

it("keeps selection page-scoped and reports OQL diagnostics", async () => {
  const firstPage = {
    runs: [
      {
        id: "run-one",
        name: "Run One",
        createdAt: "2026-12-01T00:00:00Z",
        updatedAt: "2026-12-01T00:00:00Z",
        markers: [{ key: "trigger", value: "nightly" }],
      },
    ],
    pagination: { limit: 50, hasMore: true, nextCursor: "next-page" },
  };
  const secondPage = {
    runs: [
      {
        id: "run-two",
        name: "Run Two",
        createdAt: "2026-12-02T00:00:00Z",
        updatedAt: "2026-12-02T00:00:00Z",
        markers: [],
      },
    ],
    pagination: { limit: 50, hasMore: false },
  };
  const fetchMock = vi.fn(async (_url: string, init?: RequestInit) => {
    const body = JSON.parse(String(init?.body)) as {
      oql?: string;
      page?: { cursor?: string };
    };
    if (body.oql) {
      return Response.json(
        {
          error: "invalid search query",
          diagnostics: [
            {
              code: "syntax_error",
              message: "expected a comparison operator",
              start: 4,
              end: 4,
            },
          ],
        },
        { status: 400 },
      );
    }
    return Response.json(body.page?.cursor ? secondPage : firstPage);
  });
  vi.stubGlobal("fetch", fetchMock);

  render(
    <MemoryRouter>
      <ExplorePage />
    </MemoryRouter>,
  );

  await screen.findByRole("link", { name: "Run One" });
  fireEvent.click(screen.getByRole("checkbox", { name: "Select run Run One" }));
  expect(screen.getByRole("button", { name: "Manage Markers" })).toBeVisible();

  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  await screen.findByRole("link", { name: "Run Two" });
  expect(screen.queryByRole("button", { name: "Manage Markers" })).toBeNull();
  expect(screen.getByText(/Page 2/)).toBeVisible();
  expect(fetchMock.mock.calls.map(([url]) => url)).toContain(apiUrl("/search"));
  const secondRequest = JSON.parse(String(fetchMock.mock.calls[1][1]?.body));
  expect(secondRequest.page.cursor).toBe("next-page");

  const editor = await screen.findByTestId("oql-editor");
  expect(editor).toHaveAccessibleName("OQL query");
  fireEvent.change(editor, { target: { value: 'name = "broken"' } });
  fireEvent.keyDown(editor, { key: "Enter", ctrlKey: true });
  await screen.findByText("expected a comparison operator");
  expect(screen.getByText("syntax_error")).toBeVisible();

  const oqlRequest = JSON.parse(String(fetchMock.mock.calls.at(-1)?.[1]?.body));
  expect(oqlRequest.oql).toBe('name = "broken"');
  expect(oqlRequest.scope).toBe("runs");
  expect(oqlRequest.query).toBeUndefined();
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
});

it("browses all runs with a blank query and applies the sort on search", async () => {
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    expect(url).toBe(apiUrl("/search"));
    expect(init?.method).toBe("POST");
    return Response.json({
      runs: [],
      pagination: { limit: 50, hasMore: false },
    });
  });
  vi.stubGlobal("fetch", fetchMock);
  render(
    <MemoryRouter>
      <ExplorePage />
    </MemoryRouter>,
  );
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
  const initial = JSON.parse(String(fetchMock.mock.calls[0][1]?.body));
  expect(initial).toEqual({
    scope: "runs",
    oql: "",
    sort: [{ field: "startedAt", direction: "desc" }],
    page: { limit: 50 },
  });
  expect(await screen.findByText("No matching runs")).toBeVisible();

  fireEvent.change(screen.getByLabelText("Sort by start time"), {
    target: { value: "asc" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Search runs" }));

  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
  const request = JSON.parse(String(fetchMock.mock.calls[1][1]?.body));
  expect(request.sort).toEqual([{ field: "startedAt", direction: "asc" }]);
  expect(request.query).toBeUndefined();
});
