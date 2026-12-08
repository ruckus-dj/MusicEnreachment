/** Measurements of the selected source. Missing measurements are not zero. */
export type LibraryRowAudio = {
  bitsPerSample?: number | null;
  sampleRateHz?: number | null;
  bitRate?: number | null;
};

export function formatLibraryRowAudio(audio?: LibraryRowAudio | null): string {
  const facts = [
    audio?.bitsPerSample != null ? `${audio.bitsPerSample} bit` : null,
    audio?.sampleRateHz != null ? `${audio.sampleRateHz / 1000} kHz` : null,
    audio?.bitRate != null ? `${audio.bitRate} bit/s` : null,
  ].filter((fact) => fact !== null);
  return facts.length ? facts.join(" · ") : "—";
}

/** Raw numbering observations and the convention used by the row. */
export type LibraryPositionNumber = {
  position: number;
  displayedNumber?: string | null;
} & (
  | { kind: "index" }
  | { kind: "medium-index"; medium: number }
  | { kind: "sequence"; medium?: number; multipleMedia?: boolean }
  | {
      kind: "medium-sequence";
      medium?: number;
      mediumPosition?: number;
      multipleMedia: boolean;
    }
);

function padPosition(position: number): string {
  return String(position).padStart(2, "0");
}

export function formatLibraryPositionNumber(number: LibraryPositionNumber) {
  const { position, displayedNumber } = number;
  switch (number.kind) {
    case "index":
      return displayedNumber || String(position);
    case "medium-index":
      return `${number.medium}.${displayedNumber || position}`;
    case "sequence": {
      const display = displayedNumber?.trim() || padPosition(position);
      // Only numeric labels need disambiguation; labels like A1 are already qualified.
      return number.multipleMedia && number.medium && /^\d+$/.test(display)
        ? `${number.medium}.${display}`
        : display;
    }
    case "medium-sequence":
      if (displayedNumber) return displayedNumber;
      return number.multipleMedia && number.mediumPosition
        ? `${number.medium}.${padPosition(number.mediumPosition)}`
        : padPosition(number.mediumPosition || position);
  }
}

export function formatLibraryCatalogPosition(
  number: LibraryPositionNumber,
  medium?: { number?: number; title?: string | null },
) {
  const mediumLabel = medium?.title || medium?.number?.toString() || "—";
  return `${mediumLabel} · ${formatLibraryPositionNumber(number)}`.trim();
}
