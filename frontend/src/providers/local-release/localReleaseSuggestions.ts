import type { IncomingFileResponse } from "../../api/generated/client.schemas";

function tagValues(
  tags: IncomingFileResponse["tags"] | undefined,
  key: string,
) {
  const entries = Object.entries(tags ?? {}).filter(
    ([tag]) => tag.trim().toUpperCase().replace(/[ _]/g, "") === key,
  );
  if (entries.length) return entries.flatMap(([, values]) => values ?? []);
}

export function fileTagValues(file: IncomingFileResponse, key: string) {
  return (tagValues(file.display_tags, key) ?? tagValues(file.tags, key) ?? [])
    .map((value) => value.trim())
    .filter(Boolean);
}

export function uniqueTag(files: readonly IncomingFileResponse[], key: string) {
  const distinct = new Map<string, string>();
  for (const file of files) {
    for (const value of fileTagValues(file, key)) {
      distinct.set(value.normalize("NFC").toLowerCase(), value);
    }
  }
  if (!distinct.size) return undefined;
  return distinct.size === 1 ? distinct.values().next().value : "";
}

export function localReleaseSuggestions(
  files: readonly IncomingFileResponse[],
) {
  // A track artist can seed a single-file search, not an entire compilation.
  return {
    artist:
      uniqueTag(files, "ALBUMARTIST") ??
      (files.length === 1 ? uniqueTag(files, "ARTIST") : undefined) ??
      "",
    title: uniqueTag(files, "ALBUM") ?? "",
  };
}
