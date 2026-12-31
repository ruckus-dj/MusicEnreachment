import { createUUID } from "../api/client/uuid";
import {
  getGetIncomingGroupManualPickerSearchQueryKey,
  getIncomingGroupManualPickerSearch,
  listLocalProviderReleases,
  startIncomingGroupManualPickerSearch,
} from "../api/generated/client";
import type {
  LocalProviderPage,
  ManualPickerPage,
  ManualReleaseCard,
} from "../api/generated/client.schemas";
import type {
  ManualSearchMessageKey,
  ManualSearchViewItem,
  ManualSearchViewResults,
} from "../ui/features/matching/manualSearchContract";

export type EditionQuery = {
  groupId: string;
  revision: string;
  query: string;
  offset: number;
  limit: number;
  requestId?: string;
};

type EditionSearch<Result> = {
  code: string;
  name: string;
  acceptsLinks: boolean;
  search: (query: EditionQuery, signal?: AbortSignal) => Promise<Result>;
};

export class ManualPickerMessageError extends Error {
  constructor(
    readonly messageKey: ManualSearchMessageKey,
    readonly status?: number,
    readonly detail?: string,
  ) {
    super(detail || messageKey);
  }
}

// Only classify link-shaped input here. The provider owns recognition and
// extraction of the key, including rejection instead of text fallback.
export function isEditionLink(query: string) {
  return /:\/\/|^\/\/|^https?:/i.test(query.trim());
}

export const localSearch: EditionSearch<ManualSearchViewResults> = {
  code: "local",
  name: "Local",
  acceptsLinks: false,
  async search({ query, offset, limit }, signal) {
    if (isEditionLink(query)) throw new ManualPickerMessageError("invalidLink");
    const response = await listLocalProviderReleases(
      { provider: "local", q: query, limit, offset },
      { cache: "no-store", signal },
    );
    if (response.status !== 200)
      throw new ManualPickerMessageError(
        "localNotAccepted",
        response.status,
        response.data.detail,
      );
    return parseLocalPage(response.data, offset, limit);
  },
};

type DeferredSearch = EditionSearch<string> & {
  resultKey: typeof getGetIncomingGroupManualPickerSearchQueryKey;
  read: (
    query: EditionQuery,
    operationId: string,
    signal?: AbortSignal,
  ) => Promise<ManualSearchViewResults>;
};

export const musicBrainzSearch: DeferredSearch = {
  code: "musicbrainz",
  name: "MusicBrainz",
  acceptsLinks: true,
  resultKey: (...args) =>
    getGetIncomingGroupManualPickerSearchQueryKey(...args),
  async search({ groupId, revision, query, offset, limit, requestId }, signal) {
    const response = await startIncomingGroupManualPickerSearch(
      groupId,
      {
        entity: "release",
        expected_group_revision: revision,
        query,
        offset,
        limit,
        request_id: requestId ?? createUUID(),
      },
      { cache: "no-store", signal },
    );
    if (response.status !== 202) {
      if (isEditionLink(query) && response.status === 422)
        throw new ManualPickerMessageError("invalidLink", response.status);
      throw new ManualPickerMessageError(
        "searchNotAccepted",
        response.status,
        response.data.detail,
      );
    }
    if (!response.data.operation_id)
      throw new ManualPickerMessageError("searchFailed");
    return response.data.operation_id;
  },
  async read({ groupId, offset, limit }, operationId, signal) {
    const response = await getIncomingGroupManualPickerSearch(
      groupId,
      operationId,
      { signal, cache: "no-store" },
    );
    if (response.status !== 200) {
      if (response.data.detail) throw new Error(response.data.detail);
      throw new ManualPickerMessageError("readResultsFailed");
    }
    if (
      response.data.operation_id !== operationId ||
      response.data.group_id !== groupId
    )
      throw new ManualPickerMessageError("invalidResults");
    return parseItems(response.data.payload, offset, limit);
  },
};

export const editionCatalogs = [localSearch, musicBrainzSearch];

export function applicableCatalogs(codes: readonly string[], query: string) {
  return editionCatalogs.filter(
    ({ code, acceptsLinks }) =>
      codes.includes(code) && (!isEditionLink(query) || acceptsLinks),
  );
}

export function musicBrainzSlots(
  limit: number,
  offset: number,
  localCount: number,
) {
  return Math.max(0, limit - Math.max(0, localCount - offset));
}

// Before Local answers, reserve a full MB page if its prefix is unknown.
// Display only the slots left by the actual prefix.
export function musicBrainzWindow(limit: number, offset: number, local = 0) {
  return {
    offset: Math.max(0, offset - local),
    limit: Math.max(1, musicBrainzSlots(limit, offset, local)),
  };
}

export function catalogName(code: string) {
  return editionCatalogs.find((catalog) => catalog.code === code)?.name ?? code;
}

const canonicalMBID =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const canonicalUUID = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;

function nonEmptyString(value?: string) {
  return typeof value === "string" && value.trim() ? value : undefined;
}

function nonNegativeInteger(value?: number) {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0
    ? value
    : undefined;
}

function parseArtistCredit(value: ManualReleaseCard["artist-credit"]) {
  if (!Array.isArray(value)) return undefined;
  let credit = "";
  for (const entry of value) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry))
      return undefined;
    const name =
      nonEmptyString(entry.name) ?? nonEmptyString(entry.artist?.name);
    if (!name) return undefined;
    credit += name;
    if (typeof entry.joinphrase === "string") credit += entry.joinphrase;
  }
  return credit.trim() || undefined;
}

function parseMedia(value: ManualReleaseCard["media"]) {
  if (!Array.isArray(value)) return { formats: [], mediaCount: 0 };
  const formats: string[] = [];
  let mediaCount = 0;
  for (const entry of value) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) continue;
    mediaCount += 1;
    const format = nonEmptyString(entry.format);
    if (format && !formats.includes(format)) formats.push(format);
  }
  return { formats, mediaCount };
}

function sumMediaTracks(value: ManualReleaseCard["media"]) {
  if (!Array.isArray(value) || !value.length) return undefined;
  let total = 0;
  for (const entry of value) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry))
      return undefined;
    const count = nonNegativeInteger(entry["track-count"]);
    if (count === undefined) return undefined;
    total += count;
  }
  return Number.isSafeInteger(total) ? total : undefined;
}

function parseLabels(value: ManualReleaseCard["label-info"]) {
  if (!Array.isArray(value)) return [];
  const labels: { name?: string; catalogNumber?: string }[] = [];
  for (const entry of value) {
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) continue;
    const name = nonEmptyString(entry.label?.name);
    const catalogNumber = nonEmptyString(entry["catalog-number"]);
    if (name || catalogNumber)
      labels.push({
        ...(name ? { name } : {}),
        ...(catalogNumber ? { catalogNumber } : {}),
      });
  }
  return labels;
}

function parseItems(
  payload: ManualPickerPage,
  offset: number,
  limit: number,
): ManualSearchViewResults {
  if (!payload || typeof payload !== "object" || Array.isArray(payload))
    throw new ManualPickerMessageError("invalidResults");
  const { count, offset: resultOffset, releases: rawItems } = payload;
  if (
    !Array.isArray(rawItems) ||
    !Number.isSafeInteger(count) ||
    count < 0 ||
    (offset > 0 && count <= offset) ||
    !Number.isInteger(resultOffset) ||
    resultOffset !== offset ||
    rawItems.length !== Math.min(limit, count - offset)
  )
    throw new ManualPickerMessageError("invalidResults");
  const seen = new Set<string>();
  const items = rawItems.map((value): ManualSearchViewItem => {
    if (!value || typeof value !== "object" || Array.isArray(value))
      throw new ManualPickerMessageError("invalidResults");
    const id = value.id;
    const title = value.title;
    if (
      typeof id !== "string" ||
      !canonicalMBID.test(id) ||
      seen.has(id) ||
      typeof title !== "string" ||
      !title.trim() ||
      (value.score !== undefined &&
        (typeof value.score !== "number" || !Number.isFinite(value.score)))
    )
      throw new ManualPickerMessageError("invalidResults");
    seen.add(id);
    const artistCredit = parseArtistCredit(value["artist-credit"]);
    const releaseGroupTitle = nonEmptyString(value["release-group"]?.title);
    const date = nonEmptyString(value.date);
    const country = nonEmptyString(value.country);
    const trackCount =
      nonNegativeInteger(value["track-count"]) ?? sumMediaTracks(value.media);
    const media = parseMedia(value.media);
    return {
      id,
      title,
      provider: musicBrainzSearch.code,
      href: value.url?.startsWith("https://") ? value.url : undefined,
      ...(artistCredit ? { artistCredit } : {}),
      ...(releaseGroupTitle && releaseGroupTitle !== title
        ? { releaseGroupTitle }
        : {}),
      ...(date ? { date } : {}),
      ...(country ? { country } : {}),
      ...(trackCount !== undefined ? { trackCount } : {}),
      formats: media.formats,
      mediaCount: media.mediaCount,
      labels: parseLabels(value["label-info"]),
      ...(typeof value.score === "number" ? { score: value.score } : {}),
    };
  });
  return { count, items };
}

function parseLocalPage(
  payload: LocalProviderPage,
  offset: number,
  limit: number,
): ManualSearchViewResults {
  if (!payload || typeof payload !== "object" || Array.isArray(payload))
    throw new ManualPickerMessageError("invalidLocalResults");
  const { total, offset: resultOffset, items: rawItems } = payload;
  if (
    !Number.isSafeInteger(total) ||
    total < 0 ||
    !Number.isInteger(resultOffset) ||
    resultOffset !== offset ||
    !Array.isArray(rawItems) ||
    rawItems.length !== Math.min(limit, Math.max(0, total - offset))
  )
    throw new ManualPickerMessageError("invalidLocalResults");
  const seen = new Set<string>();
  const items = rawItems.map((value): ManualSearchViewItem => {
    if (!value || typeof value !== "object" || Array.isArray(value))
      throw new ManualPickerMessageError("invalidLocalResults");
    const id = value.id;
    const title = value.title;
    if (
      typeof id !== "string" ||
      value.provider_code !== localSearch.code ||
      !canonicalUUID.test(id) ||
      seen.has(id) ||
      typeof title !== "string" ||
      !title.trim()
    )
      throw new ManualPickerMessageError("invalidLocalResults");
    seen.add(id);
    const releaseGroupTitle = nonEmptyString(value.release_group_title);
    const edition =
      value.edition &&
      typeof value.edition === "object" &&
      !Array.isArray(value.edition)
        ? value.edition
        : undefined;
    const artistCredit = nonEmptyString(edition?.artist_credit);
    const trackCount = nonNegativeInteger(edition?.track_count);
    const date = nonEmptyString(edition?.release_date);
    const country = nonEmptyString(edition?.country);
    const format = nonEmptyString(edition?.format);
    const label = nonEmptyString(edition?.label);
    const catalogNumber = nonEmptyString(edition?.catalog_number);
    const disambiguation = nonEmptyString(edition?.disambiguation);
    return {
      id,
      title,
      provider: localSearch.code,
      ...(artistCredit ? { artistCredit } : {}),
      ...(trackCount !== undefined ? { trackCount } : {}),
      ...(date ? { date } : {}),
      ...(country ? { country } : {}),
      ...(disambiguation ? { disambiguation } : {}),
      ...(releaseGroupTitle && releaseGroupTitle !== title
        ? { releaseGroupTitle }
        : {}),
      formats: format ? [format] : [],
      mediaCount: 0,
      labels: label || catalogNumber ? [{ name: label, catalogNumber }] : [],
    };
  });
  return { count: total, items };
}
