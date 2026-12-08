import type {
  GenreMetadataEditorContext,
  GenreMetadataEditorModel,
} from "../../../../ui/features/library/GenreMetadataEditorOutlet";
import type { GenreMetadataState } from "../../../../ui/features/library/GenreMetadataEditorView";
import { useI18n } from "../../demoPreferences";
import type { OriginalTrack } from "../catalogData";
import type { MetadataGenre } from "./projection";
import {
  type GenreReference as DemoGenreReference,
  demoGenreSelection,
  useDemoGenrePickerCatalog,
} from "./useGenrePickerDemoProvider";

type SavedRecordingGenre = {
  state: GenreMetadataState;
  value: DemoGenreReference[];
};

function savedRecordingGenre(track: OriginalTrack): SavedRecordingGenre {
  const override = track.recordingMetadata?.genre;
  if (override !== undefined) {
    if (!override.some((name) => name.trim()))
      return { state: "explicit_empty", value: [] };
    const alignedRefs =
      track.recordingGenreRefs?.length === override.length
        ? track.recordingGenreRefs
        : undefined;
    const value = override.flatMap((name, index) => {
      if (!name.trim()) return [];
      const reference = alignedRefs?.[index];
      if (reference?.name === name) {
        const mapped = metadataGenreReference(reference);
        if (mapped) return [mapped];
      }
      return [{ name }];
    });
    return { state: "value", value };
  }
  const references = track.recordingGenreRefs?.length
    ? track.recordingGenreRefs
    : (track.recordingGenres ?? []).map((name) => ({ name }));
  const value = references.flatMap((genre) => {
    const mapped = metadataGenreReference(genre);
    return mapped ? [mapped] : [];
  });
  return value.length
    ? { state: "value", value }
    : { state: "absent", value: [] };
}

function metadataGenreReference(
  genre: MetadataGenre,
): DemoGenreReference | undefined {
  if (!genre.name?.trim()) return undefined;
  return genre.id ? { id: genre.id, name: genre.name } : { name: genre.name };
}

function withRecordingGenre(
  current: OriginalTrack,
  state: GenreMetadataState,
  value: readonly DemoGenreReference[],
): OriginalTrack {
  const metadata = { ...(current.recordingMetadata ?? {}) };
  const comparison = { ...(current.recordingComparisonOverrides ?? {}) };
  const names = value.flatMap((genre) =>
    genre.name.trim() ? [genre.name] : [],
  );
  if (state === "absent") {
    delete metadata.genre;
    delete comparison.genre;
  } else {
    metadata.genre = state === "value" ? names : [];
    comparison.genre = state === "value" ? names : [];
  }
  const updated: OriginalTrack = { ...current };
  if (Object.keys(metadata).length) updated.recordingMetadata = metadata;
  else delete updated.recordingMetadata;
  if (Object.keys(comparison).length)
    updated.recordingComparisonOverrides = comparison;
  else delete updated.recordingComparisonOverrides;
  if (state === "value") {
    updated.recordingGenres = names;
    updated.recordingGenreRefs = value.flatMap((genre) =>
      genre.name.trim()
        ? [genre.id ? { id: genre.id, name: genre.name } : { name: genre.name }]
        : [],
    );
  } else {
    delete updated.recordingGenres;
    delete updated.recordingGenreRefs;
  }
  return updated;
}

type RecordingGenreEditorProps = {
  track: OriginalTrack;
  genresLoaded: boolean;
  onLoadGenres?: () => void | Promise<void>;
  onRecordingChange: (
    update: (current: OriginalTrack) => OriginalTrack,
  ) => void;
};

export function useRecordingGenreEditorDemoProvider(
  {
    track,
    genresLoaded,
    onLoadGenres,
    onRecordingChange,
  }: RecordingGenreEditorProps,
  { editing }: GenreMetadataEditorContext,
): GenreMetadataEditorModel {
  const { locale } = useI18n();
  const saved = savedRecordingGenre(track);
  const selection = demoGenreSelection(saved.value);
  const picker = useDemoGenrePickerCatalog({
    loaded: genresLoaded,
    onLoad: onLoadGenres,
    lifetime: editing ? "editing" : "saved",
  });

  return {
    owner: "recording",
    locale,
    selected: selection.display,
    savedState: saved.state,
    loadingSaved: false,
    readError: "",
    refreshConflict: false,
    providerGenreBaseline: null,
    picker,
    onSave: ({ draft, draftState }) => {
      const value = selection.resolve(draft);
      onRecordingChange((current) =>
        withRecordingGenre(current, draftState, value),
      );
      return { saved: true };
    },
  };
}
