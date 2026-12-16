/**
 * Static Tailwind utility strings for the portable assignment board.
 *
 * The production feature previously kept these rules in `matching-board.css`.
 * The portable copy is a drop-in standalone module, so the same rules live in
 * reusable static utility strings instead of a stylesheet. Class strings are
 * plain constants: no runtime class translation, no `@apply`.
 */
export const matchingBoardClass = {
  workspacePanel:
    "flex min-h-0 min-w-0 flex-col overflow-hidden rounded-xl border border-[var(--line)] bg-[var(--surface)]",
  workspaceHeader:
    "flex shrink-0 flex-wrap items-center justify-between gap-x-3 gap-y-1 px-3 py-2",
  workspaceScroll:
    "m-0 min-h-0 flex-1 list-none overflow-y-auto overscroll-contain border-t border-[var(--line)] p-0 [scrollbar-gutter:stable]",
  workspaceFooter:
    "flex min-h-13 shrink-0 items-center justify-between gap-2 border-t border-[var(--line)] px-3 py-2",
  workspaceRow:
    "min-w-0 border-b border-[var(--line)] px-2 py-1 last:border-b-0 hover:bg-[var(--raised)] data-[selected]:bg-[var(--accent-soft)]",
  workspaceSource: "grid grid-cols-[minmax(0,1fr)_auto] items-start gap-x-1",
  workspaceSourceSelect:
    "grid min-h-9 w-full min-w-0 cursor-pointer grid-cols-[2.25rem_minmax(0,1fr)_3.25rem] items-baseline gap-x-2 rounded-[var(--control-radius)] border-0 bg-transparent px-1 py-1 text-[var(--ink)]",
  workspaceTrackSelect:
    "flex min-h-9 min-w-0 flex-1 cursor-pointer items-center gap-2 rounded-[var(--control-radius)] border-0 bg-transparent px-1 py-1 text-left text-[var(--ink)]",
  workspaceNumber:
    "truncate text-right text-xs tabular-nums text-[var(--muted)]",
  workspaceTime: "shrink-0 text-right text-xs tabular-nums text-[var(--muted)]",
  workspaceAssignment:
    "col-span-2 col-start-2 flex min-w-0 gap-2 text-left text-xs leading-5 text-[var(--muted)]",
  positionDrop:
    "relative flex min-w-0 flex-col rounded-[var(--control-radius)] data-[drop-target]:outline data-[drop-target]:outline-1 data-[drop-target]:outline-dashed data-[drop-target]:outline-[var(--accent)]",
  positionName:
    "min-w-0 overflow-hidden text-ellipsis whitespace-nowrap text-sm font-medium leading-5",
  positionMedium: "flex-none text-xs leading-4 text-[var(--muted)]",
  autoMarker:
    "flex-none rounded-sm bg-[var(--accent-soft)] px-1 py-0 text-xs leading-4 text-[var(--accent-strong)]",
  score: "flex-none text-xs tabular-nums text-[var(--muted)]",
  dragButton:
    "inline-flex size-9 flex-none cursor-grab items-center justify-center rounded-[var(--control-radius)] border border-transparent bg-transparent p-0 text-[var(--muted)] enabled:hover:border-[var(--control)] enabled:hover:text-[var(--ink)] disabled:cursor-not-allowed disabled:opacity-50 data-[dragging]:opacity-50",
  sourceMeta:
    "overflow-hidden text-ellipsis whitespace-nowrap text-xs leading-5 text-[var(--muted)]",
  dropHint:
    "pointer-events-none absolute end-8 top-1 z-10 whitespace-nowrap rounded-sm border border-[var(--line)] bg-[var(--surface)] px-2 py-1 text-xs font-medium tabular-nums text-[var(--accent-strong)]",
  focusRing:
    "focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--focus)]",
  dragHandleIcon: "size-4",
} as const;

/** Join optional utility strings without duplicating spaces. */
export function matchingBoardClasses(
  ...values: readonly (string | false | null | undefined)[]
): string {
  return values.filter(Boolean).join(" ");
}
