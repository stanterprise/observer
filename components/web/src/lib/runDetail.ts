import { apiUrl } from "@/lib/config";
import type { Test } from "@/types/testCase";
import type { TestRun } from "@/types/testRun";
import type { TestSuite } from "@/types/testSuite";

export type RunDetailFetchResult = {
  data: TestRun;
  unchanged: boolean;
};

type CachedRunDetail = {
  data: TestRun;
  etag?: string;
};

const inFlightRunDetailRequests = new Map<
  string,
  Promise<RunDetailFetchResult>
>();
const cachedRunDetails = new Map<string, CachedRunDetail>();
const suppressedRunDetailCache = new Set<string>();

export function invalidateRunDetailRequest(
  id: string,
  kind?: "detail" | "summary",
): void {
  const keys = kind ? [`${kind}:${id}`] : [`detail:${id}`, `summary:${id}`];
  for (const key of keys) {
    inFlightRunDetailRequests.delete(key);
    cachedRunDetails.delete(key);
  }
}

export function releaseRunDetailCache(
  id: string,
  kind: "detail" | "summary",
): void {
  const key = `${kind}:${id}`;
  cachedRunDetails.delete(key);
  if (inFlightRunDetailRequests.has(key)) {
    suppressedRunDetailCache.add(key);
  }
}

export async function fetchRunDetailData(id: string): Promise<TestRun> {
  return (await fetchRunDetailDataWithStatus(id)).data;
}

export async function fetchRunDetailDataWithStatus(
  id: string,
): Promise<RunDetailFetchResult> {
  return fetchRunData(id, "detail");
}

export async function fetchRunSummaryData(
  id: string,
): Promise<RunDetailFetchResult> {
  return fetchRunData(id, "summary");
}

async function fetchRunData(
  id: string,
  kind: "detail" | "summary",
): Promise<RunDetailFetchResult> {
  const key = `${kind}:${id}`;
  suppressedRunDetailCache.delete(key);
  const existingRequest = inFlightRunDetailRequests.get(key);
  if (existingRequest) {
    return existingRequest;
  }

  const cached = cachedRunDetails.get(key);
  const path = kind === "summary" ? `/runs/${id}/summary` : `/runs/${id}`;
  const headers = cached?.etag ? { "If-None-Match": cached.etag } : undefined;
  const request = fetch(apiUrl(path), { headers })
    .then(async (response) => {
      if (response.status === 304) {
        if (!cached) {
          throw new Error("Run detail was not cached for a 304 response");
        }
        if (
          inFlightRunDetailRequests.get(key) === request &&
          !suppressedRunDetailCache.has(key)
        ) {
          cachedRunDetails.set(key, cached);
        }
        return { data: cached.data, unchanged: true };
      }
      if (!response.ok) {
        throw new Error(`Failed to fetch run details: ${response.statusText}`);
      }

      const data = normalizeRunDetail(await response.json());
      if (
        inFlightRunDetailRequests.get(key) === request &&
        !suppressedRunDetailCache.has(key)
      ) {
        cachedRunDetails.set(key, {
          data,
          etag: response.headers.get("ETag") ?? undefined,
        });
      }
      return { data, unchanged: false };
    })
    .finally(() => {
      if (inFlightRunDetailRequests.get(key) === request) {
        inFlightRunDetailRequests.delete(key);
        suppressedRunDetailCache.delete(key);
      }
    });

  inFlightRunDetailRequests.set(key, request);
  return request;
}

export function normalizeRunDetail(data: TestRun): TestRun {
  const nestedSuites = data.suites ?? [];
  const suites = flattenSuites(nestedSuites);
  const tests = dedupeTests([
    ...(data.tests ?? []),
    ...flattenSuiteTests(nestedSuites),
  ]);

  return {
    ...data,
    suites,
    tests,
    statistics: computeStatistics(tests, data.id, data.name),
  };
}

function flattenSuiteTests(suites: TestSuite[]): Test[] {
  const flattened: Test[] = [];

  const visit = (suite: TestSuite) => {
    flattened.push(...(suite.tests ?? []));
    suite.suites?.forEach(visit);
  };

  suites.forEach(visit);
  return flattened;
}

function flattenSuites(suites: TestSuite[]): TestSuite[] {
  const flattened: TestSuite[] = [];

  const visit = (suite: TestSuite) => {
    flattened.push({
      ...suite,
      tests: [],
      suites: [],
    });
    suite.suites?.forEach(visit);
  };

  suites.forEach(visit);
  return flattened;
}

function dedupeTests(tests: Test[]): Test[] {
  const byKey = new Map<string, Test>();

  for (const test of tests) {
    byKey.set(`${test.id}:${test.suiteId ?? ""}`, test);
  }

  return Array.from(byKey.values());
}

function computeStatistics(tests: Test[], runId: string, name: string) {
  return {
    runId,
    name,
    total: tests.length,
    passed: tests.filter(
      (test) => test.status === "PASSED" || test.status === "FLAKY",
    ).length,
    flaky: tests.filter((test) => test.status === "FLAKY").length,
    failed: tests.filter((test) => test.status === "FAILED").length,
    skipped: tests.filter((test) => test.status === "SKIPPED").length,
    running: tests.filter((test) => test.status === "RUNNING").length,
    pending: tests.filter((test) => test.status === "PENDING").length,
    notRun: tests.filter((test) => test.status === "NOT_RUN").length,
    broken: tests.filter((test) => test.status === "BROKEN").length,
    timedout: tests.filter((test) => test.status === "TIMEDOUT").length,
    interrupted: tests.filter((test) => test.status === "INTERRUPTED").length,
    unknown: tests.filter((test) => test.status === "UNKNOWN").length,
    expected: tests.filter(
      (test) => test.status === "PASSED" && (test.attempts?.length ?? 0) === 1,
    ).length,
  };
}
