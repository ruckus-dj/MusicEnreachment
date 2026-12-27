import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  editSearchInterval,
  mergeSettingsDraft,
  rebaseSettingsDraft,
  settingsDraftConflicts,
  settingsDraftIsDirty,
  validConcurrency,
} from "./settingsDraft";

type SettingsDraftSnapshot = Parameters<typeof mergeSettingsDraft>[0];

const baseline: SettingsDraftSnapshot["value"] = {
  concurrency: "4",
  matchingPairThreshold: "0.70",
  toolsPath: "/tools",
  toolsPathCandidate: "/tools",
  publicationTemplate: "{ALBUM_NAME}",
  workDirectory: "",
  outputDirectory: "/srv/music",
  musicBrainzMode: "public",
  musicBrainzURL: "",
  musicBrainzDelay: "0",
  musicBrainzMetadataInterval: "336",
  musicBrainzSearchInterval: "720",
  localSearchInterval: "720",
  backgroundQueueSourceScan: "3",
  backgroundQueueMatchingLocal: "4",
  backgroundQueuePublicationPreparation: "5",
  backgroundSubprocessLimit: "6",
  backgroundSelfHostedConcurrency: "7",
};

async function reloadDraftStorage() {
  vi.resetModules();
  return import("./settingsDraft");
}

beforeEach(() => window.sessionStorage.clear());
afterEach(() => vi.restoreAllMocks());

describe("settings text drafts", () => {
  it("round-trips in session storage and can be explicitly discarded", async () => {
    const storage = window.sessionStorage;
    const snapshot: SettingsDraftSnapshot = {
      baseline,
      value: { ...baseline, concurrency: "not valid", localSearchInterval: "" },
    };
    const initial = await reloadDraftStorage();
    expect(initial.writeSettingsDraft(storage, snapshot)).toBe(true);
    const reloaded = await reloadDraftStorage();
    expect(reloaded.readSettingsDraft(storage)).toEqual(snapshot);
    expect(reloaded.writeSettingsDraft(storage, null)).toBe(true);
    expect(storage.length).toBe(0);
  });

  it("keeps older edits and takes both missing intervals from current settings", async () => {
    const { readSettingsDraft } = await reloadDraftStorage();
    const legacy = {
      ...baseline,
      musicBrainzSearchInterval: undefined,
      localSearchInterval: undefined,
    };
    window.sessionStorage.setItem(
      "melotrove.settings-text-draft.v1",
      JSON.stringify({
        baseline: legacy,
        value: { ...legacy, concurrency: "8" },
      }),
    );
    const restored = readSettingsDraft(window.sessionStorage);
    if (!restored) throw new Error("Missing draft");
    const current = {
      ...baseline,
      musicBrainzSearchInterval: "48",
      localSearchInterval: "96",
    };
    expect(rebaseSettingsDraft(restored, current)).toEqual({
      baseline: current,
      value: { ...current, concurrency: "8" },
    });
  });

  it("keeps a superseded interval in conflict across reload until the saved value is entered", async () => {
    const field = "localSearchInterval";
    const current = { ...baseline, [field]: "744" };
    const edited = { baseline, value: { ...baseline, [field]: "48" } };
    const draft = editSearchInterval(edited, field, "720", current[field]);
    const storage = window.sessionStorage;
    const initial = await reloadDraftStorage();
    initial.writeSettingsDraft(storage, draft);
    const restored = (await reloadDraftStorage()).readSettingsDraft(storage);
    if (!restored) throw new Error("Missing draft");
    const { value, baseline: base } = rebaseSettingsDraft(restored, current);
    expect(value[field]).toBe("720");
    expect(settingsDraftIsDirty(value, base)).toBe(true);
    expect(settingsDraftConflicts(base, current, value)).toEqual([field]);
    expect(editSearchInterval(restored, field, "744", current[field])).toEqual({
      value: current,
      baseline: current,
    });
  });

  it("ignores malformed storage and tolerates unavailable storage", async () => {
    const { readSettingsDraft, writeSettingsDraft } =
      await reloadDraftStorage();
    const storage = window.sessionStorage;
    storage.setItem("melotrove.settings-text-draft.v1", "{bad json");
    expect(readSettingsDraft(storage)).toBeNull();
    expect(readSettingsDraft(undefined)).toBeNull();
    expect(() => writeSettingsDraft(undefined, null)).not.toThrow();
  });

  it("survives a throwing sessionStorage getter through the in-memory fallback", async () => {
    const { getSettingsDraftStorage, readSettingsDraft, writeSettingsDraft } =
      await reloadDraftStorage();
    vi.spyOn(window, "sessionStorage", "get").mockImplementation(() => {
      throw new DOMException("denied", "SecurityError");
    });
    const snapshot: SettingsDraftSnapshot = {
      baseline,
      value: { ...baseline, concurrency: "invalid" },
    };
    const storage = getSettingsDraftStorage();
    expect(storage).toBeUndefined();
    expect(writeSettingsDraft(storage, snapshot)).toBe(false);
    expect(readSettingsDraft(storage)).toEqual(snapshot);
  });

  it("keeps the newest snapshot and an explicit discard tombstone when storage throws", async () => {
    const { readSettingsDraft, writeSettingsDraft } =
      await reloadDraftStorage();
    const stale: SettingsDraftSnapshot = {
      baseline,
      value: { ...baseline, concurrency: "5" },
    };
    const newest: SettingsDraftSnapshot = {
      baseline,
      value: { ...baseline, concurrency: "invalid" },
    };
    const storage = {
      getItem: () => JSON.stringify(stale),
      setItem: () => {
        throw new DOMException("full", "QuotaExceededError");
      },
      removeItem: () => {
        throw new DOMException("denied", "SecurityError");
      },
    } as unknown as Storage;
    expect(readSettingsDraft(storage)).toEqual(stale);
    expect(writeSettingsDraft(storage, newest)).toBe(false);
    expect(readSettingsDraft(storage)).toEqual(newest);
    expect(writeSettingsDraft(storage, null)).toBe(false);
    expect(readSettingsDraft(storage)).toBeNull();
  });

  it("persists a discard tombstone if removeItem fails but setItem works", async () => {
    let stored = JSON.stringify({ baseline, value: baseline });
    const storage = {
      getItem: () => stored,
      setItem: (_key: string, value: string) => {
        stored = value;
      },
      removeItem: () => {
        throw new Error("remove denied");
      },
    } as unknown as Storage;
    const initial = await reloadDraftStorage();
    expect(initial.readSettingsDraft(storage)).not.toBeNull();
    expect(initial.writeSettingsDraft(storage, null)).toBe(true);
    const reloaded = await reloadDraftStorage();
    expect(reloaded.readSettingsDraft(storage)).toBeNull();
  });

  it("tracks dirty fields and conflicts against captured per-field baselines", () => {
    const draft = { ...baseline, concurrency: "8" };
    expect(settingsDraftIsDirty(draft, baseline)).toBe(true);
    expect(
      settingsDraftConflicts(baseline, {
        ...baseline,
        toolsPath: "/new-tools",
      }),
    ).toEqual(["toolsPath"]);
    expect(
      settingsDraftConflicts(baseline, {
        ...baseline,
        musicBrainzMode: "public",
      }),
    ).toEqual([]);
    expect(
      settingsDraftConflicts(
        baseline,
        { ...baseline, musicBrainzMode: "self-hosted" },
        draft,
      ),
    ).toEqual([]);
  });

  it("rebases untouched external values while preserving edited values and conflicts", () => {
    const snapshot: SettingsDraftSnapshot = {
      baseline,
      value: { ...baseline, concurrency: "8" },
    };
    const current = {
      ...baseline,
      musicBrainzURL: "https://new.example",
      musicBrainzMode: "self-hosted" as const,
    };
    const rebased = rebaseSettingsDraft(snapshot, current);
    expect(rebased.value.concurrency).toBe("8");
    expect(rebased.baseline.concurrency).toBe("4");
    expect(rebased.value.musicBrainzURL).toBe("https://new.example");
    expect(rebased.baseline.musicBrainzMode).toBe("self-hosted");
    expect(
      settingsDraftConflicts(rebased.baseline, current, rebased.value),
    ).toEqual([]);
  });

  it("rebases a clean tools path before a candidate begins and conflicts after it begins", () => {
    const clean = { value: baseline, baseline };
    expect(settingsDraftIsDirty(clean.value, baseline)).toBe(false);
    const current = {
      ...baseline,
      toolsPath: "/new-tools",
      toolsPathCandidate: "/new-tools",
    };
    const rebased = rebaseSettingsDraft(clean, current);
    expect(rebased.value.toolsPath).toBe("/new-tools");
    expect(rebased.baseline.toolsPath).toBe("/new-tools");
    expect(rebased.value.toolsPathCandidate).toBe("/new-tools");
    const candidate = {
      ...rebased,
      value: { ...rebased.value, toolsPathCandidate: "/candidate" },
    };
    const newer = {
      ...current,
      toolsPath: "/externally-updated",
      toolsPathCandidate: "/externally-updated",
    };
    expect(rebaseSettingsDraft(candidate, newer)).toBe(candidate);
    expect(
      settingsDraftConflicts(candidate.baseline, newer, candidate.value),
    ).toEqual(["toolsPath"]);
    const moved = rebaseSettingsDraft(candidate, {
      ...current,
      toolsPath: "/candidate",
      toolsPathCandidate: "/candidate",
    });
    expect(settingsDraftIsDirty(moved.value, moved.baseline)).toBe(false);
  });

  it("merges only changed draft fields and keeps latest untouched settings", () => {
    const snapshot = {
      baseline,
      value: { ...baseline, concurrency: "8" },
    };
    const latest = {
      ...baseline,
      musicBrainzURL: "https://latest.example",
      musicBrainzDelay: "5",
    };
    const merged = mergeSettingsDraft(snapshot, latest);
    expect(merged.concurrency).toBe("8");
    expect(merged.musicBrainzURL).toBe("https://latest.example");
    expect(merged.musicBrainzDelay).toBe("5");
  });

  it("retains a genuine edited-field conflict until its draft is explicitly merged", () => {
    const snapshot = {
      baseline,
      value: { ...baseline, musicBrainzURL: "https://mine.example" },
    };
    const current = { ...baseline, musicBrainzURL: "https://theirs.example" };
    const rebased = rebaseSettingsDraft(snapshot, current);
    expect(
      settingsDraftConflicts(rebased.baseline, current, rebased.value),
    ).toEqual(["musicBrainzURL"]);
    expect(mergeSettingsDraft(rebased, current).musicBrainzURL).toBe(
      "https://mine.example",
    );
  });

  it("validates whole-number concurrency from 1 to 32 without normalizing the draft", () => {
    expect(validConcurrency("4")).toBe(true);
    expect(validConcurrency("32")).toBe(true);
    expect(validConcurrency(" 04 ")).toBe(false);
    expect(validConcurrency("0")).toBe(false);
    expect(validConcurrency("33")).toBe(false);
    expect(validConcurrency("9007199254740992")).toBe(false);
  });
});
