import { describe, expect, it, vi } from "vitest";
import { createMemoryStorage } from "../../test/memoryStorage";

async function reloadDraftStorage() {
  vi.resetModules();
  return import("./settingsDraft");
}

describe("settings draft persistence", () => {
  it("restores raw drafts from storage and discards stale data", async () => {
    const storage = createMemoryStorage();
    const snapshot = {
      sourceFileConcurrency: {
        value: "invalid 8",
        baseline: "4",
        revision: 2,
      },
      publicationPathTemplate: {
        value: "old template",
        baseline: "old template",
        revision: 0,
      },
    };

    const initial = await reloadDraftStorage();
    expect(initial.writeSettingsDraft(storage, snapshot)).toBe(true);
    const reloaded = await reloadDraftStorage();
    expect(reloaded.readSettingsDraft(storage)).toEqual(snapshot);

    expect(reloaded.writeSettingsDraft(storage, null)).toBe(true);
    const discarded = await reloadDraftStorage();
    expect(discarded.readSettingsDraft(storage)).toBeNull();
  });
});
