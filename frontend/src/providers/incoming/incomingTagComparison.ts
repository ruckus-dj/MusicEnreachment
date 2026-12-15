import type {
  IncomingFileResponse,
  IncomingGroupResponse,
} from "../../api/generated/client.schemas";
import type {
  IncomingComparisonField,
  IncomingTagComparison,
} from "../../ui/features/incoming/incomingTagComparisonModel";
import { compareSourceFiles } from "../../ui/features/matching/sourceFileOrder";
import type { Locale } from "../../ui/i18n/types";
import {
  incomingSourceFileName,
  readIncomingSourceTrackOrder,
} from "./apiMatchingSources";
import { useIncomingTagEncodingReview } from "./IncomingTagEncodingReview";

// Keep the edition aliases aligned with incoming_grouping.go. The other
// fields are displayed for comparison but do not participate in that key.
const aliases = {
  disc: ["DISCNUMBER", "DISC", "DISC NUMBER", "DISC_NUMBER", "PARTNUMBER"],
  track: ["TRACKNUMBER", "TRACK", "TRACK NUMBER", "TRACK_NUMBER"],
  title: ["TITLE"],
  artist: ["ARTIST"],
  albumArtist: ["ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST"],
  album: ["ALBUM"],
  date: ["DATE", "YEAR", "ALBUMDATE"],
  catalog: ["CATALOGNUMBER", "CATALOG", "CATALOG NO"],
  country: [
    "RELEASECOUNTRY",
    "RELEASE_COUNTRY",
    "MUSICBRAINZ ALBUM RELEASE COUNTRY",
    "MUSICBRAINZ_RELEASECOUNTRY",
    "MUSICBRAINZ_ALBUM_RELEASE_COUNTRY",
  ],
  releaseMBID: [
    "RELEASEMBID",
    "MUSICBRAINZ_ALBUMID",
    "MUSICBRAINZ ALBUM ID",
    "MUSICBRAINZ_ALBUM_ID",
    "MUSICBRAINZ_RELEASEID",
    "MUSICBRAINZ RELEASE ID",
    "MUSICBRAINZ_RELEASE_ID",
    "MUSICBRAINZ_RELEASEMBID",
  ],
  isrc: ["ISRC"],
} satisfies Record<IncomingComparisonField, string[]>;
const fields = Object.keys(aliases) as IncomingComparisonField[];
const editionFields = [
  "releaseMBID",
  "albumArtist",
  "album",
  "date",
  "catalog",
  "country",
] as const;
const fieldByAlias = new Map(
  fields.flatMap((field) =>
    aliases[field].map((alias) => [alias, field] as const),
  ),
);
const collatorOptions = { numeric: true, sensitivity: "base" } as const;
const collators: Record<Locale, Intl.Collator> = {
  en: new Intl.Collator("en", collatorOptions),
  ru: new Intl.Collator("ru", collatorOptions),
};

type Tags = IncomingFileResponse["tags"];
type Values = Partial<Record<IncomingComparisonField, string[]>>;

function trimTag(value: string) {
  // Go's strings.TrimSpace uses Unicode White_Space, not JS String.trim.
  return value.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "");
}

function tagAlias(key: string) {
  // Go uses simple uppercase mappings. An expansion such as ﬆ -> ST must
  // not turn a non-ASCII spelling into one of the ASCII aliases.
  return Array.from(trimTag(key), (char) => {
    const upper = char.toUpperCase();
    return upper.length === 1 ? upper : char;
  }).join("");
}

function projectTags(tags: Tags) {
  const result: Values = {};
  for (const key of Object.keys(tags).sort()) {
    const field = fieldByAlias.get(tagAlias(key));
    if (!field) continue;
    const values = tags[key]?.filter((value) => trimTag(value));
    if (values?.length) {
      result[field] ??= [];
      result[field].push(...values);
    }
  }
  return result;
}

function sameValues(left: readonly string[], right: readonly string[]) {
  return (
    left.length === right.length && left.every((value, i) => value === right[i])
  );
}

function normalizeMBID(value: string) {
  if (/^[0-9a-f]{32}$/.test(value)) {
    return `${value.slice(0, 8)}-${value.slice(8, 12)}-${value.slice(12, 16)}-${value.slice(16, 20)}-${value.slice(20)}`;
  }
  let id = value;
  if (value.length === 45 && value.startsWith("urn:uuid:")) {
    id = value.slice(9);
  } else if (
    value.length === 38 &&
    value.charCodeAt(0) < 128 &&
    value.charCodeAt(37) < 128
  ) {
    // google/uuid Parse examines only the middle 36 bytes in this form.
    id = value.slice(1, -1);
  }
  return /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(id)
    ? id
    : undefined;
}

function foldTag(value: string) {
  // Fold each code point (not the whole word, which would contextualize sigma).
  return Array.from(trimTag(value).normalize("NFC"), (char) => {
    if (char === "ı") return char;
    if (char === "ẞ") return "ss";
    return char.toUpperCase().toLowerCase();
  }).join("");
}

function groupingKey(raw: Values) {
  return editionFields.map((field) => {
    const original =
      field === "albumArtist" ? (raw.albumArtist ?? raw.artist) : raw[field];
    const values = new Map<string, string>();
    for (const value of original ?? []) {
      const folded = foldTag(value);
      const key = field === "releaseMBID" ? normalizeMBID(folded) : folded;
      if (key && !values.has(key)) values.set(key, value);
    }
    return [...values].map(([key, text]) => ({ key, text }));
  });
}

function commonKey(
  ids: readonly string[],
  raw: (id: string) => Values | undefined,
) {
  let key: ReturnType<typeof groupingKey> | undefined;
  let conflict = false;
  let usesArtist = false;
  let uniform = true;
  for (const id of ids) {
    const values = raw(id);
    if (!values) {
      uniform = false;
      continue;
    }
    usesArtist ||= !values.albumArtist && Boolean(values.artist);
    const next = groupingKey(values);
    if (next[0].length > 1) conflict = true;
    if (
      key?.some(
        (values, i) =>
          !sameValues(
            values.map((value) => value.key),
            next[i].map((value) => value.key),
          ),
      )
    )
      uniform = false;
    key ??= next;
  }
  return { key: uniform ? key : undefined, conflict, usesArtist };
}

type Folder = { key: string; path: string; groups: Map<string, string[]> };

function directFolder(relativePath: string) {
  // Match validateIncomingLocation and incomingDirectFolder: POSIX Clean
  // before Dir; only slash is a separator, and paths may not escape the root.
  if (!relativePath || relativePath.startsWith("/")) return undefined;
  const parts: string[] = [];
  for (const part of relativePath.split("/")) {
    if (!part || part === ".") continue;
    if (part === "..") {
      if (parts.length === 0) return undefined;
      parts.pop();
    } else {
      parts.push(part);
    }
  }
  parts.pop();
  return parts.join("/");
}

export function incomingTagComparisons(
  groups: readonly IncomingGroupResponse[],
  files: ReadonlyMap<string, IncomingFileResponse>,
) {
  const groupsById = new Map(groups.map((group) => [group.id, group]));
  const folders = new Map<string, Folder>();
  const foldersByGroup = new Map<string, Set<Folder>>();
  function members(group: IncomingGroupResponse) {
    return [
      ...new Set([...(group.members ?? []), ...(group.unready_members ?? [])]),
    ];
  }
  for (const group of groups) {
    const groupFolders = new Set<Folder>();
    foldersByGroup.set(group.id, groupFolders);
    for (const id of members(group)) {
      const seen = new Set<Folder>();
      for (const location of files.get(id)?.locations ?? []) {
        if (!location.root_id) continue;
        const directory = directFolder(location.relative_path);
        if (directory === undefined) continue;
        const key = JSON.stringify([location.root_id, directory]);
        let folder = folders.get(key);
        if (!folder) {
          const root = location.configured_path || location.inventory_path;
          folder = {
            key,
            path: directory
              ? [root.replace(/\/$/, ""), directory].join("/")
              : root || ".",
            groups: new Map(),
          };
          folders.set(key, folder);
        }
        if (seen.has(folder)) continue;
        seen.add(folder);
        groupFolders.add(folder);
        const folderMembers = folder.groups.get(group.id);
        if (folderMembers) folderMembers.push(id);
        else folder.groups.set(group.id, [id]);
      }
    }
  }

  return (
    groupId: string,
    names: ReadonlyMap<string, string>,
    locale: Locale,
  ): IncomingTagComparison => {
    const group = groupsById.get(groupId);
    if (!group) return { files: [], neighbors: [] };
    const rawById = new Map<string, Values>();
    function raw(id: string) {
      const tags = files.get(id)?.tags;
      if (!tags) return undefined;
      let values = rawById.get(id);
      if (!values) {
        values = projectTags(tags);
        rawById.set(id, values);
      }
      return values;
    }
    const projected = members(group)
      .map((id) => {
        const file = files.get(id);
        const tags = file?.tags;
        const path = file?.locations?.[0]?.relative_path;
        const fileName = incomingSourceFileName(path);
        const original = raw(id);
        const readable =
          file?.display_tags && tags
            ? projectTags({ ...tags, ...file.display_tags })
            : original;
        return {
          id,
          path,
          fileName,
          name: path || readable?.title?.[0] || "",
          ...readIncomingSourceTrackOrder(tags),
          tags,
          displayTags: file?.display_tags,
          correction: file?.tag_correction,
          original,
          readable,
        };
      })
      .sort((a, b) => compareSourceFiles(a, b, "track", collators[locale]));
    const available = projected.filter((file) => file.readable);
    const different = new Set(
      fields.filter((field) => {
        const first = available[0]?.readable?.[field] ?? [];
        return available.some(
          (file) => !sameValues(first, file.readable?.[field] ?? []),
        );
      }),
    );

    const neighbors: IncomingTagComparison["neighbors"][number][] = [];
    for (const folder of foldersByGroup.get(groupId) ?? []) {
      const current = commonKey(folder.groups.get(groupId) ?? [], raw);
      for (const [id, ids] of folder.groups) {
        if (id === groupId) continue;
        const neighbor = commonKey(ids, raw);
        const manual = group.manual || groupsById.get(id)?.manual;
        const reason = manual
          ? "manual"
          : current.conflict || neighbor.conflict
            ? "conflict"
            : current.key && neighbor.key
              ? "fields"
              : "unavailable";
        const differences =
          reason === "fields"
            ? editionFields.flatMap((key, index) => {
                const left = current.key?.[index] ?? [];
                const right = neighbor.key?.[index] ?? [];
                return sameValues(
                  left.map(({ key }) => key),
                  right.map(({ key }) => key),
                )
                  ? []
                  : [
                      {
                        key,
                        current: left.map(({ text }) => text),
                        neighbor: right.map(({ text }) => text),
                      },
                    ];
              })
            : [];
        neighbors.push({
          key: JSON.stringify([folder.key, id]),
          name: names.get(id) ?? "",
          folder: folder.path,
          reason,
          differences,
          currentUsesArtist: current.usesArtist,
          neighborUsesArtist: neighbor.usesArtist,
        });
      }
    }
    return {
      files: projected.map(({ readable, original, ...file }) => ({
        ...file,
        fields: fields.map((key) => ({
          key,
          values: readable?.[key] ?? [],
          different: different.has(key),
          corrected: !sameValues(original?.[key] ?? [], readable?.[key] ?? []),
        })),
        fallbackArtist:
          original && !original.albumArtist ? original.artist : undefined,
      })),
      neighbors,
    };
  };
}

export function incomingComparisonEncoding(groupId: string, disabled: boolean) {
  return {
    key: groupId,
    useModel: useIncomingTagEncodingReview.bind(null, { groupId, disabled }),
  };
}
