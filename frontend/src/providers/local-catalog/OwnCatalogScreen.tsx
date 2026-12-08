import { useRef, useState } from "react";
import { apiResponseError } from "../../api/client/errors";
import {
  createLocalProviderArtist,
  createLocalProviderRecording,
  createLocalProviderRelease,
  listLocalProviderArtists,
  listLocalProviderRecordings,
  listLocalProviderReleases,
  readLocalProviderArtist,
  readLocalProviderRecording,
  readLocalProviderRelease,
  updateLocalProviderArtist,
  updateLocalProviderRecording,
  updateLocalProviderRelease,
} from "../../api/generated/client";
import type {
  LocalProviderItem,
  LocalProviderWrite,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type {
  OwnCatalogAdapter,
  OwnCatalogDetail,
  OwnCatalogEditorDraft,
  OwnCatalogSaveResult,
} from "../../ui/features/local-catalog/OwnCatalogAdapter";
import type { LocalReleaseGenreCatalogModel } from "../../ui/features/local-release/LocalReleaseGenreCatalogOutlet";
import type { LocalReleaseArtist } from "../../ui/features/local-release/localReleaseFormModel";
import {
  findLocalReleaseArtists,
  findSavedLocalReleaseRecordings,
} from "../local-release/localReleaseLookups";
import {
  catalogCreateIdentity,
  writeCatalogRecord,
} from "../local-release/localReleaseWrites";
import { useProviderGenreCatalog } from "../local-release/ProviderCatalogGenreField";
import { ownCatalogDetail } from "./ownCatalogDetailModel";
import { saveLocalArtist, saveLocalRecording } from "./ownCatalogLookups";
import {
  artistDraftToWrite,
  artistRecordToDraft,
  OWN_CATALOG_PAGE_SIZE,
  type OwnCatalogType,
  ownCatalogRowDetails,
  ownCatalogTitle,
  recordingDraftToWrite,
  recordingRecordToDraft,
  releaseDraftToWrite,
  releaseRecordRecordings,
  releaseRecordToFormValues,
} from "./ownCatalogModel";

const catalogID = /^[a-f\d]{8}(?:-[a-f\d]{4}){3}-[a-f\d]{12}$/i;
const requestOptions = (signal: AbortSignal) =>
  ({ cache: "no-store", signal }) satisfies RequestInit;

const catalogEndpoints = {
  artists: {
    kind: "artist",
    list: listLocalProviderArtists,
    read: readLocalProviderArtist,
    create: createLocalProviderArtist,
    update: updateLocalProviderArtist,
  },
  recordings: {
    kind: "recording",
    list: listLocalProviderRecordings,
    read: readLocalProviderRecording,
    create: createLocalProviderRecording,
    update: updateLocalProviderRecording,
  },
  releases: {
    kind: "release",
    list: listLocalProviderReleases,
    read: readLocalProviderRelease,
    create: createLocalProviderRelease,
    update: updateLocalProviderRelease,
  },
} as const;

const listOwnCatalog: OwnCatalogAdapter["list"] = async (
  { type, query, limit, offset },
  signal,
) => {
  const response = await catalogEndpoints[type].list(
    { provider: "local", ...(query ? { q: query } : {}), limit, offset },
    requestOptions(signal),
  );
  if (response.status !== 200) throw apiResponseError(response);
  return {
    total: response.data.total,
    rows: (response.data.items ?? [])
      .filter((item) => item.provider_code === "local")
      .map((item) => ({
        id: item.id,
        title: ownCatalogTitle(type, item),
        detail: ownCatalogRowDetails(type, item),
      })),
  };
};

function useGenreCatalog(): LocalReleaseGenreCatalogModel {
  const { locale } = useI18n();
  return { catalog: useProviderGenreCatalog(locale) };
}

export function useProductionOwnCatalogAdapter(): OwnCatalogAdapter {
  const [artists, setArtists] = useState<LocalReleaseArtist[]>([]);
  const knownArtists = useRef(new Map<string, string>());

  function rememberArtists(found: readonly LocalReleaseArtist[]) {
    if (!found.length) return;
    for (const artist of found)
      knownArtists.current.set(artist.id, artist.name ?? "");
    setArtists((current) => {
      const merged = new Map(current.map((artist) => [artist.id, artist]));
      for (const artist of found) merged.set(artist.id, artist);
      return [...merged.values()];
    });
  }

  function detailFor(
    type: OwnCatalogType,
    item: LocalProviderItem,
  ): OwnCatalogDetail {
    return {
      ...ownCatalogDetail(type, item),
      prepareEdit: () => prepareDraft(type, item),
    };
  }

  async function saveRecord(
    type: OwnCatalogType,
    record: LocalProviderItem | undefined,
    body: LocalProviderWrite,
    title: string,
  ): Promise<OwnCatalogSaveResult> {
    const { kind, create, update } = catalogEndpoints[type];
    const item = record
      ? await writeCatalogRecord(`${kind}:update:${record.id}`, () =>
          update(record.id, body),
        )
      : await writeCatalogRecord(catalogCreateIdentity(kind, title), () =>
          create(body),
        );
    if (type === "artists") {
      rememberArtists([
        { id: item.id, name: item.name ?? title, provider: "Local" },
      ]);
    }
    return record
      ? { id: item.id, detail: detailFor(type, item) }
      : { id: item.id };
  }

  function prepareDraft(
    type: OwnCatalogType,
    record?: LocalProviderItem,
  ): OwnCatalogEditorDraft {
    switch (type) {
      case "artists":
        return {
          kind: type,
          initialValues: record ? artistRecordToDraft(record) : undefined,
          save: (draft) =>
            saveRecord(type, record, artistDraftToWrite(draft), draft.name),
        };
      case "recordings":
        return {
          kind: type,
          initialValues: record ? recordingRecordToDraft(record) : undefined,
          save: (draft) =>
            saveRecord(
              type,
              record,
              recordingDraftToWrite(record, draft),
              draft.title,
            ),
        };
      case "releases":
        return {
          kind: type,
          initialValues: record ? releaseRecordToFormValues(record) : undefined,
          artists: record?.credits?.map((credit) => ({
            id: credit.artist_id,
            name: credit.credit_name || credit.artist_name,
            provider:
              credit.provider_code === "local" ? "Local" : credit.provider_code,
          })),
          recordings: record ? releaseRecordRecordings(record) : undefined,
          save: (draft) =>
            saveRecord(
              type,
              record,
              releaseDraftToWrite(record, draft, knownArtists.current),
              draft.release_group_title,
            ),
        };
    }
  }

  return {
    pageSize: OWN_CATALOG_PAGE_SIZE,
    list: listOwnCatalog,
    read: async ({ type, id }, signal) => {
      if (!catalogID.test(id)) return undefined;
      const response = await catalogEndpoints[type].read(
        id,
        requestOptions(signal),
      );
      if (response.status !== 200) throw apiResponseError(response);
      const item = response.data;
      if (item.id !== id || item.provider_code !== "local") return undefined;
      return detailFor(type, item);
    },
    prepareCreate: ({ type }) => prepareDraft(type),
    artists,
    findArtists: async (query, signal) => {
      const found = await findLocalReleaseArtists(query, signal);
      if (!signal?.aborted) rememberArtists(found);
      return found;
    },
    findRecordings: findSavedLocalReleaseRecordings,
    saveArtist: async (draft) => {
      const artist = await saveLocalArtist(draft);
      rememberArtists([artist]);
      return artist;
    },
    saveRecording: saveLocalRecording,
    useGenreCatalog,
  };
}
