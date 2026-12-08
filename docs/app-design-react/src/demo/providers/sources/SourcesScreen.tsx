import type { Dispatch, SetStateAction } from "react";
import type { SourceInventoryModel } from "../../../ui/features/sources/SourceInventoryOutlet";
import type { SourceRegistrationCommands } from "../../../ui/features/sources/SourceRegistrationView";
import type { SourceRootListRow } from "../../../ui/features/sources/SourceRootList";
import type {
  SourcesPage,
  SourcesReaders,
} from "../../../ui/features/sources/SourcesRouteOutlet";
import type {
  SourceRootRemovalModel,
  SourceRootUpdate,
} from "../../../ui/features/sources/sourceRootCommands";
import {
  sourceLocationHref,
  sourcesHref,
} from "../../../ui/features/sources/sourcesRoute";
import {
  browseDemoDirectory,
  demoDirectoryStart,
} from "../../fixtures/directoryBrowseDemo";
import { useI18n } from "../demoPreferences";
import { incomingGroupsListHref } from "../incoming/incomingGroupsRoute";
import type { SourceFiles } from "../library/catalogData";
import { overlapsAnyDemoPath } from "./demoPathValidation";
import {
  type SourceArtifactCleanupDemoExecution,
  sourceArtifactCleanupDemoModel,
} from "./sourceArtifactCleanupDemoProvider";
import { sourceInspectorDemoProvider } from "./sourceInspectorDemoProvider";
import {
  inventoryPathStale,
  retainedInventoryLocations,
  rootLocations,
} from "./sourceInventory";
import {
  type SourceMessageKey,
  sourceMessage,
  sourcesMessages,
} from "./sourceInventoryMessages";
import {
  canRemoveSourceRoot,
  removeRootProcessingState,
  type SourceProcessingState,
} from "./sourceProcessingModel";
import type { SourceScanDemoProvider } from "./useSourceScanDemoProvider";

type Mode = "in_place" | "staged";
export interface SourceRoot {
  id: string;
  name: string;
  path: string;
  mode: Mode;
  available: boolean | null;
  checked: string;
  /** Set only after an explicit successful scan in this prototype session. */
  lastSuccessfulScanAt?: string;
  /** Inventory generation recorded by that same scan. */
  inventoryCount?: number;
  /** Folder whose successful scan produced the current inventory. */
  inventoryPath?: string;
  /** The retained inventory covers only locations inside that scanned folder. */
  fixturePath?: string;
  /** The inventory still belongs to a previous folder until the next scan. */
}
export const initialSourceRoots: SourceRoot[] = [
  {
    id: "root-inbox",
    name: "Входящие",
    path: "/mnt/inbox",
    mode: "staged",
    available: true,
    checked: "26.09.2026 10:20",
  },
  {
    id: "root-library",
    name: "Музыкальная библиотека",
    path: "/mnt/music",
    mode: "in_place",
    available: true,
    checked: "26.09.2026 10:20",
  },
  {
    id: "root-backup",
    name: "Резервный источник",
    path: "/mnt/backup",
    mode: "in_place",
    available: true,
    checked: "26.09.2026 10:20",
  },
  {
    id: "root-archive",
    name: "Архивный диск",
    path: "/mnt/archive",
    mode: "in_place",
    available: false,
    checked: "25.09.2026 18:40",
  },
];

function removalSnapshot(root: SourceRoot, files: SourceFiles) {
  const locations = rootLocations(files, root.id)
    .map((location) => location.id)
    .sort();
  return {
    id: root.id,
    path: root.path,
    locationCount: locations.length,
    inventoryRevision: JSON.stringify([
      root.inventoryPath,
      root.lastSuccessfulScanAt,
      locations,
    ]),
  };
}

function readDemoSourceInventory(
  root: SourceRoot,
  files: SourceFiles,
  processing: SourceProcessingState,
): SourceInventoryModel {
  const path = root.inventoryPath ?? root.path;
  const prefix = path ? `${path.replace(/\/+$/, "")}/` : undefined;
  const rootFiles = processing.files.filter((file) => file.rootId === root.id);
  return {
    path,
    unpublished: !root.lastSuccessfulScanAt,
    rows: retainedInventoryLocations(files, root).map((location) => {
      const observed = rootFiles.find(
        (item) => item.id === `${root.id}:${location.id}`,
      );
      const step = observed?.steps.find(
        (item) => item.id === "audio_inspection",
      );
      return {
        id: location.id,
        path:
          prefix && location.path.startsWith(prefix)
            ? location.path.slice(prefix.length)
            : location.path,
        href: sourceLocationHref(root.id, location.id),
        sizeBytes: location.size,
        modifiedAt: location.mtime,
        status:
          step?.status === "succeeded"
            ? "audio"
            : step?.status === "failed"
              ? "probe_error"
              : "not_analyzed",
      };
    }),
  };
}

export type SourcesScreenProps = {
  roots: SourceRoot[];
  onRoots: Dispatch<SetStateAction<SourceRoot[]>>;
  files: SourceFiles;
  onRemove: (rootId: string) => void;
  workDirectory?: string;
  toolsPath?: string;
  currentOutput?: string;
  processing: SourceProcessingState;
  scans: SourceScanDemoProvider;
  onProcessingState: (state: SourceProcessingState) => void;
  /** Host-owned execution so a running cleanup survives other routes. */
  cleanupExecution: SourceArtifactCleanupDemoExecution;
};

function useDemoSourcesModel({
  roots,
  onRoots,
  files,
  onRemove,
  selectedRootId,
  selectedLocationId,
  workDirectory = "",
  toolsPath = "",
  currentOutput = "",
  processing,
  scans,
  onProcessingState,
  cleanupExecution,
}: SourcesScreenProps & {
  selectedRootId?: string;
  selectedLocationId?: string;
}): SourcesPage {
  const { locale } = useI18n();
  const m = (key: SourceMessageKey) => sourceMessage(locale, key);
  const root = selectedRootId
    ? roots.find((item) => item.id === selectedRootId)
    : undefined;
  const demoScanState = root ? scans.states[root.id] : undefined;

  const updateRoots = onRoots;
  const updateProcessing = onProcessingState;
  const cleanup = sourceArtifactCleanupDemoModel({
    locale,
    roots,
    files,
    processing,
    execution: cleanupExecution,
  });
  const hasActiveRootWork = (rootId: string) =>
    scans.active(rootId) ||
    cleanupExecution.blocksRoot(rootId) ||
    !canRemoveSourceRoot(processing, rootId);
  const removeRoot: SourceRootRemovalModel["remove"] = async (confirmed) => {
    if (!root || confirmed.id !== root.id)
      return { ok: false, reason: "changed" };
    if (hasActiveRootWork(root.id)) return { ok: false, reason: "activeWork" };
    const current = removalSnapshot(root, files);
    if (
      confirmed.path !== current.path ||
      confirmed.locationCount !== current.locationCount ||
      confirmed.inventoryRevision !== current.inventoryRevision
    )
      return { ok: false, reason: "changed" };
    updateProcessing(removeRootProcessingState(processing, root.id));
    onRemove(root.id);
    return {
      ok: true,
      notice: {
        en: sourcesMessages.en.rootRemoved,
        ru: sourcesMessages.ru.rootRemoved,
      },
    };
  };
  const startScan = (root: SourceRoot) => scans.start(root);
  const registration: SourceRegistrationCommands = {
    initialPath: "/mnt/music",
    browse: browseDemoDirectory,
    resolveInitialPath: demoDirectoryStart,
    register: async ({ name, path, mode }) => {
      if (overlapsAnyDemoPath(path, [workDirectory, toolsPath, currentOutput]))
        return { ok: false, error: "pathOverlap" };
      const id = `root-${crypto.randomUUID()}`;
      updateRoots((current) => [
        ...current,
        { id, name, path, mode, available: null, checked: "—" },
      ]);
      return {
        ok: true,
        id,
        notice: {
          en: sourcesMessages.en.sourceAdded,
          ru: sourcesMessages.ru.sourceAdded,
        },
      };
    },
  };
  const updateSource: SourceRootUpdate = async (change) => {
    if (!root)
      return { ok: false, error: { type: "message", key: "sourceMissing" } };
    if (change.field === "path") {
      if (scans.active(root.id)) {
        return {
          ok: false,
          error: { type: "message", key: "pathScanActive" },
        };
      }
      if (
        overlapsAnyDemoPath(change.value, [
          workDirectory,
          toolsPath,
          currentOutput,
        ])
      ) {
        return { ok: false, error: "pathOverlap" };
      }
    }
    updateRoots((current) =>
      current.map((item) => {
        if (item.id !== root.id) return item;
        switch (change.field) {
          case "name":
            return { ...item, name: change.value };
          case "mode":
            return { ...item, mode: change.value };
          case "path":
            return {
              ...item,
              path: change.value,
              fixturePath: item.fixturePath ?? item.path,
            };
          default:
            return item;
        }
      }),
    );
    return { ok: true };
  };

  const rows: SourceRootListRow[] = roots.map((item) => ({
    id: item.id,
    name: item.name,
    path: item.path,
    mode: item.mode,
    scanning: scans.active(item.id),
    availability:
      item.available === true
        ? "available"
        : item.available === false
          ? "unavailable"
          : "unknown",
    lastSuccessfulScanAt: item.lastSuccessfulScanAt,
    inventory: {
      count: item.lastSuccessfulScanAt ? (item.inventoryCount ?? 0) : undefined,
    },
    emptyInventoryNote: m("noInventory"),
  }));

  return selectedRootId && selectedLocationId
    ? {
        view: "location",
        ...sourceInspectorDemoProvider({
          locale,
          rootId: selectedRootId,
          locationId: selectedLocationId,
          root,
          files,
          processing,
          updateProcessing,
          workDirectory,
          scanning: scans.active(selectedRootId),
        }),
      }
    : selectedRootId
      ? root
        ? {
            view: "detail",
            detail: "root",
            locale,
            headingId: "source-title",
            heading: {
              title: root.name,
              path: root.path,
              headingId: "source-title",
              sourcesHref: sourcesHref,
              incomingHref:
                root.available === true ? incomingGroupsListHref() : undefined,
            },
            scan: {
              state:
                demoScanState?.kind === "fixtureFailure"
                  ? { kind: "failed", message: m("scanFailedFixture") }
                  : (demoScanState ?? { kind: "idle" }),
              onStart: () => startScan(root),
              onRetry: () => startScan(root),
            },
            inventory: readDemoSourceInventory(root, files, processing),
            overview: {
              name: root.name,
              path: root.path,
              mode: root.mode,
              availability:
                root.available === true
                  ? "available"
                  : root.available === false
                    ? "unavailable"
                    : "unknown",
              availabilityNote:
                root.available === false ? m("checkUnavailable") : undefined,
              lastSuccessfulScanAt: root.lastSuccessfulScanAt,
              inventory: {
                count: root.lastSuccessfulScanAt
                  ? (root.inventoryCount ?? 0)
                  : undefined,
                path: root.inventoryPath,
                stale: inventoryPathStale(root),
              },
            },
            settings: {
              name: root.name,
              path: root.path,
              mode: root.mode,
              browse: browseDemoDirectory,
              resolveInitialPath: demoDirectoryStart,
              update: updateSource,
            },
            removal: {
              snapshot: removalSnapshot(root, files),
              activeWork: hasActiveRootWork(root.id),
              remove: removeRoot,
            },
          }
        : {
            view: "detail",
            detail: "missing",
            title: m("sourceNotFound"),
            id: selectedRootId,
            back: { href: sourcesHref, label: m("backToSources") },
          }
      : {
          view: "list",
          locale,
          registration,
          rows,
          onScan: (id) => {
            const source = roots.find((item) => item.id === id);
            if (source) startScan(source);
          },
          loaded: true,
          cleanup,
        };
}

export function useDemoSourcesReaders(
  data: SourcesScreenProps,
): SourcesReaders {
  return {
    useList: () => useDemoSourcesModel(data),
    useRoot: (id) => useDemoSourcesModel({ ...data, selectedRootId: id }),
    useLocation: (id, locationId) =>
      useDemoSourcesModel({
        ...data,
        selectedRootId: id,
        selectedLocationId: locationId,
      }),
  };
}
