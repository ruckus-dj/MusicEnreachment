import { useEffect, useMemo, useRef, useState } from "react";
import type { EditionInfo } from "../../../ui/components/EditionCard";
import { createUUID } from "../../../ui/createUUID";
import type { AlbumReviewModel } from "../../../ui/features/library/AlbumReviewView";
import type { MetadataSourceData } from "../../../ui/features/library/MetadataSource";
import type {
  LyricsMode,
  PriorityRow,
  ProviderCategory,
  ProviderOrderModel,
} from "../../../ui/features/settings/ProviderOrder";
import {
  type CatalogArtist,
  type OriginalRelease,
  originalArtists,
  originalProviders,
  trackNumberLabel,
} from "../library/catalogData";
import { planToken, useCommandReceipts } from "../library/commandReceipts";
import { releaseMusicBrainzHref } from "../library/musicBrainzLinks";
import { identityId } from "../library/recordingIdentity";
import {
  canProjectTransition,
  editionKey,
  freezeMap,
  type LocalItems,
  type SourceMap,
  sourceReference,
  targetId,
} from "../library/sourceMaps";
import { orbitEdition } from "../matching/matchingEditionSearch";
import {
  matchingArtistCredit,
  matchingEditionDetails,
} from "../matching/matchingSearch";
import {
  defaultLyricsProviders,
  type LyricsResult,
  prepareLyricsResult,
  sourceImpact,
} from "./sourcePreview";
import type { DemoSettings } from "./useSettingsScreenDemoProvider";

const defaults = {
  catalogs: ["MusicBrainz", "Local", "Orbit"],
  lyrics: defaultLyricsProviders,
  covers: ["Cover Art Archive", "Sleeve"],
  portraits: ["Stage", "Portrait"],
};
export type ProviderPreferences = {
  order?: Partial<Record<ProviderCategory, string[]>>;
  disabled?: string[];
  catalogRevision?: number;
  mode?: LyricsMode;
};
function enabled(settings: DemoSettings, name: string) {
  return name === "LRCLIB"
    ? settings.lrclibEnabled !== false
    : !settings.preferences?.disabled?.includes(name);
}

export function enabledCatalogs(settings: DemoSettings) {
  return (settings.preferences?.order?.catalogs ?? defaults.catalogs).filter(
    (name) => enabled(settings, name),
  );
}

export function enabledLyricsProviders(settings: DemoSettings) {
  return (settings.preferences?.order?.lyrics ?? defaults.lyrics).filter(
    (name) => enabled(settings, name),
  );
}

export function savedThreshold(settings: DemoSettings) {
  return Number((settings.matchingPairThreshold ?? "0.70").replace(",", "."));
}

function matchingExample(settings: DemoSettings) {
  const threshold = savedThreshold(settings);
  const candidates = enabledCatalogs(settings).map((name) => {
    const album =
      name === "MusicBrainz" ? 0.82 : name === "Local" ? 0.91 : 0.65;
    const scores =
      name === "MusicBrainz"
        ? [0.97, 0.94, 0.91, 0.9, 0.86, 0.81, 0.75, 0.7, 0.6, 0.43]
        : Array<number>(10).fill(0.94);
    return {
      name,
      album,
      accepted:
        album < threshold
          ? 0
          : scores.filter((value) => value >= threshold).length,
    };
  });
  return {
    threshold,
    candidates,
    selected: candidates.find((item) => item.accepted > 0),
    total: 10,
  };
}

export function providerOrder(
  settings: DemoSettings,
  update: (value: Partial<DemoSettings>) => void,
  library: ProviderOrderModel["library"],
): ProviderOrderModel {
  const preferences = settings.preferences ?? {};
  const save = (change: ProviderPreferences) =>
    update({ preferences: { ...preferences, ...change } });
  return {
    library,
    example: matchingExample(settings),
    lyricsMode: preferences.mode ?? "any",
    setLyricsMode: (mode) => save({ mode }),
    groups: (Object.keys(defaults) as ProviderCategory[]).map((category) => {
      const order = preferences.order?.[category] ?? defaults[category];
      const catalogRevision =
        (preferences.catalogRevision ?? 0) + (category === "catalogs" ? 1 : 0);
      return {
        category,
        providers: order.map((name, index) => ({
          name,
          enabled: enabled(settings, name),
          toggle(value) {
            if (name === "LRCLIB") return update({ lrclibEnabled: value });
            const disabled = new Set(preferences.disabled);
            if (value) disabled.delete(name);
            else disabled.add(name);
            save({ catalogRevision, disabled: [...disabled] });
          },
          move(target) {
            const next = [...order];

            if (!next[target] || index === target) return;
            next.splice(index, 1);
            next.splice(target, 0, name);
            save({
              catalogRevision,
              order: { ...preferences.order, [category]: next },
            });
          },
        })),
      };
    }),
  };
}

type Selection = {
  source: string;
  albumMap: SourceMap;
  trackMaps: Record<string, SourceMap>;
  pendingMaps?: Record<string, SourceMap>;
  epoch: number;
  // Priority application accepts the edition without writing CURRENT.
  pendingSource?: Record<string, string>;
  fixed: boolean;
  pins: Record<string, string>;
};
type Selections = Record<string, Selection>;
type Plan = {
  rows: PriorityRow[];
  next: Selections;
  releases: OriginalRelease[];
  before: Selections;
  order: string;
};

function selection(release: OriginalRelease, choices: Selections): Selection {
  const source =
    release.acceptedAlbumMap?.provider ?? release.provider ?? "MusicBrainz";
  return (
    choices[release.id] ?? {
      source,
      albumMap: release.acceptedAlbumMap ?? activeMap(release, source),
      trackMaps: {},
      epoch: 1,
      fixed: false,
      pins: {},
    }
  );
}
function activeMap(release: OriginalRelease, provider: string) {
  const match = release.catalogueMatches?.[provider];
  if (!linked(release).includes(provider)) {
    return freezeMap(
      provider,
      "",
      Object.fromEntries(release.tracks.map((t) => [t.id, null])),
    );
  }
  const details = matchingEditionDetails(linkedEdition(release, provider));
  const edition = match?.edition ?? editionKey(release, provider, "A");
  const pairs = Object.fromEntries(
    release.tracks.map((track) => [
      track.id,
      match
        ? (match.positions[track.id] ?? null)
        : provider === (release.provider ?? "MusicBrainz")
          ? provider === "Local"
            ? (track.localProviderTrackId ?? null)
            : (track.providerTrackId ?? null)
          : covers(release, provider, track.id)
            ? targetId(release, provider, edition, track)
            : null,
    ]),
  );
  const first = edition === editionKey(release, provider, "A");
  return freezeMap(
    provider,
    edition,
    pairs,
    first && release.id === "north" && provider === "Local"
      ? "2022"
      : match && !first
        ? release.year
        : details.date,
    match
      ? [release.catalog, first ? "A" : edition.split("/").at(-1)]
          .filter(Boolean)
          .join(" · ")
      : details.labels[0]?.catalogNumber,
  );
}
function linked(release: OriginalRelease) {
  // The published editions have saved links in all three catalogues.
  const initial = ["north", "signals", "rooms", "hours"].includes(release.id)
    ? defaults.catalogs
    : release.provider || release.providerId
      ? [release.provider || "MusicBrainz"]
      : [];
  return [
    ...new Set([...initial, ...Object.keys(release.catalogueMatches ?? {})]),
  ];
}
const northSource = originalProviders.find((item) => item.id === "p-north");
const orbitNorth = northSource && orbitEdition(northSource);
function linkedEdition(release: OriginalRelease, provider: string) {
  if (release.catalogueMatches?.[provider]) return release;
  return release.id === "north" && provider === "Orbit" && orbitNorth
    ? orbitNorth
    : release;
}

function covers(release: OriginalRelease, catalog: string, trackId: string) {
  const match = release.catalogueMatches?.[catalog];
  if (match) return !!match.positions[trackId];
  if (catalog === (release.provider ?? "MusicBrainz")) {
    const item = release.tracks.find((track) => track.id === trackId);
    return !!(catalog === "Local"
      ? item?.localProviderTrackId
      : item?.providerTrackId);
  }
  const source = linkedEdition(release, catalog);
  if (source !== release) {
    const track = release.tracks.find((item) => item.id === trackId);
    return source.tracks.some((item) => item.id === track?.providerTrackId);
  }
  return !(
    release.id === "signals" &&
    catalog !== "MusicBrainz" &&
    trackId === release.tracks.find((track) => track.published)?.id
  );
}
function decide(
  release: OriginalRelease,
  value: Selection,
  catalogs: string[],
) {
  const best = catalogs.find((c) => linked(release).includes(c));
  const candidate = best && activeMap(release, best);
  const reason: PriorityRow["reason"] = value.fixed
    ? "fixed"
    : !best
      ? "unavailable"
      : best === value.source
        ? "same"
        : release.tracks.some(
              (t) => t.published && !covers(release, best, t.id),
            )
          ? "partial"
          : candidate &&
              release.tracks.some(
                (track) =>
                  !value.pins[track.id] &&
                  candidate.positions[track.id] &&
                  !canProjectTransition(
                    release,
                    track,
                    value.pendingMaps?.[track.id] ?? value.albumMap,
                    candidate,
                  ),
              )
            ? "pairProjection"
            : "change";
  return {
    id: release.id,
    best,
    next: reason === "change" && best ? best : value.source,
    reason,
    pinned: Object.keys(value.pins).length,
  };
}

export function useDemoPriorities(
  releases: OriginalRelease[],
  catalogs: string[],
  revision = 0,
  artists: CatalogArtist[] = originalArtists,
  musicBrainzBaseURL?: string,
  publish?: (release: OriginalRelease) => boolean,
  unsupported = false,
  isCurrent = () => true,
  lyricsMode: LyricsMode = "any",
  lyricsProviders: readonly string[] = defaults.lyrics,
  settingsRevision?: object,
  localItems?: LocalItems,
) {
  function edition(release: OriginalRelease, provider: string): EditionInfo {
    const source = linkedEdition(release, provider);
    const details = matchingEditionDetails(source);
    const match = release.catalogueMatches?.[provider];
    return {
      title: source.title,
      provider,
      year: match
        ? release.year
        : release.id === "north" && provider === "Local"
          ? "2022"
          : details.date,
      country: details.country,
      catalog: match
        ? [release.catalog, match.edition.split("/").at(-1)]
            .filter(Boolean)
            .join(" · ")
        : details.labels[0]?.catalogNumber,
      artist: matchingArtistCredit(source, artists),
      disambiguation: details.disambiguation,
      trackCount: release.tracks.filter((t) => covers(release, provider, t.id))
        .length,
      mediaCount: details.mediaCount || undefined,
      href:
        provider === "MusicBrainz" && !match
          ? releaseMusicBrainzHref(musicBrainzBaseURL, release)
          : undefined,
    };
  }

  const [choices, setChoices] = useState<Selections>(() =>
    Object.fromEntries(
      releases.map((release) => [release.id, selection(release, {})]),
    ),
  );
  const lyricsResults = useRef(new Map<string, LyricsResult>());
  const order = JSON.stringify([
    revision,
    catalogs,
    unsupported,
    lyricsMode,
    lyricsProviders,
  ]);
  // Returning to the same inputs can reuse lyrics, but never a previous approval.
  const projection = useMemo(
    () => ({ releases, artists, order, settingsRevision, localItems }),
    [releases, artists, order, settingsRevision, localItems],
  );
  const version = useMemo(
    () => ({ projection, choices }),
    [projection, choices],
  );
  const activeVersion = useRef(version);
  activeVersion.current = version;
  const [intent, storeIntent] = useState<{
    token: string;
    release: OriginalRelease;
    version: typeof version;
    trackId?: string;
    id: string;
    next: Selection;
    target: EditionInfo;
    impact: ReturnType<typeof sourceImpact>;
    calculate: () => ReturnType<typeof sourceImpact>;
    preparing?: boolean;
    installation?: boolean;
    accepted?: boolean;
    onSaved?: () => void;
  }>();
  // A stale dialog still owns its close/cancel actions until another draft replaces it.
  const owner = useRef(intent);
  function setIntent(next: typeof intent) {
    owner.current = next;
    storeIntent(next);
  }
  const receipts = useCommandReceipts("metadata_source");
  // Northbound models a matching_review raised when the source is saved.
  // The queued output belongs to this exact selection, never to a later pin.
  const [queued, setQueued] = useState<{
    release: OriginalRelease;
    selection: Selection;
    result: OriginalRelease;
    positions: AlbumReviewModel["positions"];
    projection: typeof projection;
    expires: number;
    from: string;
    fromMap: SourceMap;
    resolved?: boolean;
  }>();
  const [installation, setInstallation] = useState<{
    album: string;
    from: string;
    fromMap: SourceMap;
    positions: AlbumReviewModel["positions"];
  }>();
  // Old preview and worker callbacks must consult the live hold, too.
  const hold = useRef<
    | {
        album: string;
        positions: AlbumReviewModel["positions"];
      }
    | undefined
  >(undefined);
  hold.current = queued
    ? { album: queued.release.id, positions: queued.positions }
    : installation;
  function publicationHeld(album: string, position: string) {
    const active = hold.current;
    return (
      active?.album === album &&
      active.positions.some(({ id }) => id === position)
    );
  }
  // Both the immediate response and a recovered receipt trigger a detail read.
  const [snapshot, setSnapshot] = useState<{
    results: typeof receipts.results;
    matchingReview?: string;
  }>({ results: {} });
  useEffect(() => {
    setSnapshot({
      results: receipts.results,
      matchingReview: queued?.release.id,
    });
  }, [receipts.results, queued]);
  const receipt = queued && receipts(queued.release.id).receipt;
  const [attempt, setAttempt] = useState(0);
  const [detail, setDetail] = useState<{
    version: typeof version;
    request: NonNullable<typeof queued>;
    attempt: number;
    token: number;
    failed: boolean;
  }>();
  const sequence = useRef(0);
  const fresh =
    detail &&
    detail.version === version &&
    detail.request === queued &&
    detail.attempt === attempt &&
    receipt?.status === "saved"
      ? detail
      : undefined;
  const token = useRef(fresh);
  token.current = fresh;
  useEffect(() => {
    if (!queued || receipt?.status !== "saved") return;
    const timer = setTimeout(() => {
      if (queued.resolved) {
        setDetail(undefined);
        setQueued(undefined);
        return;
      }
      setDetail({
        version,
        request: queued,
        attempt,
        token: ++sequence.current,
        failed: attempt === 0,
      });
    }, 250);
    return () => clearTimeout(timer);
  }, [queued, receipt, version, attempt]);

  function reread() {
    if (!fresh || token.current !== fresh) return;
    token.current = undefined;
    setAttempt((value) => value + 1);
  }

  function albumReview(release: OriginalRelease): AlbumReviewModel | undefined {
    if (
      !fresh ||
      fresh.failed ||
      !queued ||
      queued.resolved ||
      queued.release.id !== release.id ||
      !releases.includes(release)
    )
      return;
    return {
      revision: JSON.stringify([release.id, fresh.token]),
      reason: "assignment_unconfirmed",
      positions: queued.positions.map((position) => {
        const track = release.tracks.find((item) => item.id === position.id);
        return track
          ? {
              id: track.id,
              label: trackNumberLabel(release, track) + " · " + track.title,
            }
          : position;
      }),
      editions: [],
      loadFailed: false,
      async onConfirm(editionId) {
        if (
          editionId !== undefined ||
          token.current !== fresh ||
          !isCurrent() ||
          activeChoices.current[release.id] !== queued.selection ||
          !queued.positions.every(({ id }) =>
            release.tracks.some((track) => track.id === id && track.published),
          )
        )
          return "conflict";
        token.current = undefined;
        // A fresh matching token cannot renew consent to an obsolete file diff.
        if (projection !== queued.projection || Date.now() >= queued.expires) {
          setInstallation({
            album: release.id,
            from: queued.from,
            fromMap: queued.fromMap,
            positions: queued.positions,
          });
        } else if (publish && !publish(queued.result)) {
          setAttempt((value) => value + 1);
          return "conflict";
        }
        setQueued({ ...queued, resolved: true });
        return "confirmed";
      },
      async onRefresh() {
        // A successful confirmation already invalidated the previous token.
        reread();
      },
    };
  }
  const [hidden, setHidden] = useState(false);
  const activeChoices = useRef(choices);
  activeChoices.current = choices;
  const live = useRef(intent);
  const [preview, setPreview] = useState<Plan>();
  const [applied, setApplied] = useState<number>();
  const pending = intent?.version === version ? intent : undefined;
  const active = hidden ? undefined : pending;
  live.current = active;
  const stillCurrent = useRef(isCurrent);
  stillCurrent.current = isCurrent;
  useEffect(() => {
    if (!active) return;
    const remaining = active.impact.expires - Date.now();
    if (!active.preparing && !Number.isFinite(remaining)) return;
    const timer = setTimeout(
      () => {
        if (live.current !== active || !stillCurrent.current()) return;
        const now = Date.now();
        if (active.preparing && now < active.impact.expires) {
          for (const request of active.impact.requests) {
            lyricsResults.current.set(
              request.position,
              prepareLyricsResult(request, now),
            );
          }
        }
        live.current = undefined;
        setIntent({
          ...active,
          token: planToken(),
          preparing: false,
          accepted: false,
          impact: active.calculate(),
        });
      },
      Math.max(0, active.preparing ? Math.min(350, remaining) : remaining),
    );
    return () => clearTimeout(timer);
  }, [active]);
  const stale =
    !!preview &&
    (preview.releases !== releases ||
      preview.before !== choices ||
      preview.order !== order);
  function pinLocal(id: string, library = releases) {
    if (queued?.release.id === id || installation?.album === id) return;
    const release = library.find((r) => r.id === id);
    if (!release) return;
    live.current = undefined;
    activeChoices.current = {
      ...activeChoices.current,
      [id]: {
        ...selection(release, {}),
        source: "Local",
        fixed: true,
        albumMap: activeMap(release, "Local"),
        pins: {},
      },
    };
    setChoices(activeChoices.current);
  }
  function forRelease(release: OriginalRelease): MetadataSourceData {
    const current = selection(release, choices);
    const command = receipts(release.id);
    const held = queued?.release.id === release.id;
    const reading =
      snapshot.results[release.id] !== command.receipt ||
      (snapshot.matchingReview === release.id) !== held;
    const outstanding = installation?.album === release.id;
    const missingCurrent =
      outstanding &&
      installation.positions.some(
        ({ id }) =>
          !release.tracks.some((track) => track.id === id && track.published),
      );
    const unresolved = command.receipt?.status === "unknown" || held || reading;
    const review: MetadataSourceData["review"] =
      command.receipt?.status !== "saved"
        ? undefined
        : reading
          ? { status: "loading" }
          : !held
            ? { status: "clear" }
            : !fresh
              ? { status: "loading" }
              : fresh.failed
                ? { status: "error", retry: reread }
                : { status: "waiting" };
    const names = linked(release);
    const automatic = catalogs.find((name) => names.includes(name));
    const admitted = release.tracks.some((track) => track.published);
    const albumId = current.fixed || admitted ? current.source : automatic;
    const editions = names.map((id) => {
      const map = activeMap(release, id);
      const positions = new Set(
        Object.keys(map.positions).filter((key) => map.positions[key]),
      );
      return {
        id,
        map,
        edition: {
          ...edition(release, id),
          id,
          year: map.year,
          catalog: map.catalog,
        },
        saved: !catalogs.includes(id),
        positions,
      };
    });
    function control(track?: OriginalRelease["tracks"][number]) {
      const trackId = track?.id;
      const pinned = trackId
        ? current.pins[trackId]
        : current.fixed
          ? current.source
          : undefined;
      const accepted =
        trackId && pinned ? current.trackMaps[trackId] : current.albumMap;
      const selected = editions.find(({ id }) => id === (pinned ?? albumId));
      const options = editions.map(({ positions, ...choice }) => {
        const unavailable = !!track && !positions.has(track.id);
        return {
          ...choice,
          covered: track ? Number(!unavailable) : positions.size,
          unavailable,
        };
      });
      return {
        coverageGap: !!trackId && !accepted?.positions[trackId],
        current:
          selected && accepted && selected.id === accepted.provider
            ? {
                ...selected.edition,
                year: accepted.year,
                catalog: accepted.catalog,
                trackCount: Object.values(accepted.positions).filter(Boolean)
                  .length,
              }
            : selected?.edition,
        disabled: !selected && names.length > 0 && !automatic,
        pinned,
        busy:
          unresolved ||
          missingCurrent ||
          (outstanding && trackId !== "north-t3"),
        choices: options,
        choose(id: string, onSaved?: () => void) {
          if (unresolved || missingCurrent || activeChoices.current !== choices)
            return;
          if (
            outstanding &&
            (hold.current !== installation ||
              activeVersion.current !== version ||
              !isCurrent())
          )
            return;
          if (outstanding && trackId !== "north-t3") return;
          const installing = outstanding && id === pinned;
          if (
            id &&
            !options.some((item) => item.id === id && !item.unavailable)
          )
            return;
          const next = {
            ...current,
            pins: { ...current.pins },
            trackMaps: { ...current.trackMaps },
            epoch: current.epoch + 1,
          };
          if (trackId) {
            next.pendingSource = { ...current.pendingSource };
            next.pendingMaps = { ...current.pendingMaps };
            delete next.pendingMaps[trackId];
            delete next.pendingSource[trackId];
            if (id) next.pins[trackId] = id;
            else delete next.pins[trackId];
          } else {
            next.fixed = !!id;
            next.source = id || automatic || current.source;
            delete next.pendingSource;
            delete next.pendingMaps;
          }
          const option = editions.find(
            (item) =>
              item.id ===
              (trackId ? (next.pins[trackId] ?? albumId) : next.source),
          );
          if (!option) return;
          const map = installing
            ? accepted
            : !id && option.id === current.albumMap.provider
              ? current.albumMap
              : Object.freeze({ ...option.map, epoch: next.epoch });
          if (!map) return;
          if (trackId) {
            if (id) next.trackMaps[trackId] = map;
            else delete next.trackMaps[trackId];
          } else next.albumMap = map;
          const target = {
            ...option,
            map,
            edition: {
              ...option.edition,
              year: map.year,
              catalog: map.catalog,
            },
            positions: new Set(
              Object.keys(map.positions).filter((key) => map.positions[key]),
            ),
          };
          const calculate = () =>
            sourceImpact(
              releases,
              release,
              outstanding
                ? {
                    ...current,
                    pins: { ...current.pins, "north-t3": installation.from },
                    trackMaps: {
                      ...current.trackMaps,
                      "north-t3": installation.fromMap,
                    },
                  }
                : current,
              next,
              [target],
              trackId,
              unsupported,
              artists,
              {
                mode: lyricsMode,
                providers: lyricsProviders,
                results: lyricsResults.current,
                now: Date.now(),
              },
              localItems,
            );
          live.current = undefined;
          setHidden(false);
          setIntent({
            token: planToken(),
            release,
            version,
            trackId,
            installation: installing,
            id,
            next,
            onSaved,
            target: target.edition,
            calculate,
            impact: calculate(),
          });
        },
      };
    }
    const draft =
      !missingCurrent && intent?.release.id === release.id ? intent : undefined;
    const scope = release.tracks.find((track) => track.id === draft?.trackId);
    const reviewTrigger =
      !draft?.installation &&
      release.id === "north" &&
      draft?.trackId === "north-t3" &&
      draft.id === "Local"
        ? draft.impact.rows.find((row) => row.tags.length || row.path)
        : undefined;
    const changedTarget =
      draft &&
      ((!!draft.trackId && !scope) ||
        !editions.some(
          (item) =>
            item.id === draft.target.provider &&
            (draft.installation ||
            (!draft.id && item.id === current.albumMap.provider)
              ? (draft.installation && draft.trackId
                  ? current.trackMaps[draft.trackId]
                  : current.albumMap
                )?.revision ===
                (draft.trackId
                  ? (draft.next.trackMaps[draft.trackId] ?? draft.next.albumMap)
                  : draft.next.albumMap
                ).revision
              : item.map.revision ===
                (draft.trackId
                  ? draft.next.trackMaps[draft.trackId]
                  : draft.next.albumMap
                ).revision),
        ) ||
        (!draft.id &&
          draft.target.provider !==
            (draft.trackId ? albumId : (automatic ?? current.source))) ||
        draft.release.tracks.some(
          (t) => !release.tracks.some((item) => item.id === t.id),
        ));
    return {
      receipt: command.receipt,
      review,
      installation:
        outstanding && !unresolved
          ? missingCurrent
            ? {
                dismiss() {
                  if (
                    hold.current !== installation ||
                    activeVersion.current !== version ||
                    !isCurrent()
                  )
                    return;
                  if (intent?.release.id === release.id) {
                    live.current = undefined;
                    setIntent(undefined);
                    setHidden(false);
                  }
                  hold.current = undefined;
                  setInstallation(undefined);
                },
              }
            : {
                preview: () => {
                  const track = release.tracks.find((t) => t.id === "north-t3");
                  if (track) control(track).choose("Local");
                },
              }
          : undefined,
      resume:
        hidden && draft
          ? () => {
              if (owner.current !== draft || activeVersion.current !== version)
                return;
              if (pending === draft && Date.now() >= draft.impact.expires) {
                setIntent({
                  ...draft,
                  token: planToken(),
                  impact: draft.calculate(),
                  accepted: false,
                });
              } else setIntent({ ...draft });
              setHidden(false);
            }
          : undefined,
      preview:
        !hidden && draft
          ? {
              installation: draft.installation,
              token: draft.token,
              active_review: !!reviewTrigger,
              hidden_album_changes: draft.impact.hidden_album_changes,
              prepareLyrics:
                active === draft &&
                draft.release === release &&
                !draft.preparing &&
                draft.impact.requests.length &&
                !changedTarget
                  ? () => {
                      if (live.current !== draft || !isCurrent()) return;
                      live.current = undefined;
                      setIntent({ ...draft, preparing: true, accepted: false });
                    }
                  : undefined,
              fullReplacement: draft.impact.replacement
                ? {
                    accepted: pending === draft && !!draft.accepted,
                    change(accepted) {
                      if (
                        live.current !== draft ||
                        draft.impact.blocked ||
                        draft.preparing ||
                        draft.impact.pendingLyrics ||
                        Date.now() >= draft.impact.expires
                      )
                        return;
                      live.current = undefined;
                      setIntent({ ...draft, accepted });
                    },
                  }
                : undefined,
              target: draft.target,
              blocked: draft.impact.blocked,
              scope: draft.release.tracks.find((t) => t.id === draft.trackId)
                ?.title,
              pin: !!draft.id,
              stale:
                pending !== draft ||
                draft.release !== release ||
                !!changedTarget,
              changedTarget,
              rows: draft.preparing
                ? draft.impact.rows.map((row) =>
                    row.lyrics?.effect === "pending" || row.lyrics?.retryable
                      ? {
                          ...row,
                          lyrics: {
                            state: "preparing" as const,
                            effect: "pending" as const,
                          },
                          tags: row.tags.filter((tag) => tag.name !== "LYRICS"),
                        }
                      : row,
                  )
                : draft.impact.rows,
              close() {
                if (owner.current !== draft) return;
                live.current = undefined;
                setIntent({ ...draft, accepted: false, preparing: false });
                setHidden(true);
              },
              cancel() {
                if (owner.current !== draft) return;
                live.current = undefined;
                setIntent(undefined);
              },
              refresh() {
                if (
                  owner.current === draft &&
                  activeVersion.current === version &&
                  !changedTarget
                )
                  control(scope).choose(draft.id, draft.onSaved);
              },
              confirm() {
                if (
                  live.current !== draft ||
                  draft.release !== release ||
                  changedTarget ||
                  draft.impact.blocked ||
                  draft.preparing ||
                  draft.impact.pendingLyrics ||
                  Date.now() >= draft.impact.expires ||
                  (draft.impact.replacement && !draft.accepted)
                )
                  return;
                const { updated, result } = draft.impact;
                const trigger = reviewTrigger;
                const changed = result.tracks.some(
                  (track, i) => track !== release.tracks[i],
                );
                if (draft.installation) {
                  if (!isCurrent() || (changed && publish && !publish(result)))
                    return;
                  live.current = undefined;
                  setInstallation(undefined);
                  setIntent(undefined);
                  return;
                }
                const accepted = command.confirm(
                  () =>
                    isCurrent() &&
                    (!changed || !!trigger || !publish || publish(result)),
                  [
                    scope?.title ?? release.title,
                    draft.target.provider,
                    draft.target.catalog,
                  ]
                    .filter(Boolean)
                    .join(" · "),
                  updated,
                  [],
                  {
                    path: { release_id: identityId("release", release.id) },
                    request_id: createUUID(),
                    token: draft.token,
                    scope: draft.trackId ? "position" : "album",
                    action: draft.id ? "pin" : "unpin",
                    position_id:
                      draft.trackId && identityId("position", draft.trackId),
                    provider_release_id: draft.id
                      ? identityId(
                          draft.id.toLowerCase() + "/edition",
                          (draft.trackId
                            ? draft.next.trackMaps[draft.trackId]
                            : draft.next.albumMap
                          ).edition,
                        )
                      : undefined,
                    allow_full_projection: !!draft.accepted,
                  },
                );
                live.current = undefined;
                if (!accepted) {
                  setIntent({ ...draft, accepted: false });
                  setHidden(true);
                  return;
                }
                setIntent(undefined);
                if (outstanding) setInstallation(undefined);
                if (trigger) {
                  setAttempt(0);
                  const positions = draft.impact.rows
                    .filter((row) => row.path || row.tags.length)
                    .map(({ id, label }) => ({ id, label }));
                  hold.current = { album: release.id, positions };
                  setQueued({
                    release,
                    selection: draft.next,
                    result,
                    positions,
                    projection,
                    expires: draft.impact.expires,
                    from: trigger.from,
                    fromMap:
                      current.trackMaps[trigger.id] ??
                      current.pendingMaps?.[trigger.id] ??
                      current.albumMap,
                  });
                }
                activeChoices.current = {
                  ...choices,
                  [release.id]: draft.next,
                };
                setChoices(activeChoices.current);
                setApplied(undefined);
                draft.onSaved?.();
              },
            }
          : undefined,
      album: control(),
      tracks: release.tracks.map((track) => ({
        ...control(track),
        id: track.id,
        title: track.title,
        position:
          track.medium && track.displayedNumber
            ? track.medium + "." + track.displayedNumber
            : trackNumberLabel(release, track),
      })),
    };
  }
  const library: ProviderOrderModel["library"] = {
    preview: preview && { rows: preview.rows, stale },
    applied,
    calculate() {
      const next = { ...choices };
      const rows = releases
        .filter((r) => r.tracks.some((t) => t.published))
        .map((release) => {
          const current = selection(release, choices);
          const row =
            queued?.release.id === release.id ||
            installation?.album === release.id
              ? {
                  ...decide(release, current, catalogs),
                  reason: "review" as const,
                }
              : decide(release, current, catalogs);
          if (row.reason === "change")
            next[release.id] = {
              ...current,
              albumMap: Object.freeze({
                ...activeMap(release, row.next),
                epoch: current.epoch + 1,
              }),
              epoch: current.epoch + 1,
              pendingMaps: Object.fromEntries(
                release.tracks
                  .filter((track) => !current.pins[track.id])
                  .map((track) => [
                    track.id,
                    current.pendingMaps?.[track.id] ?? current.albumMap,
                  ]),
              ),
              pendingSource: Object.fromEntries(
                release.tracks
                  .filter((track) => !current.pins[track.id])
                  .map((track) => [
                    track.id,
                    current.pendingSource?.[track.id] ?? current.source,
                  ]),
              ),
              source: row.next,
            };
          const { best, reason, id, pinned } = row;
          const published = release.tracks.filter((t) => t.published);
          return {
            id,
            reason,
            pinned,
            current: {
              ...edition(release, current.source),
              year: current.albumMap.year,
              catalog: current.albumMap.catalog,
            },
            proposed:
              best &&
              (reason === "change" ||
                reason === "partial" ||
                reason === "pairProjection")
                ? edition(release, best)
                : undefined,
            coverage:
              best &&
              (reason === "change" ||
                reason === "partial" ||
                reason === "pairProjection")
                ? {
                    covered: published.filter((t) =>
                      covers(release, best, t.id),
                    ).length,
                    total: published.length,
                  }
                : undefined,
          };
        });
      setApplied(undefined);
      setPreview({ rows, next, before: choices, releases, order });
    },
    cancel: () => setPreview(undefined),
    apply() {
      if (!preview || stale || activeChoices.current !== choices) return;
      activeChoices.current = preview.next;
      live.current = undefined;
      setChoices(preview.next);
      setApplied(preview.rows.filter((r) => r.reason === "change").length);
      setPreview(undefined);
    },
  };
  return {
    library,
    publicationSource(
      release: OriginalRelease,
      track: OriginalRelease["tracks"][number],
    ) {
      const value = selection(release, activeChoices.current);
      const map = value.trackMaps[track.id] ?? value.albumMap;
      return sourceReference(
        map,
        track,
        map.epoch ?? 1,
        activeVersion.current.projection.localItems,
      );
    },
    publicationHeld,
    albumReview,
    forRelease,
    pinLocal,
    protection: {
      version,
      artists,
      unsupported,
      localItems,
      current: () =>
        activeChoices.current === choices && activeVersion.current === version,
      maps(release: OriginalRelease, provider: string) {
        const value = selection(release, choices);
        return {
          active: activeMap(release, provider),
          album: value.albumMap,
          pins: value.trackMaps,
          pending: value.pendingMaps,
          heldPositions:
            hold.current?.album === release.id
              ? hold.current.positions.map((position) => position.id)
              : [],
          held:
            queued?.release.id === release.id ||
            installation?.album === release.id,
        };
      },
      uses(release: OriginalRelease, provider: string) {
        if (queued?.release.id === release.id) return true;
        if (
          installation?.album === release.id &&
          installation.from === provider
        )
          return true;
        const value = selection(release, choices);
        return (
          value.source === provider ||
          Object.values(value.pins).includes(provider) ||
          Object.values(value.pendingSource ?? {}).includes(provider)
        );
      },
    },
  };
}
