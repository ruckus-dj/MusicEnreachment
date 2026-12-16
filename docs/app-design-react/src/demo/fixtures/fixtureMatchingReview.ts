import type { MatchingAutomaticHistory } from "../../ui/features/matching/MatchingAutomaticHistoryView";
import type { SourceInspectorTechnicalResult } from "../../ui/features/sources/sourceInspectorModel";
import type { SourceFile } from "../providers/library/catalogData";

const histories = new Map<string, MatchingAutomaticHistory>([
  [
    "paper-orbits",
    {
      revision: "paper-orbits:1",
      status: "no_results",
      stages: [
        {
          stage: "artist",
          query: "Paper Orbits",
          count: 0,
          reason: "artist_search_no_results",
        },
      ],
    },
  ],
  [
    "north",
    {
      revision: "north:1",
      status: "review",
      stages: [
        { stage: "artist", query: "Mira Vale", count: 1 },
        { stage: "album", query: "Northern Lines", count: 3 },
        { stage: "layout", count: 1 },
      ],
    },
  ],
  [
    "hours",
    {
      revision: "hours:1",
      status: "review",
      stages: [
        { stage: "artist", query: "Arden Trio", count: 1 },
        { stage: "album", query: "Small Hours", count: 1 },
        { stage: "layout", count: 1 },
      ],
    },
  ],
]);

export function fixtureMatchingHistory(
  groupId: string,
): MatchingAutomaticHistory {
  return (
    histories.get(groupId) ?? {
      revision: "",
      status: "not_started",
      stages: [],
    }
  );
}

const analyzedFile = /^(?:paper-f[12]|(?:north|hours|mix)-f\d+|north-extra)$/;

/** These synthetic Matching files enter the workflow with captured analysis. */
export function fixtureMatchingProbe(
  file?: SourceFile,
): SourceInspectorTechnicalResult | undefined {
  if (!file || !analyzedFile.test(file.id)) return undefined;
  const codec = file.codec.toLowerCase();
  const container = {
    name: codec,
    longName: file.codec,
    durationMs: file.duration * 1000,
  };
  const streams = [
    {
      index: 0,
      codecName: codec,
      durationMs: container.durationMs,
      sampleRateHz: file.sampleRate ?? undefined,
      bitsPerSample: codec === "mp3" ? undefined : (file.bits ?? undefined),
      channels: 2,
      channelLayout: "stereo",
    },
  ];
  return {
    inspectedAt: "2026-09-26T10:20:00Z",
    ffprobeVersion: "demo",
    analysisPolicyVersion: 1,
    container,
    streams,
    tags: Object.entries(file.tags).map(([key, values]) => ({ key, values })),
    rawJson: { container, streams, tags: file.tags },
  };
}
