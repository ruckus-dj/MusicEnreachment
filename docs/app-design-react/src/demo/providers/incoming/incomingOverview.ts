import type { IncomingGroupName } from "../../../ui/features/incoming/IncomingListModel";
import type { IncomingFiles, IncomingGroup } from "./incomingModel";

type IncomingOverviewPath = {
  key: string;
  path: string;
  root?: string;
};

type IncomingOverviewRow = {
  group: IncomingGroup;
  name: IncomingGroupName;
  memberCount: number;
  pathCount: number;
  readyCount: number;
  paths: IncomingOverviewPath[];
  folderPaths: string[];
};

type FolderEvidence = {
  root: string;
  configured: boolean;
  parent: string;
  members: number;
  primaryMembers: number;
};

type GroupEvidence = {
  album?: string;
  folder?: string;
  path?: string;
  qualifiedPath?: string;
  sortFolder?: FolderEvidence;
  otherFiles: number;
};

type SourceLocation = {
  relative: string;
  root?: string;
  qualified: string;
};

const folded = (value: string) => value.normalize("NFC").toLowerCase();
const natural = new Intl.Collator("en", { numeric: true });

function naturalCompare(a: string, b: string) {
  return natural.compare(a, b) || (a < b ? -1 : a > b ? 1 : 0);
}

function naturalPathCompare(a: string, b: string) {
  const left = a.split("/").filter(Boolean);
  const right = b.split("/").filter(Boolean);
  const depth = Math.min(left.length, right.length);
  for (let index = 0; index < depth; index++) {
    const compared = naturalCompare(left[index], right[index]);
    if (compared) return compared;
  }
  return left.length - right.length;
}

function representativeFolder(folders: Iterable<FolderEvidence>) {
  let representative: FolderEvidence | undefined;
  for (const folder of folders) {
    if (
      !representative ||
      (representative.members - folder.members ||
        representative.primaryMembers - folder.primaryMembers ||
        compareFolders(folder, representative)) < 0
    ) {
      representative = folder;
    }
  }
  return representative;
}

function compareFolders(a?: FolderEvidence, b?: FolderEvidence) {
  // Groups without source paths follow every located group.
  if (!a || !b) return a ? -1 : b ? 1 : 0;
  return (
    Number(b.configured) - Number(a.configured) ||
    naturalCompare(a.root, b.root) ||
    naturalPathCompare(a.parent, b.parent) ||
    naturalCompare(a.parent, b.parent)
  );
}

function normalizeRoot(path: string) {
  return path.replace(/\\/g, "/").replace(/\/+$/, "");
}

function commonDirectory(paths: string[]) {
  const parts = paths.map((path) =>
    path.replace(/\\/g, "/").split("/").filter(Boolean),
  );
  if (!parts.length) return "";
  const directory: string[] = [];
  const depth = Math.min(...parts.map((item) => Math.max(0, item.length - 1)));
  for (let index = 0; index < depth; index++) {
    const segment = parts[0][index];
    if (!parts.every((item) => item[index] === segment)) break;
    directory.push(segment);
  }
  return directory.length ? `/${directory.join("/")}` : "";
}

function sourceLocation(path: string, roots: string[]): SourceLocation {
  const normalized = path.replace(/\\/g, "/");
  const root = roots.find(
    (item) => normalized === item || normalized.startsWith(`${item}/`),
  );
  return root
    ? {
        relative: normalized.slice(root.length + 1),
        root,
        qualified: normalized,
      }
    : { relative: normalized, qualified: normalized };
}

const parentOf = (path: string) =>
  path.slice(0, Math.max(0, path.lastIndexOf("/")));

function groupEvidence(
  group: IncomingGroup,
  files: IncomingFiles,
  roots: string[],
  hasConfiguredRoots: boolean,
): GroupEvidence {
  const memberIds = [...new Set(group.fileIds)];
  const albums = new Map<string, string>();
  const folders = new Map<string, { label: string; members: number }>();
  const sortFolders = new Map<string, FolderEvidence>();
  const paths: SourceLocation[] = [];
  for (const id of memberIds) {
    const file = files[id];
    for (const [tag, values] of Object.entries(file?.tags ?? {})) {
      if (tag.trim().toUpperCase() !== "ALBUM") continue;
      for (const raw of values ?? []) {
        const title = raw.trim();
        const key = folded(title);
        if (key && !albums.has(key)) albums.set(key, title);
      }
    }
    const primary = file?.path ? sourceLocation(file.path, roots) : undefined;
    const seen = new Set<string>();
    const sortSeen = new Set<string>();
    for (const location of file?.locations ?? []) {
      const source = sourceLocation(location.path, roots);
      const parent = parentOf(source.relative);
      const key = `${location.rootId}:${parent}`;
      if (!seen.has(key)) {
        seen.add(key);
        folders.set(key, {
          label: parent || source.root || "",
          members: (folders.get(key)?.members ?? 0) + 1,
        });
      }
      // Sort-only identity: a matched configured root path is stronger
      // evidence than the location's root ID. Without one, keep the root ID
      // so equal relative folders on different roots stay distinct.
      const root = hasConfiguredRoots ? source.root : undefined;
      const sortParent = root ? parent : parentOf(source.qualified);
      const sortKey = JSON.stringify([
        root ?? null,
        root ? null : location.rootId,
        sortParent,
      ]);
      if (source.qualified && !sortSeen.has(sortKey)) {
        sortSeen.add(sortKey);
        const existing = sortFolders.get(sortKey);
        const primaryMatch =
          primary &&
          (root
            ? primary.root === root && parentOf(primary.relative) === sortParent
            : parentOf(primary.qualified) === sortParent)
            ? 1
            : 0;
        if (existing) {
          existing.members += 1;
          existing.primaryMembers += primaryMatch;
        } else {
          sortFolders.set(sortKey, {
            root: root ?? location.rootId,
            configured: Boolean(root),
            parent: sortParent,
            members: 1,
            primaryMembers: primaryMatch,
          });
        }
      }
      paths.push(source);
    }
  }
  paths.sort(
    (a, b) =>
      a.relative.localeCompare(b.relative, "en") ||
      a.qualified.localeCompare(b.qualified, "en"),
  );
  const rootedPaths = paths.filter((item) => item.root);
  const first = rootedPaths[0] ?? paths[0];
  const commonFolders = [...folders.values()].filter(
    (folder) => folder.members === memberIds.length,
  );
  const commonFolder =
    memberIds.length > 1 && commonFolders.length === 1
      ? commonFolders[0].label
      : undefined;
  return {
    album: albums.size === 1 ? albums.values().next().value : undefined,
    folder: commonFolder || undefined,
    path: first?.relative,
    qualifiedPath: first?.qualified,
    sortFolder: representativeFolder(sortFolders.values()),
    otherFiles: Math.max(0, memberIds.length - 1),
  };
}

export function incomingOverviewRows(
  groups: IncomingGroup[],
  files: IncomingFiles,
  sourceRoots: readonly string[] = [],
): IncomingOverviewRow[] {
  const configuredRoots = [...new Set(sourceRoots.map(normalizeRoot))]
    .filter(Boolean)
    .sort((a, b) => b.length - a.length);
  // The standalone prototype has no API-provided relative paths. Prefer the
  // configured source roots; fall back to one derived from the demo queue
  // paths when the caller has no root metadata.
  const fallbackRoot = commonDirectory(
    groups.flatMap((group) =>
      [...new Set(group.fileIds)].flatMap((id) => {
        const path = files[id]?.path;
        return path ? [path] : [];
      }),
    ),
  );
  const roots =
    configuredRoots.length > 0
      ? configuredRoots
      : fallbackRoot
        ? [fallbackRoot]
        : [];
  const evidence = groups.map((group) =>
    groupEvidence(group, files, roots, configuredRoots.length > 0),
  );
  const counts = new Map<string, number>();
  for (const item of evidence) {
    const text = item.album ?? item.folder ?? item.path;
    if (text) counts.set(folded(text), (counts.get(folded(text)) ?? 0) + 1);
  }
  const order = groups.map((_, index) => index);
  order.sort(
    (a, b) =>
      compareFolders(evidence[a].sortFolder, evidence[b].sortFolder) || a - b,
  );
  return order.map((index) => {
    const group = groups[index];
    const item = evidence[index];
    const text = item.album ?? item.folder ?? item.path;
    const duplicate = Boolean(text && (counts.get(folded(text)) ?? 0) > 1);
    const name = {
      album: item.album,
      path: duplicate
        ? item.qualifiedPath
        : item.album
          ? undefined
          : (item.folder ?? item.path),
      otherFiles:
        !item.album && (!item.folder || duplicate) ? item.otherFiles : 0,
    };
    const memberIds = [...new Set(group.fileIds)];
    const paths = new Map<string, IncomingOverviewPath>();
    const folderPaths = new Set<string>();
    for (const id of memberIds) {
      for (const location of files[id]?.locations ?? []) {
        const key = `${location.rootId}:${location.path}`;
        if (paths.has(key)) continue;
        const source = sourceLocation(location.path, roots);
        const folder = parentOf(source.qualified);
        if (folder) folderPaths.add(folder);
        paths.set(key, { key, path: source.relative, root: source.root });
      }
    }
    return {
      group,
      name,
      memberCount: memberIds.length,
      pathCount: paths.size,
      readyCount: memberIds.filter(
        (id) =>
          Boolean(files[id]?.available) &&
          Boolean(files[id]?.locations?.length),
      ).length,
      paths: [...paths.values()],
      folderPaths: [...folderPaths],
    };
  });
}
