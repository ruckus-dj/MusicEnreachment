import {
  type Dispatch,
  type SetStateAction,
  useLayoutEffect,
  useRef,
} from "react";
import type { LocalCatalogType } from "../../../ui/features/local-catalog/localCatalogRoute";
import type {
  OwnCatalogAdapter,
  OwnCatalogDetail,
  OwnCatalogEditorDraft,
  OwnCatalogRow,
} from "../../../ui/features/local-catalog/OwnCatalogAdapter";
import type { LocalReleaseGenreCatalogModel } from "../../../ui/features/local-release/LocalReleaseGenreCatalogOutlet";
import { formatLocalDuration } from "../../../ui/features/local-release/localReleaseFormModel";
import {
  genreCatalog as demoGenreCatalog,
  resolveCatalogGenreName,
} from "../genres/catalogue";
import { useGenrePickerDemoProvider } from "../library/metadata/useGenrePickerDemoProvider";
import { localCatalogDetail } from "./localCatalogDetailsView";
import {
  artistDraftToRecord,
  artistRecordToDraft,
  filterLocalCatalogRecords,
  LOCAL_CATALOG_PAGE_SIZE,
  localCatalogArtistNames,
  localCatalogFindArtists,
  localCatalogFindRecordings,
  localCatalogGenreNames,
  localCatalogRecordingTitle,
  localCatalogRecordingWithCredits,
  localCatalogRecords,
  localCatalogReleaseTitle,
  recordingDraftToRecord,
  recordingRecordToDraft,
  releaseDraftToRecord,
  releaseRecordToFormValues,
} from "./localCatalogModel";
import type {
  LocalProviderRecord,
  LocalProviderState,
} from "./localProviderModel";

type LocalCatalogScreenProps = {
  state: LocalProviderState;
  onState: Dispatch<SetStateAction<LocalProviderState>>;
  genresLoaded?: boolean;
  genreOptions?: readonly { id: string; name: string }[];
  onLoadGenres?: () => void | Promise<void>;
};

const demoNoticeDescription = {
  en: "Demo: changes are kept in this page's memory. No API or server calls were made.",
  ru: "Демо: изменения хранятся в памяти страницы. API и серверная часть не вызываются.",
};

const artistOption = (record: LocalProviderRecord) => ({
  id: record.id,
  name: record.name ?? "",
  provider: record.provider,
});

export function useDemoOwnCatalogAdapter({
  state,
  onState,
  genresLoaded = false,
  genreOptions,
  onLoadGenres,
}: LocalCatalogScreenProps): OwnCatalogAdapter {
  const latest = useRef(state);
  useLayoutEffect(() => {
    latest.current = state;
  }, [state]);

  function useGenreCatalog(): LocalReleaseGenreCatalogModel {
    const catalog = useGenrePickerDemoProvider({
      value: [],
      onChange: () => undefined,
      loaded: genresLoaded,
      onLoad: onLoadGenres,
      options: genreOptions,
    });
    const catalogById = new Map(
      (genreOptions ?? demoGenreCatalog).map((item) => [item.id, item]),
    );
    return {
      catalog,
      selection: {
        display: (value) =>
          value.map((item) => {
            const entry = catalogById.get(item.id);
            const name = entry ? resolveCatalogGenreName(entry) : item.name;
            return { id: item.id, name, source_name: name };
          }),
        adapt: (next, current) => {
          const currentById = new Map(current.map((item) => [item.id, item]));
          return next.map(
            (item) =>
              currentById.get(item.id) ?? {
                id: item.id,
                name: item.name,
                source_name: item.source_name,
              },
          );
        },
      },
    };
  }

  function store(
    type: LocalCatalogType,
    record: LocalProviderRecord,
    created = true,
  ) {
    onState((current) => ({
      ...current,
      items: {
        ...current.items,
        [type]: created
          ? [record, ...current.items[type]]
          : current.items[type].map((item) =>
              item.id === record.id ? record : item,
            ),
      },
    }));
    return { id: record.id };
  }

  function prepareDraft(
    type: LocalCatalogType,
    record?: LocalProviderRecord,
  ): OwnCatalogEditorDraft {
    const saved = (next: LocalProviderRecord) => store(type, next, !record);
    if (type === "releases") {
      return {
        kind: type,
        initialValues: record ? releaseRecordToFormValues(record) : undefined,
        save: (draft) =>
          saved(
            releaseDraftToRecord(draft, record, latest.current.items.artists),
          ),
      };
    }
    if (type === "recordings") {
      return {
        kind: type,
        initialValues: record
          ? recordingRecordToDraft(record, latest.current.items.artists)
          : undefined,
        save: (draft) => saved(recordingDraftToRecord(draft, record)),
      };
    }
    return {
      kind: type,
      initialValues: record ? artistRecordToDraft(record) : undefined,
      save: (draft) =>
        saved(
          artistDraftToRecord(
            {
              ...draft,
              name: draft.name.trim(),
              sortName: draft.sortName.trim(),
              disambiguation: record?.disambiguation ?? "",
            },
            record,
          ),
        ),
    };
  }

  return {
    pageSize: LOCAL_CATALOG_PAGE_SIZE,
    revision: state.items,
    noticeDescription: demoNoticeDescription,
    list: ({ type, query, offset, limit }) => {
      const records = filterLocalCatalogRecords(
        state,
        type,
        localCatalogRecords(state, type),
        query,
      );
      return {
        total: records.length,
        rows: records.slice(offset, offset + limit).map((record) => ({
          id: record.id,
          title:
            type === "artists"
              ? (record.name ?? "")
              : type === "recordings"
                ? localCatalogRecordingTitle(record)
                : localCatalogReleaseTitle(record),
          detail: rowDetails(state, type, record),
        })),
      };
    },
    read: ({ type, id }): OwnCatalogDetail | undefined => {
      const record = localCatalogRecords(state, type).find(
        (item) => item.id === id,
      );
      if (!record) return undefined;
      return {
        ...localCatalogDetail({ state, type, record }),
        prepareEdit: () => prepareDraft(type, record),
      };
    },
    prepareCreate: ({ type }) => prepareDraft(type),
    artists: state.items.artists.map(artistOption),
    recordings: state.items.recordings.map((item) =>
      localCatalogRecordingWithCredits(item, state.items.artists),
    ),
    findArtists: async (query, signal) =>
      signal?.aborted
        ? []
        : localCatalogFindArtists(state.items.artists, query).map(artistOption),
    findRecordings: async (query, signal) =>
      signal?.aborted
        ? []
        : localCatalogFindRecordings(
            state.items.recordings,
            state.items.artists,
            query,
          ),
    saveRecording: (data) => {
      const record = {
        ...recordingDraftToRecord(
          {
            title: data.title,
            durationInput: formatLocalDuration(data.duration_ms),
            tags: "",
            genres: [],
            credits: data.credits ?? [],
          },
          undefined,
        ),
        duration_ms: data.duration_ms ?? null,
        credits: data.credits,
      };
      store("recordings", record);
      return record;
    },
    saveArtist: ({ name }) => {
      const record = artistDraftToRecord(
        { name, sortName: "", disambiguation: "", tags: "", genres: [] },
        undefined,
      );
      store("artists", record);
      return artistOption(record);
    },
    useGenreCatalog,
  };
}

function rowDetails(
  state: LocalProviderState,
  type: LocalCatalogType,
  record: LocalProviderRecord,
): OwnCatalogRow["detail"] {
  if (type === "artists") {
    return {
      kind: type,
      genres: localCatalogGenreNames(record),
      linkedReleaseCount: state.items.releases.filter((release) =>
        release.artistIds?.includes(record.id),
      ).length,
    };
  }
  const artistCredit =
    record.credits
      ?.map((credit) => `${credit.creditName}${credit.joinPhrase ?? ""}`)
      .join("")
      .trim() || localCatalogArtistNames(state, record.artistIds).join(", ");
  if (type === "recordings") {
    return { kind: type, artistCredit, durationMs: record.duration_ms };
  }
  return {
    kind: type,
    artistCredit,
    trackCount: record.tracks?.length ?? 0,
    disambiguation: record.disambiguation,
    releaseDate: record.release_date,
    country: record.country_code,
    format: record.format,
    label: record.label,
    catalogNumber: record.catalog_number,
  };
}
