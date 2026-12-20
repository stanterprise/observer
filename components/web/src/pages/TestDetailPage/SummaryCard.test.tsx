import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import type { Test } from "@/types/testCase";
import SummaryCard from "./SummaryCard";

afterEach(() => vi.unstubAllGlobals());

const renderCard = (test: Partial<Test>) =>
  render(
    <MemoryRouter>
      <SummaryCard
        test={
          {
            id: "test-1",
            runId: "run-1",
            title: "logs in",
            createdAt: "2026-01-01T00:00:00Z",
            updatedAt: "2026-01-01T00:00:00Z",
            ...test,
          } as Test
        }
        testStatus="PASSED"
        attempts={[]}
        legacySteps={[]}
      />
    </MemoryRouter>,
  );

it("shows the test location under the title and copies it", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });
  renderCard({
    location:
      "/home/runner/work/sample_test_repo/sample_test_repo/tests/ui/login.spec.ts:8:5",
  });

  expect(screen.getByText("tests/ui/login.spec.ts:8:5")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Copy location" }));

  expect(writeText).toHaveBeenCalledWith("tests/ui/login.spec.ts:8:5");
  await screen.findByRole("button", { name: "Location copied" });
});

it("falls back to the test ID when no location was reported", () => {
  renderCard({ location: undefined });

  expect(screen.queryByRole("button", { name: "Copy location" })).toBeNull();
  expect(screen.getAllByText("test-1").length).toBe(2);
});
