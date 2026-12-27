import { useState } from "react";
import type { EditionInfo } from "../../../ui/components/EditionCard";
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
import { releaseMusicBrainzHref } from "../library/musicBrainzLinks";
import { orbitEdition } from "../matching/matchingEditionSearch";
import {
  matchingArtistCredit,
  matchingEditionDetails,
} from "../matching/matchingSearch";
import type { DemoSettings } from "./useSettingsScreenDemoProvider";

const defaults = {
  catalogs: ["MusicBrainz", "Local", "Orbit"],
  lyrics: ["LRCLIB", "Verse"],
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
  return (
    choices[release.id] ?? {
      source: release.provider || "MusicBrainz",
      fixed: false,
      pins: {},
    }
  );
}
function linked(release: OriginalRelease) {
  // The published editions have saved links in all three catalogues.
  return ["north", "signals", "rooms", "hours"].includes(release.id)
    ? defaults.catalogs
    : [release.provider || "MusicBrainz"];
}
const northSource = originalProviders.find((item) => item.id === "p-north");
const orbitNorth = northSource && orbitEdition(northSource);
function linkedEdition(release: OriginalRelease, provider: string) {
  return release.id === "north" && provider === "Orbit" && orbitNorth
    ? orbitNorth
    : release;
}

function covers(release: OriginalRelease, catalog: string, trackId: string) {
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
) {
  function edition(release: OriginalRelease, provider: string): EditionInfo {
    const source = linkedEdition(release, provider);
    const details = matchingEditionDetails(source);
    return {
      title: source.title,
      provider,
      year: details.date,
      country: details.country,
      catalog: details.labels[0]?.catalogNumber,
      artist: matchingArtistCredit(source, artists),
      disambiguation: details.disambiguation,
      trackCount: source.tracks.filter((t) => covers(release, provider, t.id))
        .length,
      mediaCount: details.mediaCount || undefined,
      href:
        provider === "MusicBrainz"
          ? releaseMusicBrainzHref(musicBrainzBaseURL, release)
          : undefined,
    };
  }

  const [choices, setChoices] = useState<Selections>({});
  const [preview, setPreview] = useState<Plan>();
  const [applied, setApplied] = useState<number>();
  const order = JSON.stringify([revision, catalogs]);
  const stale =
    !!preview &&
    (preview.releases !== releases ||
      preview.before !== choices ||
      preview.order !== order);
  function pinLocal(id: string) {
    setChoices((previous) => ({
      ...previous,
      [id]: { source: "Local", fixed: true, pins: {} },
    }));
  }
  function forRelease(release: OriginalRelease): MetadataSourceData {
    const current = selection(release, choices);
    const names = release.providerId || release.provider ? linked(release) : [];
    const automatic = catalogs.find((name) => names.includes(name));
    const admitted = release.tracks.some((track) => track.published);
    const albumId = current.fixed || admitted ? current.source : automatic;
    const editions = names.map((id) => {
      const source = linkedEdition(release, id);
      const positions = new Set(
        release.tracks
          .filter(
            (track) =>
              covers(release, id, track.id) &&
              (source === release ||
                source.tracks.some(
                  (item) => item.id === track.providerTrackId,
                )),
          )
          .map((track) => track.id),
      );
      return {
        id,
        edition: { ...edition(release, id), id },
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
        current: selected?.edition,
        disabled: !selected && names.length > 0 && !automatic,
        pinned,
        choices: options,
        choose(id: string, onSaved?: () => void) {
          if (
            id &&
            !options.some((item) => item.id === id && !item.unavailable)
          )
            return;
          const next = { ...current, pins: { ...current.pins } };
          if (trackId) {
            if (id) next.pins[trackId] = id;
            else delete next.pins[trackId];
          } else {
            next.fixed = !!id;
            next.source = id || automatic || current.source;
          }
          setChoices({ ...choices, [release.id]: next });
          setApplied(undefined);
          onSaved?.();
        },
      };
    }
    return {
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
          const row = decide(release, current, catalogs);
          if (row.reason === "change")
            next[release.id] = { ...current, source: row.next };
          const { best, reason, id, pinned } = row;
          const published = release.tracks.filter((t) => t.published);
          return {
            id,
            reason,
            pinned,
            current: edition(release, current.source),
            proposed:
              best && (reason === "change" || reason === "partial")
                ? edition(release, best)
                : undefined,
            coverage:
              best && (reason === "change" || reason === "partial")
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
      if (!preview || stale) return;
      setChoices(preview.next);
      setApplied(preview.rows.filter((r) => r.reason === "change").length);
      setPreview(undefined);
    },
  };
  return { library, forRelease, pinLocal };
}
