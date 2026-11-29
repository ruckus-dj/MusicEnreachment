import { useGetSettings } from "../../api/generated/client";
import { normalizeMusicBrainzBaseURL } from "../musicBrainzWebsite";
import { isUuid } from "./libraryRoute";

/** Public MusicBrainz website used by object-page links in public mode. */
export const musicBrainzOfficialWebsite = "https://musicbrainz.org";

/** Object pages the library and release surfaces link to. */
export type MusicBrainzEntityKind =
  | "artist"
  | "release"
  | "release-group"
  | "recording";

export type MusicBrainzProviderLink = {
  provider_code: string;
  provider_key: string;
};

const entityPaths: Record<MusicBrainzEntityKind, string> = {
  artist: "artist",
  release: "release",
  "release-group": "release-group",
  recording: "recording",
};

/**
 * Resolve accepted runtime settings to the website base for provider object
 * pages. Public mode uses the official website. A self-hosted value is used
 * as saved and never falls back to the official host.
 */
export function musicBrainzBaseURLFromSettings(
  settings:
    | {
        musicbrainz_mode: string;
        musicbrainz_base_url: string;
      }
    | undefined,
): string {
  if (!settings) return "";
  if (settings.musicbrainz_mode === "self-hosted")
    return normalizeMusicBrainzBaseURL(settings.musicbrainz_base_url) ?? "";
  if (
    settings.musicbrainz_mode === "public" ||
    settings.musicbrainz_mode === ""
  )
    return musicBrainzOfficialWebsite;
  return "";
}

/**
 * Accepted server settings, resolved once per query key. An unknown or failed
 * read stays linkless rather than assuming the official host. No provider API
 * path is part of a browser link.
 */
export function useMusicBrainzBaseURL(): string {
  const query = useGetSettings({ query: { retry: false } });
  const settings = query.data?.status === 200 ? query.data.data.settings : null;
  return musicBrainzBaseURLFromSettings(settings ?? undefined);
}

/**
 * Build one object-page address from a website base. A provider API path is
 * never accepted, and an unknown or malformed MBID keeps the link absent.
 */
export function musicBrainzEntityHref(
  baseURL: string | null | undefined,
  kind: MusicBrainzEntityKind,
  mbid?: string | null,
): string | undefined {
  const base = normalizeMusicBrainzBaseURL(baseURL);
  const id = mbid?.trim();
  if (!base || !id || !isUuid(id)) return undefined;
  return `${base}/${entityPaths[kind]}/${id.toLocaleLowerCase("en")}`;
}

/**
 * Resolve exactly one MusicBrainz provider key for an entity. Links from other
 * providers, invalid IDs, no link and multiple different MusicBrainz IDs are
 * all ambiguous, so the caller hides the source link instead of guessing.
 */
export function musicBrainzProviderHref(
  baseURL: string | null | undefined,
  kind: MusicBrainzEntityKind,
  links: readonly MusicBrainzProviderLink[] | null | undefined,
): string | undefined {
  const ids = new Set(
    (links ?? [])
      .filter(
        (link) => link.provider_code.trim().toLowerCase() === "musicbrainz",
      )
      .map((link) => link.provider_key.trim().toLowerCase())
      .filter(isUuid),
  );
  if (ids.size !== 1) return undefined;
  return musicBrainzEntityHref(baseURL, kind, [...ids][0]);
}
