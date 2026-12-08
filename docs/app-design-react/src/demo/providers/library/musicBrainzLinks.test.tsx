import { describe, expect, it } from "vitest";
import { isValidMusicBrainzConfiguration } from "../settings/providerValidation";
import {
  demoMusicBrainzBaseURL,
  demoMusicBrainzEntityId,
  musicBrainzEntityHref,
} from "./musicBrainzLinks";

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
    const selfHosted = (musicBrainzURL: string) =>
      demoMusicBrainzBaseURL({
        musicBrainzMode: "self-hosted",
        musicBrainzURL,
      });
    expect(selfHosted("https://mb.example.test/ws/2/")).toBe("");
    expect(selfHosted("https://mb.example.test/music/ws/2")).toBe("");
    expect(selfHosted("http://mb.example.test/music/")).toBe(
      "http://mb.example.test/music",
    );
    expect(selfHosted("ftp://mb.example.test")).toBe("");
    expect(selfHosted("not a URL")).toBe("");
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
    const valid = (url: string) =>
      isValidMusicBrainzConfiguration({ mode: "self-hosted", url });
    expect(valid("https://mb.example.test")).toBe(true);
    expect(valid("https://mb.example.test/music")).toBe(true);
    expect(valid("https://mb.example.test/ws/2")).toBe(false);
    expect(valid("https://mb.example.test/music/ws/2/")).toBe(false);
  });
});
