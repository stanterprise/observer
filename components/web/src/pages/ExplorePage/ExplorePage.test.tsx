import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, useLocation } from "react-router-dom";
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

function CurrentUrl() {
  const location = useLocation();
  return <output data-testid="current-url">{location.search}</output>;
}

it("keeps selection page-scoped and reports OQL diagnostics", async () => {
  const firstPage = {
    runs: [
      {
        id: "run-one",
        name: "Run One",
        status: "RUNNING",
        createdAt: "2026-12-01T00:00:00Z",
        updatedAt: "2026-12-01T00:00:00Z",
        markers: [{ key: "trigger", value: "nightly" }],
        statistics: {
          total: 4,
          passed: 1,
          failed: 1,
          flaky: 1,
          skipped: 1,
          duration: 2500,
        },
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
      <CurrentUrl />
    </MemoryRouter>,
  );

  await screen.findByRole("link", { name: "Run One" });
  expect(
    screen.getByRole("status", { name: "Test status: running" }),
  ).toBeVisible();
  expect(screen.getByText("2s 500ms")).toBeVisible();
  expect(screen.getByLabelText("Test breakdown")).toHaveTextContent(
    "1 + 1 + 1 + 1 / 4",
  );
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
  expect(
    new URLSearchParams(
      screen.getByTestId("current-url").textContent ?? "",
    ).get("q"),
  ).toBe('name = "broken"');
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
});

it("loads and shares OQL from the URL", async () => {
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    expect(url).toBe(apiUrl("/search"));
    expect(init?.method).toBe("POST");
    return Response.json({
      runs: [],
      pagination: { limit: 50, hasMore: false },
    });
  });
  vi.stubGlobal("fetch", fetchMock);
  const query = "SELECT runs ORDER BY started_at ASC LIMIT 5";
  render(
    <MemoryRouter initialEntries={[`/explore?q=${encodeURIComponent(query)}`]}>
      <ExplorePage />
      <CurrentUrl />
    </MemoryRouter>,
  );
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
  const initial = JSON.parse(String(fetchMock.mock.calls[0][1]?.body));
  expect(initial.oql).toBe(query);
  expect(initial.scope).toBe("runs");
  expect(initial.page).toEqual({});
  expect(await screen.findByRole("textbox", { name: "OQL query" })).toHaveValue(
    query,
  );
  expect(screen.getByTestId("current-url").textContent).toContain("q=");

  fireEvent.change(screen.getByRole("textbox", { name: "OQL query" }), {
    target: { value: "SELECT runs LIMIT 2" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Search runs" }));

  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
  const request = JSON.parse(String(fetchMock.mock.calls[1][1]?.body));
  expect(request.oql).toBe("SELECT runs LIMIT 2");
  expect(
    new URLSearchParams(
      screen.getByTestId("current-url").textContent ?? "",
    ).get("q"),
  ).toBe("SELECT runs LIMIT 2");
});

it("saves the editor query as a named filter", async () => {
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if (url === apiUrl("/filters")) {
      const body = JSON.parse(String(init?.body)) as {
        name: string;
        oql: string;
      };
      return new Response(
        JSON.stringify({
          id: "filter-1",
          name: body.name.trim(),
          scope: "runs",
          oql: body.oql,
          createdAt: "2026-12-16T00:00:00Z",
          updatedAt: "2026-12-16T00:00:00Z",
        }),
        { status: 201 },
      );
    }
    return new Response(
      JSON.stringify({ runs: [], pagination: { limit: 50, hasMore: false } }),
    );
  });
  vi.stubGlobal("fetch", fetchMock);

  render(
    <MemoryRouter initialEntries={["/explore"]}>
      <ExplorePage />
    </MemoryRouter>,
  );
  const saveButton = screen.getByRole("button", { name: "Save as filter" });
  expect(saveButton).toBeDisabled();

  fireEvent.change(await screen.findByRole("textbox", { name: "OQL query" }), {
    target: { value: "SELECT runs WHERE marker = 'nightly'" },
  });
  fireEvent.click(saveButton);
  fireEvent.change(screen.getByLabelText("Name (optional)"), {
    target: { value: "Nightly" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Save filter" }));

  expect(await screen.findByRole("status")).toHaveTextContent(
    "Saved filter Nightly.",
  );
  const saveCall = fetchMock.mock.calls.find(
    ([url]) => url === apiUrl("/filters"),
  );
  expect(saveCall?.[1]?.method).toBe("POST");
  expect(JSON.parse(String(saveCall?.[1]?.body))).toEqual({
    scope: "runs",
    name: "Nightly",
    oql: "SELECT runs WHERE marker = 'nightly'",
  });
});
