import { useState } from "react";
import type {
  LibraryEditionOption,
  LibraryEditionsStatus,
  LibraryEditionTracks,
  LibraryEditionTracksStatus,
  LibraryMissingEditionViewProps,
} from "./LibraryMissingEditionView";

const EDITION_PAGE_SIZE = 50;

export interface LibraryEditionPageRequest {
  groupKey: string;
  offset: number;
  limit: number;
  /** A closed picker may see cached results, but must not start a read. */
  enabled: boolean;
}

export interface LibraryEditionTracksRequest {
  groupKey: string;
  /** No track list is requested until the UI identifies an exact edition. */
  editionKey: string | null;
}

export interface LibraryMissingEditionSource {
  key: string;
  useEditionPage: (request: LibraryEditionPageRequest) => {
    status: LibraryEditionsStatus;
    editions: readonly LibraryEditionOption[];
    total?: number;
    error?: string | null;
    retry?: () => void;
  };
  useEditionTracks: (request: LibraryEditionTracksRequest) => {
    status: LibraryEditionTracksStatus;
    tracks?: LibraryEditionTracks | null;
    error?: string | null;
    retry?: () => void;
  };
}

export function useLibraryMissingEditionControls(
  groupKey: string | null,
  initiallyOpen: boolean,
) {
  const [previousKey, setPreviousKey] = useState(groupKey);
  const [pickerOpen, setPickerOpen] = useState(initiallyOpen);
  const [offset, setOffset] = useState(0);
  const [selection, setSelection] = useState<LibraryEditionOption | null>(null);
  if (previousKey !== groupKey) {
    setPreviousKey(groupKey);
    setPickerOpen(initiallyOpen);
    setOffset(0);
    setSelection(null);
  }
  return {
    pickerOpen,
    togglePicker: () => setPickerOpen((open) => !open),
    offset,
    setOffset,
    selection,
    setSelection,
  };
}

export type LibraryMissingEditionControls = ReturnType<
  typeof useLibraryMissingEditionControls
>;

/** Call from a chooser keyed to its group, not from either data provider. */
export function useLibraryMissingEdition(
  source: LibraryMissingEditionSource,
  controls: LibraryMissingEditionControls,
) {
  const { pickerOpen, offset, setOffset, selection, setSelection } = controls;
  const page = source.useEditionPage({
    groupKey: source.key,
    offset,
    limit: EDITION_PAGE_SIZE,
    enabled: pickerOpen,
  });
  const soleEdition =
    page.status === "ready" && page.total === 1 && page.editions.length === 1
      ? page.editions[0]
      : undefined;
  const selectedEdition = soleEdition
    ? pickerOpen
      ? soleEdition
      : null
    : selection;
  const tracks = source.useEditionTracks({
    groupKey: source.key,
    editionKey: selectedEdition?.key ?? null,
  });
  const editions =
    selectedEdition &&
    !page.editions.some((edition) => edition.key === selectedEdition.key)
      ? [selectedEdition, ...page.editions]
      : page.editions;
  const view: Omit<LibraryMissingEditionViewProps, "locale"> = {
    pickerVisible: pickerOpen,
    soleEdition: Boolean(soleEdition),
    editions,
    editionsStatus: page.status,
    editionsError: page.error,
    onRetryEditions: page.retry,
    selectedEditionKey: selectedEdition?.key ?? "",
    onSelectEdition: (key) =>
      setSelection(editions.find((edition) => edition.key === key) ?? null),
    pagination:
      page.total !== undefined && (offset > 0 || page.total > EDITION_PAGE_SIZE)
        ? {
            page: Math.floor(offset / EDITION_PAGE_SIZE) + 1,
            hasPrevious: offset > 0,
            hasNext: offset + EDITION_PAGE_SIZE < page.total,
            onPrevious: () =>
              setOffset(Math.max(0, offset - EDITION_PAGE_SIZE)),
            onNext: () => setOffset(offset + EDITION_PAGE_SIZE),
          }
        : null,
    tracksStatus: tracks.status,
    tracksError: tracks.error,
    onRetryTracks: tracks.retry,
    tracks: tracks.tracks,
  };
  return view;
}
