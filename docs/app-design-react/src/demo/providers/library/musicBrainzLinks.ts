import {
  createContext,
  createElement,
  type ReactNode,
  useContext,
} from "react";
import original from "../../fixtures/original-fixtures.json";
import type { DemoSettings } from "../settings/useSettingsScreenDemoProvider";

export type DemoMusicBrainzEntityKind =
  | "artist"
  | "release"
  | "release-group"
  | "recording";

type SettingsFacts = Pick<DemoSettings, "musicBrainzMode" | "musicBrainzURL">;

type FixtureTrack = {
  id?: string | null;
  recordingId?: string | null;
  providerTrackId?: string | null;
};

type FixtureRelease = {
  id: string;
  providerId?: string | null;
  provider?: string | null;
  tracks: FixtureTrack[];
};

const officialWebsite = "https://musicbrainz.org";
const uuidPattern =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;

const kindPaths: Record<DemoMusicBrainzEntityKind, string> = {
  artist: "artist",
  release: "release",
  "release-group": "release-group",
  recording: "recording",
};

const demoArtists = new Set(original.artists.map((artist) => artist.id));
const localArtistKeys = new Set(["various"]);
const localReleaseKeys = new Set<string>();
const releaseAliases = new Map<string, string>();
const recordingAliases = new Map<string, string>();

for (const release of [
  ...(original.releases as FixtureRelease[]),
  ...(original.providerReleases as FixtureRelease[]),
]) {
  const key = release.providerId?.trim() || release.id;
  if (release.provider === "Local") {
    localReleaseKeys.add(release.id);
    if (release.providerId) localReleaseKeys.add(release.providerId);
  } else {
    releaseAliases.set(release.id, key);
    if (release.providerId) releaseAliases.set(release.providerId, key);
  }
  for (const track of release.tracks) {
    if (!track.recordingId) continue;
    recordingAliases.set(track.recordingId, track.recordingId);
    if (track.providerTrackId)
      recordingAliases.set(track.providerTrackId, track.recordingId);
  }
}

/**
 * Turn a saved MusicBrainz address into the website root used by object pages.
 * The setting is a website address: an API suffix is rejected rather than
 * rewritten, so stored values never masquerade as browser destinations. HTTP(S),
 * host and any path prefix are kept.
 */
export function normalizeMusicBrainzBaseURL(
  value?: string | null,
): string | undefined {
  const candidate = value?.trim();
  if (!candidate) return undefined;
  try {
    const url = new URL(candidate);
    if (url.protocol !== "http:" && url.protocol !== "https:") return undefined;
    if (!url.hostname) return undefined;
    const path = url.pathname.replace(/\/+$/, "");
    if (/\/ws\/2$/i.test(path)) return undefined;
    return `${url.protocol}//${url.host}${path}`;
  } catch {
    return undefined;
  }
}

/**
 * Resolve a saved setting to the base URL for provider object pages. The empty
 * Setup default still demonstrates public links; an invalid self-hosted save
 * never falls back to the official host.
 */
export function demoMusicBrainzBaseURL(settings: SettingsFacts): string {
  if (settings.musicBrainzMode === "self-hosted")
    return normalizeMusicBrainzBaseURL(settings.musicBrainzURL) ?? "";
  return officialWebsite;
}

function hashPart(seed: number, input: string): string {
  let hash = (0x811c9dc5 ^ seed) >>> 0;
  for (let index = 0; index < input.length; index += 1) {
    hash ^= input.charCodeAt(index);
    hash = Math.imul(hash, 0x01000193);
  }
  hash ^= hash >>> 16;
  hash = Math.imul(hash, 0x7feb352d);
  hash ^= hash >>> 15;
  hash = Math.imul(hash, 0x846ca68b);
  hash ^= hash >>> 16;
  return (hash >>> 0).toString(16).padStart(8, "0");
}

/**
 * Stable illustration UUID for the fictional demo catalogue. It is deliberately
 * synthetic: a demo artist must never claim the identity of a real artist.
 */
function demoUUID(kind: DemoMusicBrainzEntityKind, key: string): string {
  const input = `${kind}\u0000${key}`;
  const raw = [0x9e3779b9, 0x85ebca6b, 0xc2b2ae35, 0x27d4eb2f]
    .map((seed) => hashPart(seed, input))
    .join("");
  return [
    raw.slice(0, 8),
    raw.slice(8, 12),
    `4${raw.slice(13, 16)}`,
    `8${raw.slice(17, 20)}`,
    raw.slice(20, 32),
  ].join("-");
}

/**
 * Stable MBID for a linked demo object. Fixture aliases such as `p-rooms` and
 * `rooms`, or a provider track and its recording, resolve to one value. Local
 * only objects stay linkless; an already valid UUID is preserved.
 */
export function demoMusicBrainzEntityId(
  kind: DemoMusicBrainzEntityKind,
  demoKey?: string | null,
): string | undefined {
  const key = demoKey?.trim();
  if (!key || key.startsWith("local:")) return undefined;
  if (kind === "artist") {
    if (!demoArtists.has(key) || localArtistKeys.has(key)) return undefined;
    return demoUUID(kind, key);
  }
  if (kind === "release") {
    if (localReleaseKeys.has(key)) return undefined;
    const canonical = releaseAliases.get(key) ?? key;
    return uuidPattern.test(canonical) ? canonical : demoUUID(kind, canonical);
  }
  if (kind === "recording") {
    const canonical = recordingAliases.get(key) ?? key;
    return uuidPattern.test(canonical) ? canonical : demoUUID(kind, canonical);
  }
  const canonical = releaseAliases.get(key) ?? key;
  return uuidPattern.test(canonical) ? canonical : demoUUID(kind, canonical);
}

/**
 * Build an object-page address from the saved setting. The provider API path is
 * never part of the link, and an unknown MBID keeps the link absent.
 */
export function musicBrainzEntityHref(
  baseURL: string | null | undefined,
  kind: DemoMusicBrainzEntityKind,
  mbid?: string | null,
): string | undefined {
  const base = normalizeMusicBrainzBaseURL(baseURL);
  const id = mbid?.trim();
  if (!base || !id || !uuidPattern.test(id)) return undefined;
  return `${base}/${kindPaths[kind]}/${id.toLocaleLowerCase("en")}`;
}

const DemoMusicBrainzBaseURLContext = createContext<string | undefined>(
  undefined,
);

/** Bind the accepted demo setting once per library route. */
export function DemoMusicBrainzBaseURLProvider({
  value,
  children,
}: {
  value: string;
  children: ReactNode;
}) {
  return createElement(
    DemoMusicBrainzBaseURLContext.Provider,
    { value },
    children,
  );
}

/** Bound website base for provider object links; empty outside a demo route. */
export function useDemoMusicBrainzBaseURL(): string {
  return useContext(DemoMusicBrainzBaseURLContext) ?? "";
}
