import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { isValidMusicBrainzBaseURL } from "../settings/providerValidation";
import {
  DemoMusicBrainzBaseURLProvider,
  demoMusicBrainzBaseURL,
  demoMusicBrainzEntityId,
  musicBrainzEntityHref,
  normalizeMusicBrainzBaseURL,
  useDemoMusicBrainzBaseURL,
} from "./musicBrainzLinks";

function Probe() {
  return <output>{useDemoMusicBrainzBaseURL()}</output>;
}

describe("MusicBrainz demo links", () => {
  it("uses the public service for the empty Setup default", () => {
    expect(demoMusicBrainzBaseURL({ musicBrainzMode: "" })).toBe(
      "https://musicbrainz.org",
    );
    expect(
      demoMusicBrainzBaseURL({
        musicBrainzMode: "public",
        musicBrainzURL: "https://stale.example/ws/2",
      }),
    ).toBe("https://musicbrainz.org");
  });

  it("uses the stored self-hosted website base", () => {
    expect(
      demoMusicBrainzBaseURL({
        musicBrainzMode: "self-hosted",
        musicBrainzURL: "https://mb.example.test/music",
      }),
    ).toBe("https://mb.example.test/music");
  });

  it("keeps an invalid self-hosted setting linkless without fallback", () => {
    expect(
      demoMusicBrainzBaseURL({
        musicBrainzMode: "self-hosted",
        musicBrainzURL: "https://mb.example.test/ws/2",
      }),
    ).toBe("");
    expect(
      demoMusicBrainzBaseURL({
        musicBrainzMode: "self-hosted",
        musicBrainzURL: "not a URL",
      }),
    ).toBe("");
    expect(demoMusicBrainzBaseURL({ musicBrainzMode: "self-hosted" })).toBe("");
  });

  it("rejects API suffixes and keeps path prefixes", () => {
    expect(
      normalizeMusicBrainzBaseURL("https://mb.example.test/ws/2/"),
    ).toBeUndefined();
    expect(
      normalizeMusicBrainzBaseURL("https://mb.example.test/music/ws/2"),
    ).toBeUndefined();
    expect(normalizeMusicBrainzBaseURL("http://mb.example.test/music/")).toBe(
      "http://mb.example.test/music",
    );
    expect(normalizeMusicBrainzBaseURL("ftp://mb.example.test")).toBe(
      undefined,
    );
    expect(normalizeMusicBrainzBaseURL("not a URL")).toBeUndefined();
  });

  it("builds object pages for every supported entity kind", () => {
    const artist = demoMusicBrainzEntityId("artist", "mira");
    const release = demoMusicBrainzEntityId("release", "p-rooms");
    const recording = demoMusicBrainzEntityId("recording", "p-rooms-t1");
    expect(artist).toMatch(/^[0-9a-f-]{36}$/);
    expect(release).toMatch(/^[0-9a-f-]{36}$/);
    expect(recording).toMatch(/^[0-9a-f-]{36}$/);

    expect(
      musicBrainzEntityHref("https://mb.example.test/music", "artist", artist),
    ).toBe(`https://mb.example.test/music/artist/${artist}`);
    expect(
      musicBrainzEntityHref(
        "https://mb.example.test/music",
        "release",
        release,
      ),
    ).toBe(`https://mb.example.test/music/release/${release}`);
    expect(
      musicBrainzEntityHref(
        "https://mb.example.test",
        "release-group",
        release,
      ),
    ).toBe(`https://mb.example.test/release-group/${release}`);
    expect(
      musicBrainzEntityHref("https://mb.example.test", "recording", recording),
    ).toBe(`https://mb.example.test/recording/${recording}`);
    expect(
      musicBrainzEntityHref(
        "https://mb.example.test/ws/2",
        "recording",
        recording,
      ),
    ).toBeUndefined();
  });

  it("keeps fixture aliases together and hides local-only objects", () => {
    expect(demoMusicBrainzEntityId("release", "rooms")).toBe(
      demoMusicBrainzEntityId("release", "p-rooms"),
    );
    expect(demoMusicBrainzEntityId("recording", "p-rooms-t1")).toBe(
      demoMusicBrainzEntityId("recording", "demo-rec-rooms-1"),
    );
    expect(demoMusicBrainzEntityId("release", "mix")).toBeUndefined();
    expect(demoMusicBrainzEntityId("artist", "various")).toBeUndefined();
    expect(
      demoMusicBrainzEntityId("recording", "local:recording"),
    ).toBeUndefined();
  });

  it("hides links without a valid MBID or website base", () => {
    const artist = demoMusicBrainzEntityId("artist", "mira");
    expect(musicBrainzEntityHref("", "artist", artist)).toBeUndefined();
    expect(musicBrainzEntityHref("https://mb.example.test", "artist", "")).toBe(
      undefined,
    );
    expect(
      musicBrainzEntityHref("https://mb.example.test", "artist", "not-an-mbid"),
    ).toBeUndefined();
  });

  it("keeps the website base out of the /ws/2 API path in settings", () => {
    expect(isValidMusicBrainzBaseURL("https://mb.example.test")).toBe(true);
    expect(isValidMusicBrainzBaseURL("https://mb.example.test/music")).toBe(
      true,
    );
    expect(isValidMusicBrainzBaseURL("https://mb.example.test/ws/2")).toBe(
      false,
    );
    expect(
      isValidMusicBrainzBaseURL("https://mb.example.test/music/ws/2/"),
    ).toBe(false);
  });

  it("provides the bound base to adapters", () => {
    render(
      <DemoMusicBrainzBaseURLProvider value="https://mb.example.test/music">
        <Probe />
      </DemoMusicBrainzBaseURLProvider>,
    );
    expect(
      screen.getByText("https://mb.example.test/music"),
    ).toBeInTheDocument();
  });
});
