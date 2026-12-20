import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { MetricTypeDefinition, ThresholdVersion } from "@/lib/projects";
import { ThresholdEditor } from "./ThresholdEditor";

afterEach(() => vi.unstubAllGlobals());

const type: MetricTypeDefinition = {
  id: "pass_rate",
  displayName: "Pass rate",
  description: "",
  unit: "percent",
  scope: "runs",
  defaultDirection: "higher",
  algorithmVersion: 1,
};

const versions: ThresholdVersion[] = [
  {
    id: "v1",
    sequence: 1,
    effectiveFrom: "2026-01-01T00:00:00Z",
    createdAt: "2026-01-01T00:00:00Z",
    disabled: false,
    direction: "higher",
    a: 95,
    b: 85,
    c: 70,
  },
  {
    id: "v2",
    sequence: 2,
    effectiveFrom: "2999-01-01T00:00:00Z",
    createdAt: "2026-01-01T00:00:00Z",
    disabled: true,
  },
];

function renderEditor() {
  const onChanged = vi.fn().mockResolvedValue(undefined);
  render(
    <ThresholdEditor
      metricId="m1"
      type={type}
      versions={versions}
      onChanged={onChanged}
    />,
  );
  return onChanged;
}

it("sends a chosen effective date and rejects one before the latest version", async () => {
  const fetchMock = vi
    .fn()
    .mockResolvedValue(new Response(JSON.stringify({}), { status: 201 }));
  vi.stubGlobal("fetch", fetchMock);
  renderEditor();

  expect(screen.getByText("current")).toBeInTheDocument();
  expect(screen.getByText("scheduled")).toBeInTheDocument();

  for (const [label, value] of [
    ["A cutoff (%)", "97"],
    ["B cutoff (%)", "90"],
    ["C cutoff (%)", "80"],
  ]) {
    fireEvent.change(screen.getByLabelText(label), { target: { value } });
  }
  const input = screen.getByLabelText("Effective from (optional)");
  const save = screen.getByRole("button", { name: "Save new version" });
  expect(screen.getByRole("alert")).toHaveTextContent("v2 is scheduled");
  expect(save).toBeDisabled();
  fireEvent.change(input, { target: { value: "2998-06-01T10:00" } });
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Must be after the latest version",
  );
  expect(save).toBeDisabled();

  fireEvent.change(input, { target: { value: "2999-06-01T10:00" } });
  fireEvent.click(save);
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
  const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
  expect(JSON.parse(String(init.body))).toMatchObject({
    disabled: false,
    a: 97,
    expectedSequence: 2,
    effectiveFrom: new Date("2999-06-01T10:00").toISOString(),
  });
});

it("deletes a version after confirmation", async () => {
  const fetchMock = vi
    .fn()
    .mockResolvedValue(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", fetchMock);
  const onChanged = renderEditor();

  fireEvent.click(
    screen.getByRole("button", { name: "Delete threshold version 2" }),
  );
  expect(fetchMock).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Delete v2" }));
  await waitFor(() => expect(onChanged).toHaveBeenCalled());
  const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
  expect(url).toMatch(/\/metrics\/m1\/thresholds\/v2$/);
  expect(init.method).toBe("DELETE");
});
