import { expect, it } from "vitest";
import { libraryPositionSourceFacts } from "./libraryPositionSourceFacts";

it("maps catalog source audio as measurements without formatting it", () => {
  expect(
    libraryPositionSourceFacts({
      source_variant_count: 2,
      available_source_variant_count: 1,
      source_audio: {
        bits_per_sample: 24,
        sample_rate_hz: 96000,
        bit_rate: 2304000,
      },
    }),
  ).toEqual({
    sourceCount: 2,
    availableSourceCount: 1,
    audio: { bitsPerSample: 24, sampleRateHz: 96000, bitRate: 2304000 },
  });
});

it("keeps catalog position availability unknown when its count is omitted", () => {
  expect(libraryPositionSourceFacts({ source_variant_count: 2 })).toEqual({
    sourceCount: 2,
    availableSourceCount: undefined,
    audio: undefined,
  });
  expect(libraryPositionSourceFacts({ source_variant_count: 0 })).toEqual({
    sourceCount: 0,
    availableSourceCount: undefined,
    audio: undefined,
  });
});

it("infers zero availability for detailed tracks without linked sources", () => {
  expect(libraryPositionSourceFacts({ sources: [] })).toEqual({
    sourceCount: 0,
    availableSourceCount: 0,
    audio: undefined,
  });
  expect(libraryPositionSourceFacts({ sources: null })).toEqual({
    sourceCount: 0,
    availableSourceCount: 0,
    audio: undefined,
  });
});

it("keeps detailed track availability unknown when linked sources exist", () => {
  expect(libraryPositionSourceFacts({ sources: [{}, {}] })).toEqual({
    sourceCount: 2,
    availableSourceCount: undefined,
    audio: undefined,
  });
});

it("leaves missing source audio facts undefined", () => {
  expect(libraryPositionSourceFacts({ source_audio: {} })).toEqual({
    sourceCount: 0,
    availableSourceCount: 0,
    audio: {
      bitsPerSample: undefined,
      sampleRateHz: undefined,
      bitRate: undefined,
    },
  });
});
