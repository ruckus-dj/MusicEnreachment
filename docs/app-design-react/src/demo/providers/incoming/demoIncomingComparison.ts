import type {
  IncomingComparisonField,
  IncomingComparisonFile,
  IncomingTagComparison,
  IncomingTagComparisonSource,
} from "../../../ui/features/incoming/incomingTagComparisonModel";
import {
  compareSourceFiles,
  readSourceTrackOrder,
} from "../../../ui/features/matching/sourceFileOrder";
import type { Locale } from "../../../ui/i18n/types";
import type { IncomingGroup, SourceFile } from "./incomingModel";

type DemoGroup = Pick<IncomingGroup, "id" | "title" | "fileIds"> & {
  manual?: boolean;
};
type DemoFile = Pick<SourceFile, "name" | "path" | "locations"> & {
  tags?: IncomingComparisonFile["tags"];
  displayTags?: IncomingComparisonFile["displayTags"];
  correction?: IncomingComparisonFile["correction"];
};
type Values = Partial<Record<IncomingComparisonField, string[]>>;

const aliases = {
  disc: ["DISCNUMBER", "DISC", "DISC NUMBER", "DISC_NUMBER", "PARTNUMBER"],
  track: ["TRACKNUMBER", "TRACK", "TRACK NUMBER", "TRACK_NUMBER"],
  title: ["TITLE"],
  artist: ["ARTIST"],
  albumArtist: ["ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST"],
  album: ["ALBUM"],
  date: ["DATE", "YEAR", "ALBUMDATE"],
  catalog: ["CATALOGNUMBER", "CATALOG", "CATALOG NO"],
  country: ["RELEASECOUNTRY", "RELEASE_COUNTRY", "COUNTRY"],
  releaseMBID: ["MUSICBRAINZ_ALBUMID", "MUSICBRAINZ_RELEASEID", "RELEASEMBID"],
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

function project(tags: NonNullable<DemoFile["tags"]>): Values {
  const entries = Object.entries(tags).map(
    ([tag, values]) => [tag.trim().toUpperCase(), values] as const,
  );
  return Object.fromEntries(
    fields.map((key) => [
      key,
      entries.flatMap(([tag, values]) =>
        aliases[key].includes(tag)
          ? (values ?? []).filter((value) => value.trim())
          : [],
      ),
    ]),
  );
}

function values(tags: Values | undefined, field: IncomingComparisonField) {
  return tags?.[field] ?? [];
}

function same(left: readonly string[], right: readonly string[]) {
  return left.length === right.length && left.every((v, i) => v === right[i]);
}

const groupValue = (value: string) =>
  value.trim().normalize("NFC").toLowerCase();

function groupingSummary(rows: readonly (Values | undefined)[]) {
  const usesArtist = rows.some(
    (row) => !values(row, "albumArtist").length && values(row, "artist").length,
  );
  const keys = rows.map((row) =>
    editionFields.map((field) => {
      const fieldValues = values(row, field);
      return field === "albumArtist" && !fieldValues.length
        ? values(row, "artist")
        : fieldValues;
    }),
  );
  const [first] = keys;
  const conflict = keys.some(
    ([releaseIds]) => new Set(releaseIds.map(groupValue)).size > 1,
  );
  const uniform =
    rows.every(Boolean) &&
    keys.every((key) =>
      key.every((part, i) =>
        same(part.map(groupValue), first[i].map(groupValue)),
      ),
    );
  return { usesArtist, conflict, key: uniform ? first : undefined };
}

function folders(file?: DemoFile) {
  const locations = file?.locations?.length
    ? file.locations
    : file?.path
      ? [{ rootId: "", path: file.path }]
      : [];
  return locations.flatMap(({ rootId, path }) => {
    if (!path) return [];
    const normalized = path.replace(/\\/g, "/");
    const separator = normalized.lastIndexOf("/");
    const folder =
      separator === 0 ? "/" : normalized.slice(0, Math.max(separator, 0));
    return [{ key: JSON.stringify([rootId, folder]), folder: folder || "." }];
  });
}

/** Project the current synthetic snapshot; do not infer historical decisions. */
export function demoIncomingComparison({
  groupId,
  groups,
  files,
  locale,
  names,
}: {
  groupId: string;
  groups: readonly DemoGroup[];
  files: Readonly<Record<string, DemoFile | undefined>>;
  locale: Locale;
  names?: ReadonlyMap<string, string>;
}): IncomingTagComparisonSource {
  return {
    read(): IncomingTagComparison {
      const group = groups.find(({ id }) => id === groupId);
      if (!group) return { files: [], neighbors: [] };
      const collator = new Intl.Collator(locale, {
        numeric: true,
        sensitivity: "base",
      });
      const projected = [...new Set(group.fileIds)]
        .map((id) => {
          const file = files[id];
          const tags = file?.tags;
          const raw = tags ? project(tags) : undefined;
          const displayed =
            tags && file.displayTags
              ? project({ ...tags, ...file.displayTags })
              : raw;
          return {
            id,
            order: {
              name: file?.name ?? id,
              ...readSourceTrackOrder(
                Object.fromEntries(
                  Object.entries(tags ?? {}).map(([key, value]) => [
                    key,
                    value ?? [],
                  ]),
                ),
              ),
            },
            tags,
            displayTags: file?.displayTags,
            correction: file?.correction,
            raw,
            displayed,
          };
        })
        .sort((a, b) =>
          compareSourceFiles(a.order, b.order, "track", collator),
        );
      const available = projected.filter(({ displayed }) => displayed);
      const different = new Set(
        fields.filter((field) =>
          available.some(
            ({ displayed }) =>
              !same(
                values(available[0]?.displayed, field),
                values(displayed, field),
              ),
          ),
        ),
      );

      const currentFolders = new Map(
        projected.flatMap(({ id }) =>
          folders(files[id]).map(({ key, folder }) => [key, folder] as const),
        ),
      );
      const neighbors: IncomingTagComparison["neighbors"][number][] = [];
      for (const [folderKey, folder] of currentFolders) {
        const inFolder = (id: string) =>
          folders(files[id]).some(({ key }) => key === folderKey);
        const current = groupingSummary(
          projected.filter(({ id }) => inFolder(id)).map(({ raw }) => raw),
        );
        for (const other of groups) {
          if (other.id === groupId) continue;
          const members = [...new Set(other.fileIds)].filter(inFolder);
          if (!members.length) continue;
          const neighbor = groupingSummary(
            members.map((id) => {
              const tags = files[id]?.tags;
              return tags ? project(tags) : undefined;
            }),
          );
          const reason =
            group.manual || other.manual
              ? "manual"
              : current.conflict || neighbor.conflict
                ? "conflict"
                : current.key && neighbor.key
                  ? "fields"
                  : "unavailable";
          neighbors.push({
            key: JSON.stringify([folderKey, other.id]),
            name: names?.get(other.id) ?? other.title,
            folder,
            reason,
            currentUsesArtist: current.usesArtist,
            neighborUsesArtist: neighbor.usesArtist,
            differences:
              reason === "fields"
                ? editionFields.flatMap((key, index) => {
                    const left = current.key?.[index] ?? [];
                    const right = neighbor.key?.[index] ?? [];
                    return same(left.map(groupValue), right.map(groupValue))
                      ? []
                      : [{ key, current: left, neighbor: right }];
                  })
                : [],
          });
        }
      }

      return {
        files: projected.map(({ raw, displayed, order, ...file }) => ({
          ...file,
          name: order.name,
          fields: fields.map((key) => ({
            key,
            values: values(displayed, key),
            different: different.has(key),
            corrected: !same(values(raw, key), values(displayed, key)),
          })),
          fallbackArtist:
            !raw?.albumArtist?.length && raw?.artist?.length
              ? raw.artist
              : undefined,
        })),
        neighbors,
      };
    },
  };
}
