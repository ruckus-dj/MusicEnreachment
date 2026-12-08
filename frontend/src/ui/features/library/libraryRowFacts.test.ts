import { expect, it } from "vitest";
import {
  formatLibraryCatalogPosition,
  formatLibraryPositionNumber,
  formatLibraryRowAudio,
  type LibraryPositionNumber,
} from "./libraryRowFacts";

it("formats selected audio measurements in their existing order and units", () => {
  expect(
    formatLibraryRowAudio({
      bitsPerSample: 24,
      sampleRateHz: 44100,
      bitRate: 2304000,
    }),
  ).toBe("24 bit · 44.1 kHz · 2304000 bit/s");
  expect(
    formatLibraryRowAudio({ bitsPerSample: 0, sampleRateHz: 0, bitRate: 0 }),
  ).toBe("0 bit · 0 kHz · 0 bit/s");
  expect(formatLibraryRowAudio({ bitsPerSample: null, bitRate: 128000 })).toBe(
    "128000 bit/s",
  );
  expect(formatLibraryRowAudio({})).toBe("—");
  expect(formatLibraryRowAudio(null)).toBe("—");
  expect(formatLibraryRowAudio()).toBe("—");
});

it.each<{ number: LibraryPositionNumber; label: string }>([
  { number: { kind: "index", position: 0, displayedNumber: "" }, label: "0" },
  {
    number: { kind: "index", position: 3, displayedNumber: " 0 " },
    label: " 0 ",
  },
  { number: { kind: "medium-index", medium: 0, position: 0 }, label: "0.0" },
  {
    number: {
      kind: "medium-index",
      medium: 2,
      position: 3,
      displayedNumber: " A1 ",
    },
    label: "2. A1 ",
  },
  { number: { kind: "sequence", medium: 2, position: 0 }, label: "00" },
  {
    number: {
      kind: "sequence",
      medium: 2,
      position: 3,
      displayedNumber: " ",
      multipleMedia: true,
    },
    label: "2.03",
  },
  {
    number: {
      kind: "sequence",
      medium: 2,
      position: 3,
      displayedNumber: " 0 ",
      multipleMedia: true,
    },
    label: "2.0",
  },
  {
    number: {
      kind: "sequence",
      medium: 2,
      position: 3,
      displayedNumber: " A1 ",
      multipleMedia: true,
    },
    label: "A1",
  },
  {
    number: { kind: "sequence", medium: 0, position: 3, multipleMedia: true },
    label: "03",
  },
  {
    number: {
      kind: "medium-sequence",
      medium: 2,
      position: 20,
      mediumPosition: 3,
      multipleMedia: true,
    },
    label: "2.03",
  },
  {
    number: {
      kind: "medium-sequence",
      medium: 2,
      position: 20,
      mediumPosition: 0,
      multipleMedia: true,
    },
    label: "20",
  },
  {
    number: {
      kind: "medium-sequence",
      medium: 2,
      position: 20,
      mediumPosition: 3,
      displayedNumber: " 01 ",
      multipleMedia: true,
    },
    label: " 01 ",
  },
])("preserves $number.kind numbering as '$label'", ({ number, label }) => {
  expect(formatLibraryPositionNumber(number)).toBe(label);
});

it("joins medium titles and numbering in catalog positions without normalizing internal spaces", () => {
  const index = { kind: "index", position: 0 } as const;
  expect(
    formatLibraryCatalogPosition(index, { title: "Disc 1", number: 1 }),
  ).toBe("Disc 1 · 0");
  expect(formatLibraryCatalogPosition(index, { title: "", number: 0 })).toBe(
    "0 · 0",
  );
  expect(formatLibraryCatalogPosition(index)).toBe("— · 0");
  expect(
    formatLibraryCatalogPosition(
      { ...index, displayedNumber: "  A1  " },
      { number: 1 },
    ),
  ).toBe("1 ·   A1");
});
