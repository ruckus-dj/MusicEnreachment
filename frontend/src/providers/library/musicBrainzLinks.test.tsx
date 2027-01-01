import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { expect, it } from "vitest";
import type { SetupStateBody } from "../../api/generated/client.schemas";
import { server } from "../../test/server";
import { normalizeMusicBrainzBaseURL } from "../musicBrainzWebsite";
import {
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
    log_level: "info",
    source_file_concurrency: 4,
    matching_pair_threshold: 0.7,
    has_acoustid_application_key: false,
    has_acoustid_user_key: false,
    has_github_token: false,
  };
}

function Probe() {
  return <output>{useMusicBrainzBaseURL()}</output>;
}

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
});

it.each([
  "artist",
  "release",
  "release-group",
  "recording",
] as const)("builds the %s object page and normalizes a valid MBID", (kind) => {
  expect(
    musicBrainzProviderHref("https://mb.example.test/music", kind, [
      { provider_code: "musicbrainz", provider_key: mbid.toUpperCase() },
    ]),
  ).toBe(`https://mb.example.test/music/${kind}/${mbid}`);
});

it.each([
  ["", mbid],
  ["https://mb.example.test/ws/2", mbid],
  ["https://mb.example.test", ""],
  ["https://mb.example.test", "not-an-mbid"],
])("hides links for base %s and ID %s", (base, id) => {
  expect(
    musicBrainzProviderHref(base, "artist", [
      { provider_code: "musicbrainz", provider_key: id },
    ]),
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

it.each([
  ["public", "https://stale.example", "https://musicbrainz.org"],
  ["", "/ws/2", "https://musicbrainz.org"],
  [
    "self-hosted",
    "https://mb.example.test/music/",
    "https://mb.example.test/music",
  ],
  ["self-hosted", "https://mb.example.test/ws/2", ""],
  ["self-hosted", "https://mb.example.test/music/ws/2/", ""],
  ["self-hosted", "not a URL", ""],
  ["self-hosted", "", ""],
  ["self-hosted", "https://mb.example.test/music?token=secret", ""],
  [null, "", ""],
])("resolves accepted settings mode %s and base %s", async (mode, base, expected) => {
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
    settings: settings(mode ?? "", base),
    configuration_health: { healthy: true, problems: [] },
  };
  server.use(
    http.get("*/api/settings", () =>
      mode === null
        ? HttpResponse.json({}, { status: 503 })
        : HttpResponse.json(state),
    ),
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <Probe />
    </QueryClientProvider>,
  );
  await waitFor(() => {
    expect(client.isFetching()).toBe(0);
    expect(screen.getByRole("status").textContent).toBe(expected);
  });
});
