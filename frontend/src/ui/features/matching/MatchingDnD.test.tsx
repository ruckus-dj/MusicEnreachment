import { render } from "@testing-library/react";
import { useDrop } from "react-aria-components";
import { expect, it, vi } from "vitest";
import { MatchingDropZone } from "./MatchingDnD";

vi.mock("react-aria-components", async (importOriginal) => ({
  ...(await importOriginal<typeof import("react-aria-components")>()),
  useDrop: vi.fn(() => ({
    dropProps: {},
    dropButtonProps: {},
    isDropTarget: false,
  })),
}));

it.each([
  ['{"groupId":"group-1","fileId":"member-2"}', true],
  ['{"groupId":"group-2","fileId":"member-2"}', false],
  ["not json", false],
] as const)("only assigns valid matching drop data: %s", async (value, valid) => {
  const onAssign = vi.fn(() => true);
  render(
    <MatchingDropZone
      groupId="group-1"
      trackId="track-1"
      trackName="First Light"
      dropHint="Assign file"
      dropTargetLabel="Assign file to First Light"
      onAssign={onAssign}
    >
      <div />
    </MatchingDropZone>,
  );
  const drop = vi.mocked(useDrop).mock.lastCall?.[0].onDrop;
  expect(drop).toBeDefined();
  await drop?.({
    type: "drop",
    x: 0,
    y: 0,
    dropOperation: "copy",
    items: [
      {
        kind: "text",
        types: new Set(["application/x-melotrove-matching-file"]),
        getText: async () => value,
      },
    ],
  });
  if (valid) expect(onAssign).toHaveBeenCalledExactlyOnceWith("member-2");
  else expect(onAssign).not.toHaveBeenCalled();
});
