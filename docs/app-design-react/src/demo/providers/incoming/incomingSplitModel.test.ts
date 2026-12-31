import { expect, it, onTestFinished, vi } from "vitest";
import { createIncomingState, incomingFixtures } from "./incomingModel";
import { canSplitGroup, splitFileIntoNewGroup } from "./incomingSplitModel";

it("requires a second distinct, readable file before splitting a group", () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  onTestFinished(() => {
    vi.unstubAllGlobals();
  });
  const state = createIncomingState();
  const group = state.groups.find(({ id }) => id === "north")!;
  const files = structuredClone(incomingFixtures.files);
  const chosen = "north-f1";
  const remaining = "north-f2";
  group.fileIds = [chosen, chosen, remaining];
  files[remaining].available = false;

  expect(canSplitGroup(group, files)).toBe(false);
  expect(splitFileIntoNewGroup(state, files, group.id, chosen)).toBeNull();

  files[remaining].available = true;
  expect(canSplitGroup(group, files)).toBe(true);
  const next = splitFileIntoNewGroup(state, files, group.id, chosen);
  const sourceIndex = state.groups.indexOf(group);
  expect(next?.groups[sourceIndex].fileIds).toEqual([remaining]);
  expect(next?.groups[sourceIndex + 1].id).toMatch(
    /^split-[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
  );
  expect(next?.groups[sourceIndex + 1].fileIds).toEqual([chosen]);
  expect(group.fileIds).toEqual([chosen, chosen, remaining]);
});
