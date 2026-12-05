import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { expect, it } from "vitest";
import type { SetupStateBody } from "../../api/generated/client.schemas";
import { server } from "../../test/server";
import { normalizeMusicBrainzBaseURL } from "../musicBrainzWebsite";
import {
  musicBrainzBaseURLFromSettings,
  musicBrainzEntityHref,
  musicBrainzOfficialWebsite,
  musicBrainzProviderHref,
  useMusicBrainzBaseURL,
} from "./musicBrainzLinks";

const mbid = "123e4567-e89b-42d3-a456-426614174000";
const otherMBID = "223e4567-e89b-42d3-a456-426614174001";

function settings(
  musicbrainz_mode: string,
  musicbrainz_base_url: string,
): SetupStateBody["settings"] {
  return {
    tools_directory: "",
    output_directory: "",
    work_directory: "",
    publication_format: "mka",
    publication_path_template: "{ALBUM_NAME}",
    publication_remove_sources: false,
    publication_auto_complete_albums: false,
    musicbrainz_mode,
    musicbrainz_basic_auth_configured: false,
    musicbrainz_config_identity: "",
    musicbrainz_base_url,
    musicbrainz_self_hosted_throttle: false,
    musicbrainz_self_hosted_delay_seconds: 0.5,
    musicbrainz_metadata_ttl_hours: 336,
    lrclib_enabled: true,
    sha256_enabled: true,
    log_level: "info",
    source_file_concurrency: 4,
    matching_pair_threshold: 0.7,
    has_acoustid_application_key: false,
    has_github_token: false,
  };
}

function Probe() {
  return <output>{useMusicBrainzBaseURL()}</output>;
}

it("uses the public website and treats the empty default as public", () => {
  expect(
    musicBrainzBaseURLFromSettings(settings("public", "https://stale.example")),
  ).toBe(musicBrainzOfficialWebsite);
  expect(musicBrainzBaseURLFromSettings(settings("", "/ws/2"))).toBe(
    musicBrainzOfficialWebsite,
  );
});

it("uses the saved self-hosted website base with its path prefix", () => {
  expect(
    musicBrainzBaseURLFromSettings(
      settings("self-hosted", "https://mb.example.test/music/"),
    ),
  ).toBe("https://mb.example.test/music");
});

it("keeps invalid self-hosted settings linkless without official fallback", () => {
  for (const value of [
    "https://mb.example.test/ws/2",
    "https://mb.example.test/music/ws/2/",
    "not a URL",
    "",
  ]) {
    expect(musicBrainzBaseURLFromSettings(settings("self-hosted", value))).toBe(
      "",
    );
  }
  expect(musicBrainzBaseURLFromSettings(undefined)).toBe("");
});

it("rejects API suffixes even when they look like a path prefix", () => {
  expect(
    normalizeMusicBrainzBaseURL("https://mb.example.test/ws/2/"),
  ).toBeUndefined();
  expect(
    normalizeMusicBrainzBaseURL("https://mb.example.test/music/ws/2"),
  ).toBeUndefined();
  expect(normalizeMusicBrainzBaseURL("http://mb.example.test/music/")).toBe(
    "http://mb.example.test/music",
  );
  expect(normalizeMusicBrainzBaseURL("ftp://mb.example.test")).toBeUndefined();
});

it("rejects credentials, query and hash instead of stripping them", () => {
  expect(
    normalizeMusicBrainzBaseURL("https://user:pass@mb.example.test/music"),
  ).toBeUndefined();
  expect(
    normalizeMusicBrainzBaseURL("https://mb.example.test/music?token=secret"),
  ).toBeUndefined();
  expect(
    normalizeMusicBrainzBaseURL("https://mb.example.test/music#fragment"),
  ).toBeUndefined();
  for (const suffix of ["?", "#", "/%77s/2", "/ws%2F2"]) {
    expect(
      normalizeMusicBrainzBaseURL(`https://mb.example.test/music${suffix}`),
    ).toBeUndefined();
  }
  expect(
    musicBrainzBaseURLFromSettings(
      settings("self-hosted", "https://mb.example.test/music?token=secret"),
    ),
  ).toBe("");
});

it("builds every supported object page and normalizes a valid MBID", () => {
  expect(
    musicBrainzEntityHref("https://mb.example.test/music", "artist", mbid),
  ).toBe(`https://mb.example.test/music/artist/${mbid}`);
  expect(
    musicBrainzEntityHref("https://mb.example.test", "release", mbid),
  ).toBe(`https://mb.example.test/release/${mbid}`);
  expect(
    musicBrainzEntityHref("https://mb.example.test", "release-group", mbid),
  ).toBe(`https://mb.example.test/release-group/${mbid}`);
  expect(
    musicBrainzEntityHref(
      "https://mb.example.test",
      "recording",
      mbid.toUpperCase(),
    ),
  ).toBe(`https://mb.example.test/recording/${mbid}`);
});

it("hides links without a website base or a valid MBID", () => {
  expect(musicBrainzEntityHref("", "artist", mbid)).toBeUndefined();
  expect(
    musicBrainzEntityHref("https://mb.example.test/ws/2", "artist", mbid),
  ).toBeUndefined();
  expect(musicBrainzEntityHref("https://mb.example.test", "artist", "")).toBe(
    undefined,
  );
  expect(
    musicBrainzEntityHref("https://mb.example.test", "artist", "not-an-mbid"),
  ).toBeUndefined();
});

it("requires exactly one MusicBrainz provider key", () => {
  expect(
    musicBrainzProviderHref("https://mb.example.test", "release", [
      { provider_code: "MusicBrainz", provider_key: mbid.toUpperCase() },
    ]),
  ).toBe(`https://mb.example.test/release/${mbid}`);
  expect(
    musicBrainzProviderHref("https://mb.example.test", "release", [
      { provider_code: "local", provider_key: mbid },
    ]),
  ).toBeUndefined();
  expect(
    musicBrainzProviderHref("https://mb.example.test", "release", [
      { provider_code: "musicbrainz", provider_key: mbid },
      { provider_code: "musicbrainz", provider_key: mbid },
    ]),
  ).toBe(`https://mb.example.test/release/${mbid}`);
  expect(
    musicBrainzProviderHref("https://mb.example.test", "release", [
      { provider_code: "musicbrainz", provider_key: mbid },
      { provider_code: "musicbrainz", provider_key: otherMBID },
    ]),
  ).toBeUndefined();
  expect(
    musicBrainzProviderHref("https://mb.example.test", "release", [
      { provider_code: "musicbrainz", provider_key: "not-an-mbid" },
    ]),
  ).toBeUndefined();
  expect(
    musicBrainzProviderHref("https://mb.example.test", "release", []),
  ).toBeUndefined();
});

it("builds a recording page only from provider evidence", () => {
  expect(
    musicBrainzProviderHref("https://mb.example.test", "recording", [
      { provider_code: "musicbrainz", provider_key: mbid },
    ]),
  ).toBe(`https://mb.example.test/recording/${mbid}`);
  expect(
    musicBrainzProviderHref("https://mb.example.test", "recording", []),
  ).toBeUndefined();
});

it("binds the accepted self-hosted base to the hook", async () => {
  const state: SetupStateBody = {
    completed: true,
    musicbrainz_configuration_identity: "identity",
    genre_catalog: { ready: true, status: "ready", count: 0 },
    platform: {
      diagnostic: false,
      goos: "linux",
      goarch: "amd64",
      supported: true,
    },
    settings: settings("self-hosted", "https://mb.example.test/music"),
    configuration_health: { healthy: true, problems: [] },
  };
  server.use(http.get("*/api/settings", () => HttpResponse.json(state)));
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <Probe />
    </QueryClientProvider>,
  );
  await waitFor(() =>
    expect(screen.getByText("https://mb.example.test/music")).toBeVisible(),
  );
});
