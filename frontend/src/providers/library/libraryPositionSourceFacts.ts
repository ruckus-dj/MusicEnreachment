import type { LibrarySourceAudioResponse } from "../../api/generated/client.schemas";

/**
 * Source facts shared by release tracks and catalog positions. Release tracks
 * expose linked variants directly, while catalog positions report their count
 * and may not observe current availability at all.
 */
export type LibraryPositionSourceFactsInput = {
  /** Linked variants, when the caller reads them directly. */
  sources?: readonly unknown[] | null;
  /**
   * Linked variant total. Catalog positions always include it; release tracks
   * omit it and expose `sources` instead.
   */
  source_variant_count?: number;
  /** Omitted when the caller does not observe currently available variants. */
  available_source_variant_count?: number;
  /** Stored audio facts of the selected source; every field may be unknown. */
  source_audio?: LibrarySourceAudioResponse;
};

/** The server confirms live availability; inventory paths alone don't prove it. */
export function libraryPositionSourceFacts(
  position: LibraryPositionSourceFactsInput,
) {
  const sources = position.sources ?? [];
  const audio = position.source_audio;
  const properties = [
    audio?.bits_per_sample != null ? `${audio.bits_per_sample} bit` : null,
    audio?.sample_rate_hz != null ? `${audio.sample_rate_hz / 1000} kHz` : null,
    audio?.bit_rate != null ? `${audio.bit_rate} bit/s` : null,
  ].filter((fact) => fact !== null);

  return {
    sourceCount: position.source_variant_count ?? sources.length,
    // Release tracks always expose their linked variants, so an empty list
    // proves that nothing is available. Catalog summaries instead report a
    // count and leave the available side unknown until they observe it.
    availableSourceCount:
      position.available_source_variant_count ??
      (position.source_variant_count === undefined && sources.length === 0
        ? 0
        : undefined),
    properties: properties.length ? properties.join(" · ") : undefined,
  };
}
