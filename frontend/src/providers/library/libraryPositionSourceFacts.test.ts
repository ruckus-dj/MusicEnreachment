import { expect, it } from "vitest";
import { libraryPositionSourceFacts } from "./libraryPositionSourceFacts";

it("formats catalog position source audio without conflating it with publication", () => {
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
    properties: "24 bit · 96 kHz · 2304000 bit/s",
  });
});

it("keeps catalog position availability unknown when its count is omitted", () => {
  expect(libraryPositionSourceFacts({ source_variant_count: 2 })).toEqual({
    sourceCount: 2,
    availableSourceCount: undefined,
    properties: undefined,
  });
  expect(libraryPositionSourceFacts({ source_variant_count: 0 })).toEqual({
    sourceCount: 0,
    availableSourceCount: undefined,
    properties: undefined,
  });
});

it("infers zero availability for detailed tracks without linked sources", () => {
  expect(libraryPositionSourceFacts({ sources: [] })).toEqual({
    sourceCount: 0,
    availableSourceCount: 0,
    properties: undefined,
  });
  expect(libraryPositionSourceFacts({ sources: null })).toEqual({
    sourceCount: 0,
    availableSourceCount: 0,
    properties: undefined,
  });
});

it("keeps detailed track availability unknown when linked sources exist", () => {
  expect(libraryPositionSourceFacts({ sources: [{}, {}] })).toEqual({
    sourceCount: 2,
    availableSourceCount: undefined,
    properties: undefined,
  });
});

it("leaves missing source audio facts undefined", () => {
  expect(libraryPositionSourceFacts({ source_audio: {} })).toEqual({
    sourceCount: 0,
    availableSourceCount: 0,
    properties: undefined,
  });
});
