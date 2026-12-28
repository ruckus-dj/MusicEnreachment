import { AppButton } from "../../components/AppButton";
import type { MatchingBoardSource } from "./MatchingBoardSourceLabel";
import { MatchingDropZone, MatchingFileDragHandle } from "./MatchingDnD";
import { matchingBoardMessages } from "./matchingBoardMessages";
import {
  matchingBoardClass,
  matchingBoardClasses,
} from "./matchingBoardStyles";
import { matchingBoardPercent } from "./scoring";
import {
  TrackTagOverrides,
  type TrackTagOverridesProps,
} from "./TrackTagOverrides";
import type {
  MatchingWorkspaceLocale,
  MatchingWorkspacePosition,
} from "./types";

function hasDuration(value?: number | null): value is number {
  return typeof value === "number" && Number.isFinite(value) && value > 0;
}

function time(seconds: number) {
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
}

export function matchingDuration(value?: number | null): string {
  return hasDuration(value) ? time(Math.round(value / 1_000)) : "—";
}

function durationDifference(
  locale: MatchingWorkspaceLocale,
  sourceMs?: number,
  trackMs?: number | null,
) {
  if (!hasDuration(sourceMs) || !hasDuration(trackMs)) return undefined;
  const delta = Math.round(sourceMs / 1_000) - Math.round(trackMs / 1_000);
  const sign = delta < 0 ? "−" : delta > 0 ? "+" : "";
  return `${locale === "ru" ? "Разница" : "Difference"} ${sign}${time(Math.abs(delta))}`;
}

export function MatchingBoardTrack({
  groupId,
  locale,
  position,
  number,
  label,
  multipleMedia,
  selected,
  selectedSourceId,
  occupants,
  automatic,
  scoreFor,
  disabled,
  draggedDurationMs,
  tagOverrides,
  recordingSearch,
  onSelect,
  onSelectPair,
  onAssign,
  onRemove,
  onDragChange,
}: {
  groupId: string;
  locale: MatchingWorkspaceLocale;
  position: MatchingWorkspacePosition;
  number: string;
  label: string;
  multipleMedia: boolean;
  selected: boolean;
  selectedSourceId: string | null;
  occupants: readonly MatchingBoardSource[];
  automatic: readonly MatchingBoardSource[];
  scoreFor: (id: string) => number | undefined;
  disabled: boolean;
  draggedDurationMs?: number;
  tagOverrides?: Omit<TrackTagOverridesProps, "locale">;
  recordingSearch?: { label: string; onOpen: (trackId: string) => void };
  onSelect: () => void;
  onSelectPair: (sourceId: string) => void;
  onAssign: (sourceId: string) => void;
  onRemove?: (sourceId: string) => void;
  onDragChange: (sourceId: string | null) => void;
}) {
  const copy = matchingBoardMessages[locale];
  const assignedIds = new Set(occupants.map((source) => source.id));
  const automaticIds = new Set(automatic.map((source) => source.id));
  const savedOnly = automatic.filter((source) => !assignedIds.has(source.id));
  const trackId = position.track_id;

  function score(id: string) {
    const confidence = scoreFor(id);
    if (confidence === undefined) return null;
    const percent = matchingBoardPercent(confidence);
    return (
      <span
        className={matchingBoardClass.score}
        title={copy.savedScoreLong(percent)}
      >
        {copy.savedScore(percent)}
      </span>
    );
  }

  return (
    <li
      className={matchingBoardClass.workspaceRow}
      aria-label={label}
      data-selected={selected || undefined}
      data-inspected={selected || undefined}
    >
      <MatchingDropZone
        groupId={groupId}
        trackId={trackId}
        trackName={label}
        dropHint={locale === "ru" ? "Отпустите файл" : "Drop file"}
        dropTargetLabel={copy.dropTarget(label)}
        durationDifference={durationDifference(
          locale,
          draggedDurationMs,
          position.durationMs,
        )}
        disabled={disabled}
        onAssign={onAssign}
      >
        <button
          type="button"
          className={matchingBoardClasses(
            matchingBoardClass.workspaceTrackSelect,
            matchingBoardClass.focusRing,
          )}
          aria-pressed={selected}
          data-position-select=""
          aria-label={copy.inspectPosition(label)}
          title={label}
          onClick={onSelect}
        >
          <span
            className={matchingBoardClasses(
              "w-8 shrink-0",
              matchingBoardClass.workspaceNumber,
            )}
          >
            {number}
          </span>
          <span
            className={matchingBoardClasses(
              "flex-1",
              matchingBoardClass.positionName,
            )}
            dir="auto"
          >
            {position.title}
          </span>
          {multipleMedia ? (
            <span className={matchingBoardClass.positionMedium}>
              {copy.disc(position.medium + 1)}
            </span>
          ) : null}
          <span
            className={matchingBoardClasses(
              "w-11",
              matchingBoardClass.workspaceTime,
            )}
          >
            {matchingDuration(position.durationMs)}
          </span>
        </button>
        {occupants.length || savedOnly.length ? (
          <ul className="m-0 list-none space-y-0.5 px-1 pb-1 pl-11">
            {occupants.map((source) => (
              <li key={source.id} className="flex min-w-0 items-center gap-1">
                <button
                  type="button"
                  className={matchingBoardClasses(
                    "flex min-h-9 min-w-0 flex-1 cursor-pointer items-center gap-1.5 rounded-[var(--control-radius)] border-0 bg-transparent text-left text-xs hover:text-[var(--accent-strong)]",
                    matchingBoardClass.focusRing,
                  )}
                  aria-pressed={selected && selectedSourceId === source.id}
                  aria-label={copy.inspectSource(source.label)}
                  title={source.path ?? source.label}
                  onClick={() => onSelectPair(source.id)}
                >
                  <span className="truncate" dir="auto">
                    {source.label}
                  </span>
                  {automaticIds.has(source.id) ? (
                    <span className={matchingBoardClass.autoMarker}>
                      {copy.savedAutomaticShort}
                    </span>
                  ) : null}
                  {score(source.id)}
                </button>
                <MatchingFileDragHandle
                  groupId={groupId}
                  fileId={source.id}
                  name={source.label}
                  available={!disabled && source.available !== false}
                  label={copy.dragFile(source.label)}
                  onDragChange={onDragChange}
                />
                <button
                  type="button"
                  className={matchingBoardClasses(
                    "inline-flex size-9 shrink-0 items-center justify-center rounded-[var(--control-radius)] border-0 bg-transparent text-[var(--muted)] enabled:cursor-pointer enabled:hover:bg-[var(--raised)] enabled:hover:text-[var(--ink)] disabled:opacity-50",
                    matchingBoardClass.focusRing,
                  )}
                  disabled={!onRemove}
                  aria-label={copy.removeFile(source.label, label)}
                  title={copy.removeFile(source.label, label)}
                  onClick={() => onRemove?.(source.id)}
                >
                  <svg
                    aria-hidden="true"
                    viewBox="0 0 16 16"
                    className="size-4"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="1.5"
                  >
                    <path d="m4 4 8 8m0-8-8 8" />
                  </svg>
                </button>
              </li>
            ))}
            {savedOnly.map((source) => (
              <li key={source.id}>
                <button
                  type="button"
                  className={matchingBoardClasses(
                    "flex min-h-9 max-w-full cursor-pointer items-center gap-1.5 rounded-[var(--control-radius)] border-0 bg-transparent text-xs text-[var(--muted)] hover:text-[var(--ink)]",
                    matchingBoardClass.focusRing,
                  )}
                  aria-pressed={selected && selectedSourceId === source.id}
                  title={source.path ?? source.label}
                  onClick={() => onSelectPair(source.id)}
                >
                  <span className={matchingBoardClass.autoMarker}>
                    {copy.savedAutomatic}
                  </span>
                  <span className="truncate" dir="auto">
                    {source.label}
                  </span>
                  {score(source.id)}
                </button>
              </li>
            ))}
          </ul>
        ) : null}
        {tagOverrides ? (
          <TrackTagOverrides {...tagOverrides} locale={locale} />
        ) : null}
        {recordingSearch ? (
          <div className="px-1 pb-1 pl-11">
            <AppButton onPress={() => recordingSearch.onOpen(trackId)}>
              {recordingSearch.label}
            </AppButton>
          </div>
        ) : null}
      </MatchingDropZone>
    </li>
  );
}
