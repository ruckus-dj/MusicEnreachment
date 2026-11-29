import type { LibraryReleaseTrackResponse } from "../../api/generated/client.schemas";

/** The server confirms live availability; inventory paths alone don't prove it. */
export function libraryPositionSourceFacts(track: LibraryReleaseTrackResponse) {
  const sources = track.sources ?? [];
  const audio = track.source_audio;
  const properties = [
    audio?.bits_per_sample != null ? `${audio.bits_per_sample} bit` : null,
    audio?.sample_rate_hz != null ? `${audio.sample_rate_hz / 1000} kHz` : null,
    audio?.bit_rate != null ? `${audio.bit_rate} bit/s` : null,
  ].filter((fact) => fact !== null);

  return {
    sourceCount: sources.length,
    availableSourceCount:
      track.available_source_variant_count ??
      (sources.length === 0 ? 0 : undefined),
    properties: properties.length ? properties.join(" · ") : undefined,
  };
}
