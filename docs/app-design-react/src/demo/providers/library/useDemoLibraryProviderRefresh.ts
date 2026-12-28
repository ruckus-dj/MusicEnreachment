import { useMemo, useRef, useState } from "react";
import { libraryReleaseMessage } from "../../../ui/features/library/libraryReleaseMessages";
import type { TrackProviderRefreshModel } from "../../../ui/features/library/TrackScreenView";
import type { Locale } from "../../../ui/i18n/types";
import type { OriginalRelease } from "./catalogData";
import { demoMusicBrainzEntityId } from "./musicBrainzLinks";
import type { SourceMap } from "./sourceMaps";

type RefreshResult =
  | { state: "succeeded" }
  | { state: "failed"; safeError?: string };

/** Supplied provider results by exact local edition. No entry means no capability. */
export type DemoLibraryProviderRefresh = Readonly<
  Record<string, (() => Promise<RefreshResult>) | undefined>
>;

const nativeEditions: Record<string, string> = {
  signals: "p-signals",
  "north-japan-local": "p-japan",
  rooms: "p-rooms",
};
const readFixture = async (): Promise<RefreshResult> => ({
  state: "succeeded",
});

export function ownsMusicBrainzEdition(
  album: OriginalRelease,
  active: SourceMap,
  edition: string,
) {
  // The initial Rooms link is retired. Only a new catalogue match restores it.
  return (
    active.provider === "MusicBrainz" &&
    active.edition === edition &&
    !!edition &&
    (edition !== "p-rooms" ||
      album.catalogueMatches?.MusicBrainz?.edition === edition)
  );
}

/** The host retains each admitted read across edition and position navigation. */
export function useDemoLibraryProviderRefresh(
  input: DemoLibraryProviderRefresh | undefined,
  locale: Locale,
  releases: OriginalRelease[],
  catalogs: string[],
  revision: number,
  protection: {
    current: () => boolean;
    maps: (
      release: OriginalRelease,
      provider: string,
    ) => {
      active: SourceMap;
      held: boolean;
    };
  },
) {
  const enabled = catalogs.includes("MusicBrainz");
  const generation = useMemo(() => Symbol(), [enabled, revision, releases]);
  function resolve(releaseId: string) {
    const album = releases.find((item) => item.id === releaseId);
    if (!enabled || !album || !protection.current()) return;
    const { active, held } = protection.maps(album, "MusicBrainz");
    const edition = active.edition;
    const native = nativeEditions[releaseId];
    if (
      held ||
      !ownsMusicBrainzEdition(album, active, edition) ||
      (native && (edition !== native || album.providerId !== native))
    )
      return;
    const mbid = demoMusicBrainzEntityId("release", edition);
    const read = input ? input[releaseId] : native ? readFixture : undefined;
    if (!mbid || !read) return;
    const key = JSON.stringify([
      releaseId,
      edition,
      mbid,
      active.revision,
      active.epoch,
      revision,
    ]);
    return { key, edition, mbid, read, generation };
  }
  const current = useRef(resolve);
  current.current = resolve;
  const pending = useRef(new Set<string>());
  // Invalidate consumers synchronously, even before React renders pending.
  const graphVersions = useRef(new Map<string, symbol>());
  const [results, setResults] = useState<
    Record<string, RefreshResult | "pending" | "rejected" | undefined>
  >({});
  return (
    releaseId: string,
    expected?: { edition_id: string; mbid: string },
  ) => {
    const target = resolve(releaseId);
    if (
      !target ||
      (expected &&
        (expected.edition_id !== target.edition ||
          expected.mbid !== target.mbid))
    )
      return;
    const { key, read } = target;
    const graphVersion = graphVersions.current.get(key);
    const sameGraph = () => graphVersions.current.get(key) === graphVersion;
    const valid = () => {
      const live = current.current(releaseId);
      return (
        live?.key === key &&
        live.generation === generation &&
        live.read === read
      );
    };
    const result = results[key];
    const busy = result === "pending" || pending.current.has(key);
    const publish = (value: (typeof results)[string]) =>
      setResults((previous) => ({ ...previous, [key]: value }));
    const model = {
      action: {
        label: libraryReleaseMessage(
          locale,
          busy ? "refreshMusicBrainzRunning" : "refreshMusicBrainz",
        ),
        disabled: busy,
        onPress: async () => {
          if (!valid() || !sameGraph() || busy || pending.current.has(key))
            return false;
          graphVersions.current.set(key, Symbol());
          pending.current.add(key);
          publish("pending");
          try {
            const outcome = await read();
            if (!valid()) {
              publish(undefined);
              return false;
            }
            publish(outcome);
            return outcome.state === "succeeded";
          } catch {
            publish(valid() ? "rejected" : undefined);
            return false;
          } finally {
            pending.current.delete(key);
          }
        },
        pending: busy
          ? libraryReleaseMessage(locale, "waitingMusicBrainz")
          : undefined,
        notice:
          typeof result === "object" && result.state === "succeeded"
            ? libraryReleaseMessage(locale, "musicBrainzUpdated")
            : undefined,
        error:
          result === "rejected"
            ? libraryReleaseMessage(locale, "refreshReleaseFailed")
            : typeof result === "object" && result.state === "failed"
              ? (result.safeError ??
                libraryReleaseMessage(locale, "musicBrainzFailed", {
                  state: result.state,
                }))
              : undefined,
      },
    } satisfies TrackProviderRefreshModel;
    return {
      ...model,
      edition: target.edition,
      mbid: target.mbid,
      graphVersion,
      sameGraph,
      fresh:
        !busy && typeof result === "object" && result.state === "succeeded",
    };
  };
}
