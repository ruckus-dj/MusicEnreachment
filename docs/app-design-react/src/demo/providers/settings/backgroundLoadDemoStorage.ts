import {
  type BackgroundLoadNumbers,
  backgroundLoadMaxWorkers,
  backgroundLoadQueueIDs,
} from "../../../ui/features/settings/backgroundLoadSettings";
import type { DemoSettings } from "./useSettingsScreenDemoProvider";

type DemoWorkerLimits = Pick<DemoSettings, "backgroundLoad" | "concurrency">;

const storageKey = "melotrove.demo-worker-limits.v1";

function isLimit(value: unknown): value is number {
  return (
    typeof value === "number" &&
    Number.isInteger(value) &&
    value >= 1 &&
    value <= backgroundLoadMaxWorkers
  );
}

function readBackgroundLoad(value: unknown): BackgroundLoadNumbers | undefined {
  if (!value || typeof value !== "object") return undefined;
  const load = value as Partial<BackgroundLoadNumbers>;
  if (
    !isLimit(load.subprocess_limit) ||
    !isLimit(load.musicbrainz_self_hosted_concurrency) ||
    !load.queue_workers ||
    !backgroundLoadQueueIDs.every((queue) =>
      isLimit(load.queue_workers?.[queue]),
    )
  )
    return undefined;
  return {
    subprocess_limit: load.subprocess_limit,
    musicbrainz_self_hosted_concurrency:
      load.musicbrainz_self_hosted_concurrency,
    queue_workers: Object.fromEntries(
      backgroundLoadQueueIDs.map((queue) => [
        queue,
        load.queue_workers?.[queue],
      ]),
    ) as BackgroundLoadNumbers["queue_workers"],
  };
}

/** The demo remembers committed limits separately from the unsaved draft. */
export function readDemoWorkerLimits(storage?: Storage): DemoWorkerLimits {
  try {
    const raw = storage?.getItem(storageKey);
    if (!raw) return {};
    const saved: unknown = JSON.parse(raw);
    if (!saved || typeof saved !== "object") return {};
    const values = saved as DemoWorkerLimits;
    const backgroundLoad = readBackgroundLoad(values.backgroundLoad);
    const concurrency =
      typeof values.concurrency === "string" ? Number(values.concurrency) : 0;
    return {
      ...(backgroundLoad && { backgroundLoad }),
      ...(isLimit(concurrency) && { concurrency: String(concurrency) }),
    };
  } catch {
    return {};
  }
}

export function writeDemoWorkerLimits(
  storage: Storage | undefined,
  { backgroundLoad, concurrency }: DemoWorkerLimits,
) {
  try {
    storage?.setItem(
      storageKey,
      JSON.stringify({ backgroundLoad, concurrency }),
    );
  } catch {
    // The host still holds the committed demo settings in memory.
  }
}
