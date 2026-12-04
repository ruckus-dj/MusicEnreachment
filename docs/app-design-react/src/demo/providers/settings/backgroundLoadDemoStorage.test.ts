import { beforeEach, expect, it } from "vitest";
import {
  readDemoWorkerLimits,
  writeDemoWorkerLimits,
} from "./backgroundLoadDemoStorage";

const load = {
  queue_workers: {
    "source-scan": 4,
    "matching-local": 2,
    "publication-preparation": 4,
  },
  subprocess_limit: 6,
  musicbrainz_self_hosted_concurrency: 4,
};

beforeEach(() => {
  window.sessionStorage.clear();
});

it("restores only the committed worker limits from tab storage", () => {
  const saved = { concurrency: "3", backgroundLoad: load };
  expect(readDemoWorkerLimits(window.sessionStorage)).toEqual({});
  writeDemoWorkerLimits(window.sessionStorage, saved);
  expect(readDemoWorkerLimits(window.sessionStorage)).toEqual(saved);
});

it("does not restore malformed or out-of-range worker limits", () => {
  writeDemoWorkerLimits(window.sessionStorage, {
    concurrency: "42",
    backgroundLoad: { ...load, subprocess_limit: 0 },
  });
  expect(readDemoWorkerLimits(window.sessionStorage)).toEqual({});
});
