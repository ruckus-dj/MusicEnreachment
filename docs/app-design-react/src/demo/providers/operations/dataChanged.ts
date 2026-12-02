import type { MeloTroveRoute } from "../../../ui/app/MeloTroveRoute";
import type { IncomingGroup, IncomingState } from "../incoming/incomingModel";
import type { CatalogArtist, OriginalRelease } from "../library/catalogData";

/**
 * Named data-change signals carried by the existing operations stream.
 *
 * The real application reads the affected snapshot over HTTP after one of
 * these signals. The demo source exposes the same split: `publish` is the
 * signal, `read` is the snapshot the demo provider applies.
 */
export type DemoDataChangedScope =
  | "library-list"
  | "incoming-list"
  | "incoming-count"
  | "all"
  | `library-artist/${string}`
  | `library-release/${string}`
  | `incoming-group/${string}`;

interface DemoLibrarySnapshot {
  artists: CatalogArtist[];
  releases: OriginalRelease[];
}

interface DemoIncomingSnapshot {
  groups: IncomingGroup[];
}

export type DemoDataChangedEvent =
  | ({
      kind: "library-list";
      scope: "library-list";
    } & DemoLibrarySnapshot)
  | {
      kind: "library-artist";
      scope: `library-artist/${string}`;
      id: string;
      artist: CatalogArtist;
      releases: OriginalRelease[];
    }
  | {
      kind: "library-release";
      scope: `library-release/${string}`;
      id: string;
      release: OriginalRelease;
    }
  | ({
      kind: "incoming-list";
      scope: "incoming-list";
    } & DemoIncomingSnapshot)
  | {
      kind: "incoming-group";
      scope: `incoming-group/${string}`;
      id: string;
      group: IncomingGroup;
    }
  | {
      kind: "incoming-count";
      scope: "incoming-count";
      count: number;
    }
  | ({
      kind: "all";
      scope: "all";
      count: number;
    } & DemoLibrarySnapshot &
      DemoIncomingSnapshot);

/** Constructors keep event names and payloads in one place for demo checks. */
export const demoDataChanged = {
  libraryList(
    artists: CatalogArtist[],
    releases: OriginalRelease[],
  ): DemoDataChangedEvent {
    return { kind: "library-list", scope: "library-list", artists, releases };
  },
  libraryArtist(
    id: string,
    artist: CatalogArtist,
    releases: OriginalRelease[],
  ): DemoDataChangedEvent {
    return {
      kind: "library-artist",
      scope: `library-artist/${id}`,
      id,
      artist,
      releases,
    };
  },
  libraryRelease(id: string, release: OriginalRelease): DemoDataChangedEvent {
    return {
      kind: "library-release",
      scope: `library-release/${id}`,
      id,
      release,
    };
  },
  incomingList(groups: IncomingGroup[]): DemoDataChangedEvent {
    return { kind: "incoming-list", scope: "incoming-list", groups };
  },
  incomingGroup(id: string, group: IncomingGroup): DemoDataChangedEvent {
    return {
      kind: "incoming-group",
      scope: `incoming-group/${id}`,
      id,
      group,
    };
  },
  incomingCount(count: number): DemoDataChangedEvent {
    return { kind: "incoming-count", scope: "incoming-count", count };
  },
  all(input: {
    artists: CatalogArtist[];
    releases: OriginalRelease[];
    groups: IncomingGroup[];
    count: number;
  }): DemoDataChangedEvent {
    return { kind: "all", scope: "all", ...input };
  },
} as const;

export interface DemoDataChangedSource {
  subscribe(listener: (scope: DemoDataChangedScope) => void): () => void;
  /** Returns the snapshot a client would read after this signal. */
  read(scope: DemoDataChangedScope): DemoDataChangedEvent | undefined;
}

export interface DemoDataChangedStream extends DemoDataChangedSource {
  publish(scope: DemoDataChangedScope): void;
  disconnect(): void;
  /** A reconnect re-reads the active snapshot, like the shared SSE transport. */
  reconnect(): void;
}

export function createDemoDataChangedStream(
  read: (scope: DemoDataChangedScope) => DemoDataChangedEvent | undefined,
): DemoDataChangedStream {
  const listeners = new Set<(scope: DemoDataChangedScope) => void>();
  let connected = true;
  const notify = (scope: DemoDataChangedScope) => {
    for (const listener of [...listeners]) listener(scope);
  };
  return {
    subscribe(listener) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    read,
    publish(scope) {
      if (connected) notify(scope);
    },
    disconnect() {
      connected = false;
    },
    reconnect() {
      connected = true;
      notify("all");
    },
  };
}

function scopedId(scope: DemoDataChangedScope, prefix: string) {
  return scope.startsWith(prefix) ? scope.slice(prefix.length) : undefined;
}

/** The incoming publication tab reads its editions from library data. */
function incomingPublicationOpen(route: MeloTroveRoute) {
  if (route.kind !== "incoming") return false;
  const [, search = ""] = route.hash.split("?", 2);
  return new URLSearchParams(search).get("tab") === "publication";
}

/**
 * Only the open screen reads its own scopes. A signal for another screen is
 * retained as stale and read when that screen next mounts.
 */
export function demoDataChangedScopeAppliesToRoute(
  scope: DemoDataChangedScope,
  route: MeloTroveRoute,
) {
  switch (scope) {
    case "library-list":
      return route.kind === "library-catalog" || incomingPublicationOpen(route);
    case "incoming-list":
      return route.kind === "incoming" && route.route.view === "list";
    case "incoming-count":
    case "all":
      return true;
  }
  const artistId = scopedId(scope, "library-artist/");
  if (artistId !== undefined)
    return (
      route.kind === "library-artist" && route.address.artistId === artistId
    );
  const releaseId = scopedId(scope, "library-release/");
  if (releaseId !== undefined)
    return (
      (route.kind === "library-release" &&
        route.address.releaseId === releaseId) ||
      incomingPublicationOpen(route)
    );
  const groupId = scopedId(scope, "incoming-group/");
  if (groupId !== undefined)
    return (
      route.kind === "incoming" &&
      route.route.view === "matching" &&
      route.route.groupId === groupId
    );
  return false;
}

export function demoDataChangedAppliesToRoute(
  event: DemoDataChangedEvent,
  route: MeloTroveRoute,
) {
  return demoDataChangedScopeAppliesToRoute(event.scope, route);
}

/** Replace one targeted artist without disturbing unrelated library data. */
export function replaceDemoLibraryArtist(
  current: readonly CatalogArtist[],
  artist: CatalogArtist,
): CatalogArtist[] {
  return current.some((existing) => existing.id === artist.id)
    ? current.map((existing) => (existing.id === artist.id ? artist : existing))
    : [...current, artist];
}

/** Merge a targeted release read without replacing unrelated editions. */
export function mergeDemoLibraryReleases(
  current: readonly OriginalRelease[],
  incoming: readonly OriginalRelease[],
): OriginalRelease[] {
  const replacements = new Map(
    incoming.map((release) => [release.id, release]),
  );
  const merged = current.map(
    (release) => replacements.get(release.id) ?? release,
  );
  for (const release of incoming) {
    if (!current.some((existing) => existing.id === release.id))
      merged.push(release);
  }
  return merged;
}

/** Apply one exact release snapshot; a new release is appended. */
export function replaceDemoLibraryRelease(
  current: readonly OriginalRelease[],
  release: OriginalRelease,
): OriginalRelease[] {
  return mergeDemoLibraryReleases(current, [release]);
}

/** Drop selected positions that no longer exist without disturbing the rest. */
export function retainDemoSelectedTracks(
  selected: ReadonlySet<string>,
  releases: readonly OriginalRelease[],
): Set<string> {
  const present = new Set(
    releases.flatMap((release) => release.tracks.map((track) => track.id)),
  );
  const retained = new Set(
    [...selected].filter((trackId) => present.has(trackId)),
  );
  return retained.size === selected.size ? new Set(selected) : retained;
}

/**
 * Replace the incoming list while keeping each retained group's local drafts.
 * Drafts are UI state in the application; a list read must not erase them.
 */
export function replaceDemoIncomingGroups(
  current: IncomingState,
  groups: readonly IncomingGroup[],
): IncomingState {
  const previous = new Map(current.groups.map((group) => [group.id, group]));
  const merged = groups.map((group) => {
    const retained = previous.get(group.id);
    return retained
      ? { ...group, drafts: { ...group.drafts, ...retained.drafts } }
      : group;
  });
  const present = new Set(merged.map((group) => group.id));
  return {
    ...current,
    groups: merged,
    groupId: present.has(current.groupId)
      ? current.groupId
      : (merged[0]?.id ?? ""),
    plan:
      current.plan && present.has(current.plan.groupId) ? current.plan : null,
  };
}

/** Replace one incoming group while retaining its local matching drafts. */
export function replaceDemoIncomingGroup(
  current: IncomingState,
  group: IncomingGroup,
): IncomingState {
  const retained = current.groups.find((existing) => existing.id === group.id);
  const merged = retained
    ? { ...group, drafts: { ...group.drafts, ...retained.drafts } }
    : group;
  return {
    ...current,
    groups: current.groups.some((existing) => existing.id === group.id)
      ? current.groups.map((existing) =>
          existing.id === group.id ? merged : existing,
        )
      : [...current.groups, merged],
  };
}
