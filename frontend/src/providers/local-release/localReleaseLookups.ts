import { subscribeToOperation } from "../../api/client/operations";
import {
  getOperation,
  listLocalProviderArtists,
  listLocalProviderRecordings,
  readLocalProviderRelease,
} from "../../api/generated/client";
import type {
  LocalProviderItem,
  OperationResponse,
} from "../../api/generated/client.schemas";
import type { IncomingCreationSelection } from "../../ui/features/incoming/IncomingCreationOutlet";
import type { ReleaseCheckHit } from "../../ui/features/local-release/LocalReleaseEditor";
import type {
  LocalReleaseArtist,
  LocalReleaseRecording,
} from "../../ui/features/local-release/localReleaseFormModel";
import type { ManualSearchViewItem } from "../../ui/features/matching/manualSearchContract";
import {
  applicableCatalogs,
  catalogName,
  type EditionQuery,
  isEditionLink,
  localSearch,
  musicBrainzSearch,
} from "../editionSearch";

const limit = 25;

const requestOptions = (signal?: AbortSignal) =>
  ({ cache: "no-store", signal }) satisfies RequestInit;

export function formProviderRecord(
  item: LocalProviderItem,
): LocalReleaseArtist & LocalReleaseRecording {
  return {
    id: item.id,
    key: item.provider_key,
    provider:
      item.provider_code === "local"
        ? "Local"
        : item.provider_code === "musicbrainz"
          ? "MusicBrainz"
          : item.provider_code,
    name: item.name,
    title: item.title,
    duration_ms: item.duration_ms,
    artistCredit: item.artist_credit,
    credits: item.credits?.map((credit) => ({
      artistId: credit.artist_id,
      creditName: credit.credit_name || credit.artist_name,
      joinPhrase: credit.join_phrase,
    })),
  };
}

export async function findLocalReleaseArtists(
  query: string,
  signal?: AbortSignal,
): Promise<LocalReleaseArtist[]> {
  const result = await listLocalProviderArtists(
    { provider: "all", q: query, limit },
    requestOptions(signal),
  );
  if (result.status !== 200) throw new Error("artist lookup failed");
  return (result.data.items ?? []).map(formProviderRecord);
}

function awaitSearch(id: string, signal?: AbortSignal) {
  signal?.throwIfAborted();
  if (!id) throw new Error("missing search operation");
  return new Promise<void>((resolve, reject) => {
    const initial = new AbortController();
    let stop: (() => void) | undefined;
    let done = false;
    const timeout = window.setTimeout(
      () => finish(new Error("search timed out")),
      90_000,
    );
    function finish(error?: Error) {
      if (done) return;
      done = true;
      window.clearTimeout(timeout);
      signal?.removeEventListener("abort", cancel);
      initial.abort();
      stop?.();
      if (error) reject(error);
      else resolve();
    }
    function cancel() {
      finish(new DOMException("Search abandoned", "AbortError"));
    }
    function observe(snapshot: OperationResponse) {
      if (snapshot.id !== id || done) return;
      if (snapshot.state === "succeeded") finish();
      else if (snapshot.state !== "queued" && snapshot.state !== "running")
        finish(new Error("search operation failed"));
    }
    signal?.addEventListener("abort", cancel, { once: true });
    try {
      // EventSource reconnects by itself; on open the shared transport reads
      // the operation again. A transient disconnect is not a search failure.
      stop = subscribeToOperation(id, observe, () => {}, finish);
    } catch (error) {
      finish(
        error instanceof Error ? error : new Error("search stream unavailable"),
      );
      return;
    }
    void getOperation(id, requestOptions(initial.signal))
      .then((response) => {
        if (response.status === 200) observe(response.data);
        else finish(new Error("search operation unavailable"));
      })
      .catch((error: unknown) => {
        finish(
          error instanceof Error
            ? error
            : new Error("search operation unavailable"),
        );
      });
  });
}

type CheckedEdition = ReleaseCheckHit & {
  selection: IncomingCreationSelection;
};

async function readEditionTracks(id: string, signal: AbortSignal) {
  signal.throwIfAborted();
  const result = await readLocalProviderRelease(id, requestOptions(signal));
  signal.throwIfAborted();
  if (
    result.status !== 200 ||
    result.data.id !== id ||
    result.data.provider_code !== localSearch.code ||
    result.data.kind !== "release" ||
    !result.data.tracks?.length
  )
    throw new Error("Local tracklist unavailable");
  return result.data.tracks.map((track) => ({
    id: track.id,
    number: track.displayed_number.trim() || String(track.position + 1),
    title: track.title_override || track.recording_title,
    durationMs:
      track.duration_override_ms ?? track.recording_duration_ms ?? undefined,
  }));
}

function checkedEdition(
  item: ManualSearchViewItem,
  kind: IncomingCreationSelection["kind"],
): CheckedEdition {
  return {
    id: JSON.stringify([item.provider, item.id]),
    selection: { kind, id: item.id },
    title: item.title,
    artist: item.artistCredit ?? "",
    provider: catalogName(item.provider),
    year: item.date,
    country: item.country,
    disambiguation: item.disambiguation,
    href: item.href,
    trackCount: item.trackCount,
    mediaCount: item.mediaCount || undefined,
    loadTracks:
      kind === "local"
        ? (signal) => readEditionTracks(item.id, signal)
        : undefined,
  };
}

export type EditionCheck = {
  key: string;
  hits: CheckedEdition[];
  failedCatalogs: string[];
  pages: Map<string, CheckedEdition[]>;
  next?: EditionQuery;
};

async function readMusicBrainzPage(
  request: EditionQuery,
  signal?: AbortSignal,
) {
  const id = await musicBrainzSearch.search(request, signal);
  await awaitSearch(id, signal);
  const page = await musicBrainzSearch.read(request, id, signal);
  const offset = request.offset + page.items.length;
  return {
    items: page.items.map((item) => checkedEdition(item, "prepare")),
    next: offset < page.count ? { ...request, offset } : undefined,
  };
}

export async function loadMoreEditions(
  check: EditionCheck,
  signal: AbortSignal,
) {
  if (!check.next) return check;
  const { items, next } = await readMusicBrainzPage(check.next, signal);
  signal.throwIfAborted();
  const pages = new Map(check.pages);
  const previous = pages.get(musicBrainzSearch.code) ?? [];
  const ids = new Set(previous.map((item) => item.id));
  if (items.some((item) => ids.has(item.id)))
    throw new Error("Repeated edition across search pages");
  pages.set(musicBrainzSearch.code, [...previous, ...items]);
  return { ...check, pages, hits: [...pages.values()].flat(), next };
}

// Only a failed check of the same draft can reuse successful pages.
export async function checkLocalReleaseEditions(
  groupId: string,
  groupRevision: string,
  artist: string,
  title: string,
  policy: { catalogs: readonly string[]; key: string },
  signal?: AbortSignal,
  previous?: EditionCheck,
): Promise<EditionCheck> {
  const catalogs = applicableCatalogs(policy.catalogs, title);
  if (!catalogs.length) throw new Error("No applicable catalog");
  const key = JSON.stringify([
    groupId,
    groupRevision,
    artist,
    title,
    policy.key,
  ]);
  const query = isEditionLink(title) ? title : `${artist} ${title}`.trim();
  const reusable =
    previous?.key === key && previous.failedCatalogs.length
      ? previous.pages
      : undefined;
  const request = { groupId, revision: groupRevision, query, offset: 0, limit };
  let next = reusable ? previous?.next : undefined;
  const results = await Promise.allSettled(
    catalogs.map(async (catalog) => {
      const saved = reusable?.get(catalog.code);
      if (saved) return saved;
      if (catalog === musicBrainzSearch) {
        const page = await readMusicBrainzPage(request, signal);
        next = page.next;
        return page.items;
      }
      const hits = new Map<string, CheckedEdition>();
      let total: number | undefined;
      do {
        signal?.throwIfAborted();
        const page = await localSearch.search(
          { ...request, offset: hits.size },
          signal,
        );
        total ??= page.count;
        if (page.count !== total) throw new Error("Edition count changed");
        for (const item of page.items) {
          if (hits.has(item.id))
            throw new Error("Repeated edition across search pages");
          hits.set(item.id, checkedEdition(item, "local"));
        }
      } while (hits.size < total);
      return [...hits.values()];
    }),
  );
  signal?.throwIfAborted();
  const pages = new Map<string, CheckedEdition[]>();
  const failedCatalogs: string[] = [];
  results.forEach((result, index) => {
    const catalog = catalogs[index];
    if (result.status === "fulfilled") pages.set(catalog.code, result.value);
    else failedCatalogs.push(catalog.name);
  });
  return { key, pages, failedCatalogs, hits: [...pages.values()].flat(), next };
}

export async function findSavedLocalReleaseRecordings(
  query: string,
  signal?: AbortSignal,
): Promise<LocalReleaseRecording[]> {
  const result = await listLocalProviderRecordings(
    { provider: "all", q: query, limit },
    requestOptions(signal),
  );
  if (result.status !== 200) throw new Error("saved recordings unavailable");
  return (result.data.items ?? []).map(formProviderRecord);
}
