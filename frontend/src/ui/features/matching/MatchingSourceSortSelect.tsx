import { useEffect, useState } from "react";
import {
  Button as AriaButton,
  Label,
  ListBox,
  ListBoxItem,
  Popover,
  Select,
  SelectValue,
} from "react-aria-components";
import { matchingBoardMessages } from "./matchingBoardMessages";
import {
  matchingBoardClass,
  matchingBoardClasses,
} from "./matchingBoardStyles";
import type { SourceFileSort } from "./sourceFileOrder";
import type { MatchingWorkspaceLocale } from "./types";

export function MatchingSourceSortSelect({
  locale,
  value,
  onChange,
  disabled = false,
  hidden = false,
}: {
  locale: MatchingWorkspaceLocale;
  value: SourceFileSort;
  onChange: (value: SourceFileSort) => void;
  disabled?: boolean;
  hidden?: boolean;
}) {
  const copy = matchingBoardMessages[locale];
  const [open, setOpen] = useState(false);
  useEffect(() => {
    if (hidden) setOpen(false);
  }, [hidden]);

  return (
    <Select
      className="mt-1.5 flex min-w-0 flex-wrap items-center justify-between gap-x-2 gap-y-1"
      selectedKey={value}
      isOpen={open && !hidden}
      onOpenChange={setOpen}
      isDisabled={disabled}
      onSelectionChange={(key) => {
        if (key === "track" || key === "name") onChange(key);
      }}
    >
      <Label className="text-xs uppercase leading-4 tracking-[0.03em] text-[var(--muted)]">
        {copy.sortLabel}
      </Label>
      <AriaButton
        className={matchingBoardClasses(
          "inline-flex min-h-[28px] min-w-[9rem] max-w-full cursor-pointer items-center justify-between gap-1 rounded border border-[var(--line)] bg-[var(--surface)] px-[7px] py-0 text-left text-xs font-[inherit] text-[var(--ink)] hover:border-[var(--control)] hover:text-[var(--accent)] disabled:cursor-not-allowed disabled:opacity-60 pointer-coarse:min-h-10",
          matchingBoardClass.focusRing,
        )}
      >
        <SelectValue />
        <svg
          aria-hidden="true"
          viewBox="0 0 16 16"
          className="size-3 shrink-0"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.5"
        >
          <path d="m4 6 4 4 4-4" />
        </svg>
      </AriaButton>
      <Popover className="z-30 max-h-[240px] min-w-[var(--trigger-width)] overflow-auto rounded border border-[var(--line)] bg-[var(--surface)] p-1 text-[var(--ink)] shadow-[0_8px_24px_#0002]">
        <ListBox className="grid gap-0.5 text-xs outline-none">
          <ListBoxItem
            id="track"
            textValue={copy.sortByTrack}
            className="cursor-pointer rounded px-2 py-[5px] outline-none data-[focused]:bg-[var(--raised)] data-[selected]:bg-[var(--accent-soft)] data-[selected]:text-[var(--accent)] data-[focus-visible]:shadow-[inset_0_0_0_2px_var(--focus)]"
          >
            {copy.sortByTrack}
          </ListBoxItem>
          <ListBoxItem
            id="name"
            textValue={copy.sortByName}
            className="cursor-pointer rounded px-2 py-[5px] outline-none data-[focused]:bg-[var(--raised)] data-[selected]:bg-[var(--accent-soft)] data-[selected]:text-[var(--accent)] data-[focus-visible]:shadow-[inset_0_0_0_2px_var(--focus)]"
          >
            {copy.sortByName}
          </ListBoxItem>
        </ListBox>
      </Popover>
    </Select>
  );
}
