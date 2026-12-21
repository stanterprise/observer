import type { TestStatus } from "@/types/common";

export function getRunLifecycleStatus(
  status?: string,
): TestStatus | "COMPLETED" {
  switch (status) {
    case "RUNNING":
      return "RUNNING";
    case "NOT_RUN":
      return "PENDING";
    case "INTERRUPTED":
      return "INTERRUPTED";
    case "PASSED":
    case "FAILED":
    case "FLAKY":
    case "SKIPPED":
    case "BROKEN":
    case "TIMEDOUT":
      return "COMPLETED";
    default:
      return "UNKNOWN";
  }
}
