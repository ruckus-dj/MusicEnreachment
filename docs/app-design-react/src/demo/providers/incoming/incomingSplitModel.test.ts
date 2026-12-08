import { expect, it } from "vitest";
import { createIncomingState, incomingFixtures } from "./incomingModel";
import { canSplitGroup, splitFileIntoNewGroup } from "./incomingSplitModel";

it("requires a second distinct, readable file before splitting a group", () => {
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
  expect(next?.groups[sourceIndex + 1].fileIds).toEqual([chosen]);
  expect(group.fileIds).toEqual([chosen, chosen, remaining]);
});
