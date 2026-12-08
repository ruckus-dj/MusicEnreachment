import { navidromeFields } from "../../../../ui/features/library/libraryTagComparisonFields";
import type { Locale } from "../../../../ui/i18n/types";
import {
  type MetadataMessageKey,
  metadataMessage,
  metadataMessageKeyFor,
} from "./metadataFieldMessages";

export { libraryTagComparisonFieldLabel as metadataFieldLabel } from "../../../../ui/features/library/libraryTagComparisonFields";
export { navidromeFields };

export type MetadataField = (typeof navidromeFields)[number];
export type MetadataScope = MetadataField["scope"];

const byKey = new Map(navidromeFields.map((field) => [field.key, field]));

export function fieldsForScope(scope: MetadataScope): MetadataField[] {
  return navidromeFields.filter((field) => field.scope === scope);
}

export function fieldByKey(key: string): MetadataField | undefined {
  return byKey.get(key);
}

const groupMessageKeys = {
  release: "group.release",
  recording: "group.recording",
  track: "group.track",
  audio: "group.audio",
  "recording artists": "group.recordingArtists",
  "release artists": "group.releaseArtists",
  roles: "group.roles",
  identifiers: "group.identifiers",
  works: "group.works",
  movement: "group.movement",
} as const satisfies Record<string, MetadataMessageKey>;

export function metadataGroupLabel(group: string, locale: Locale): string {
  const key = metadataMessageKeyFor(groupMessageKeys, group);
  return key ? metadataMessage(locale, key) : group;
}
