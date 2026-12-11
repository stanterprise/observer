import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { Badge } from "./Badge";

describe("Badge", () => {
  it("renders the accessible label for a test status", () => {
    render(<Badge status="PASSED" />);

    expect(
      screen.getByRole("status", { name: "Test status: passed" }),
    ).toBeVisible();
  });

  it("omits the icon when showIcon is false", () => {
    render(<Badge status="FAILED" showIcon={false} />);

    expect(
      screen.getByRole("status", { name: "Test status: failed" }),
    ).toBeVisible();
    expect(screen.getByRole("status").querySelector("svg")).toBeNull();
  });
});
