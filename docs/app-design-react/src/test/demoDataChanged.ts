import type { IncomingGroup } from "../demo/providers/incoming/incomingModel";
import type {
  CatalogArtist,
  OriginalRelease,
} from "../demo/providers/library/catalogData";
import type {
  DemoDataChangedEvent,
  DemoDataChangedScope,
  DemoDataChangedSource,
} from "../demo/providers/operations/dataChanged";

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

interface DemoDataChangedStream extends DemoDataChangedSource {
  publish(scope: DemoDataChangedScope): void;
  disconnect(): void;
  /** A reconnect re-reads the active snapshot, like the shared SSE transport. */
  reconnect(): void;
}

export function createDemoDataChangedStream(
  read: DemoDataChangedSource["read"],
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
