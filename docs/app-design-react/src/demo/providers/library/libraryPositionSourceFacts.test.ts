import { describe, expect, it } from "vitest";
import type { OriginalTrack, SourceFile, SourceFiles } from "./catalogData";
import { libraryPositionSourceFacts } from "./libraryPositionSourceFacts";

const track = (overrides: Partial<OriginalTrack> = {}): OriginalTrack => ({
  id: "track",
  title: "Track",
  position: 1,
  duration: 100,
  artistId: null,
  sourceId: null,
  published: null,
  ...overrides,
});

const sourceFile = (overrides: Partial<SourceFile> = {}): SourceFile => ({
  id: "source",
  name: "source.flac",
  duration: 100,
  size: "1 MB",
  tags: {},
  available: true,
  path: "/music/source.flac",
  codec: "FLAC",
  bits: 24,
  sampleRate: 48000,
  ...overrides,
});

const location = { id: "location", rootId: "root", path: "/music/source.flac" };

describe("libraryPositionSourceFacts", () => {
  it("counts unique linked source variants and requires a real location", () => {
    const files: SourceFiles = {
      selected: sourceFile(),
      located: sourceFile({
        id: "located",
        bits: 16,
        sampleRate: 44100,
        locations: [location],
      }),
      unlocated: sourceFile({ id: "unlocated", locations: [] }),
      missing: sourceFile({
        id: "missing",
        available: false,
        locations: [location],
      }),
    };

    expect(
      libraryPositionSourceFacts(
        track({
          sourceId: "selected",
          sourceIds: ["selected", "located", "unlocated", "missing"],
        }),
        files,
      ),
    ).toEqual({
      sourceCount: 4,
      availableSourceCount: 1,
      audio: { bitsPerSample: 24, sampleRateHz: 48000, bitRate: undefined },
    });
  });

  it("describes only the selected source, not another variant", () => {
    const files: SourceFiles = {
      selected: sourceFile({ bits: 16, sampleRate: 44100 }),
      other: sourceFile({ id: "other", bits: 24, sampleRate: 96000 }),
    };

    expect(
      libraryPositionSourceFacts(
        track({ sourceId: "selected", sourceIds: ["other", "selected"] }),
        files,
      ),
    ).toMatchObject({ audio: { bitsPerSample: 16, sampleRateHz: 44100 } });
  });

  it("uses the host availability set instead of fixture locations", () => {
    const files: SourceFiles = {
      selected: sourceFile({ locations: [location] }),
      other: sourceFile({ id: "other", locations: [location] }),
    };

    expect(
      libraryPositionSourceFacts(
        track({ sourceId: "selected", sourceIds: ["selected", "other"] }),
        files,
        new Set(["other"]),
      ),
    ).toMatchObject({ sourceCount: 2, availableSourceCount: 1 });
  });

  it("does not treat publication alone as an available source variant", () => {
    const files: SourceFiles = {
      published: sourceFile({ locations: [location] }),
    };
    const facts = libraryPositionSourceFacts(
      track({
        published: {
          tags: {},
          codec: "FLAC",
          container: "FLAC",
          sourceId: "published",
          path: files.published.path,
          readAt: "2026-01-01",
          coverHash: null,
          lyrics: null,
        },
      }),
      files,
    );

    expect(facts).toEqual({
      sourceCount: 0,
      availableSourceCount: 0,
      audio: null,
    });
  });
});
