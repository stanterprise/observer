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

it("keeps selection page-scoped and sends OQL as the alternative input", async () => {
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

  expect(screen.getByRole("button", { name: "OQL" })).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  const editor = await screen.findByTestId("oql-editor");
  expect(editor).toHaveAccessibleName("OQL query");
  fireEvent.change(editor, { target: { value: 'name = "broken"' } });
  fireEvent.keyDown(editor, { key: "Enter", ctrlKey: true });
  await screen.findByText(/syntax_error: expected a comparison operator/);

  const oqlRequest = JSON.parse(String(fetchMock.mock.calls.at(-1)?.[1]?.body));
  expect(oqlRequest.oql).toBe('name = "broken"');
  expect(oqlRequest.scope).toBe("runs");
  expect(oqlRequest.query).toBeUndefined();
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
});

it("builds server-side name, basic-marker, and UTC date predicates", async () => {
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

  fireEvent.click(screen.getByRole("button", { name: "Filters" }));
  fireEvent.change(screen.getByLabelText("Run name contains"), {
    target: { value: "Listing" },
  });
  fireEvent.change(screen.getByLabelText("Marker"), {
    target: { value: "suite" },
  });
  fireEvent.change(screen.getByLabelText("Started on or after (UTC)"), {
    target: { value: "2026-12-01" },
  });
  fireEvent.change(screen.getByLabelText("Started through (UTC)"), {
    target: { value: "2026-12-03" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Search runs" }));

  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
  const request = JSON.parse(String(fetchMock.mock.calls[1][1]?.body));
  expect(request.query.predicate.kind).toBe("and");
  expect(request.query.predicate.children).toEqual([
    {
      kind: "comparison",
      field: "name",
      operator: "contains",
      value: "Listing",
    },
    {
      kind: "comparison",
      field: "markers",
      operator: "has",
      value: "suite",
    },
    {
      kind: "comparison",
      field: "startedAt",
      operator: "gte",
      value: "2026-12-01T00:00:00.000Z",
    },
    {
      kind: "comparison",
      field: "startedAt",
      operator: "lt",
      value: "2026-12-04T00:00:00.000Z",
    },
  ]);
});
