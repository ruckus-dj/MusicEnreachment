import {
  createContext,
  type ReactNode,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { navigateHash } from "../../app/hashLocation";
import { meloTrovePaths } from "../../app/MeloTroveRoute";
import type { Locale } from "../../i18n/types";
import type { LibrarySelectionDockModel } from "./LibrarySelectionDockContent";
import {
  type LibrarySelectionPreviewPosition,
  type LibrarySelectionPreviewState,
  maxLibraryPreviewPositions,
} from "./LibrarySelectionPreviewView";

type Position = LibrarySelectionPreviewPosition;

export type LibrarySelectionMember = Position & {
  /** Release-level catalog credit membership, not recording credits. */
  artist_ids?: readonly string[];
};

/** Page-scoped authority; failure or absence never proves a position was removed. */
export type LibrarySelectionMembership =
  | { kind: "pending" }
  | {
      kind: "failure";
      reason: "too-large" | "unavailable";
      retry: () => void;
    }
  | { kind: "ready"; positions: readonly LibrarySelectionMember[] };

type LibrarySelectionScope =
  | { kind: "page" }
  | { kind: "artist" | "release"; id: string }
  | { kind: "position"; position: Position };

export type LibrarySelectedPublication = Position & {
  position: number;
  path: string;
};

type PreviewResult = Extract<
  LibrarySelectionPreviewState,
  { status: "ready" | "limit" }
>;

export type LibrarySelectionData = {
  /** Supply only for a complete authoritative inventory, never a partial page. */
  inventory?: readonly Position[];
  preview: (
    positions: readonly Position[],
    signal: AbortSignal,
  ) => PreviewResult | Promise<PreviewResult>;
  deletion?: {
    publications: readonly LibrarySelectedPublication[];
    notice?: string;
    execute: (
      publications: readonly LibrarySelectedPublication[],
    ) => "queued" | undefined;
  };
};

const positionKey = ({ release_id, position_id }: Position) =>
  `${release_id}:${position_id}`;
const publicationKey = ({
  release_id,
  position_id,
  path,
}: LibrarySelectedPublication) =>
  JSON.stringify([release_id, position_id, path]);
const emptyPositions: readonly LibrarySelectionMember[] = [];

type Workspace = {
  data: LibrarySelectionData;
  selected: ReadonlyMap<string, Position>;
  select: (positions: readonly Position[], value: boolean) => void;
  clear: () => void;
};

const WorkspaceContext = createContext<Workspace | undefined>(undefined);

type SelectionControl = (scope: LibrarySelectionScope) => {
  total: number;
  selected: number;
  isSelected: boolean;
  isIndeterminate: boolean;
  isDisabled: boolean;
  onChange: (value: boolean) => void;
};

export const LibrarySelectionControlContext = createContext<
  SelectionControl | undefined
>(undefined);

/** Selected positions outlive a page/route; dialogs and requests do not. */
export function LibrarySelectionWorkspace({
  data,
  children,
}: {
  data?: LibrarySelectionData;
  children: ReactNode;
}) {
  const [selected, setSelected] = useState(() => new Map<string, Position>());
  const inventory = data?.inventory;
  const current = useMemo(
    () => inventory && new Map(inventory.map((row) => [positionKey(row), row])),
    [inventory],
  );
  const retained = useMemo(
    () =>
      current
        ? new Map(
            [...selected.keys()].flatMap((key) => {
              const row = current.get(key);
              return row ? [[key, row] as const] : [];
            }),
          )
        : selected,
    [current, selected],
  );

  useEffect(() => {
    if (retained.size !== selected.size) setSelected(retained);
  }, [retained, selected]);

  return (
    <WorkspaceContext.Provider
      value={
        data && {
          data,
          selected: retained,
          select: (positions, value) =>
            setSelected((previous) => {
              const next = new Map(previous);
              for (const position of positions) {
                const key = positionKey(position);
                if (value) next.set(key, position);
                else next.delete(key);
              }
              return next;
            }),
          clear: () => setSelected(new Map()),
        }
      }
    >
      {children}
    </WorkspaceContext.Provider>
  );
}

export function useLibrarySelectionScreen(
  membership: LibrarySelectionMembership | undefined,
  locale: Locale,
  previewKey: string,
  showReview: boolean,
) {
  const workspace = useContext(WorkspaceContext);
  const [preview, setPreview] = useState<{
    key: string;
    positions: readonly Position[];
    state: LibrarySelectionPreviewState;
  }>();
  const previewRequest = useRef<{
    controller: AbortController;
    pending: boolean;
  } | null>(null);
  const [deletion, setDeletion] = useState<{
    selected: number;
    publications: readonly LibrarySelectedPublication[];
  }>();

  // Preview is scoped to the current address. Selected positions are not.
  useEffect(() => {
    setPreview((current) =>
      current?.key === previewKey ? current : undefined,
    );
    return () => {
      previewRequest.current?.controller.abort();
      previewRequest.current = null;
    };
  }, [previewKey]);

  if (!workspace || !membership) return;
  const { data, selected, select, clear } = workspace;
  const members =
    membership.kind === "ready" ? membership.positions : emptyPositions;

  function scopeRows(scope: LibrarySelectionScope) {
    switch (scope.kind) {
      case "page":
        return members;
      case "artist":
        return members.filter((row) => row.artist_ids?.includes(scope.id));
      case "release":
        return members.filter((row) => row.release_id === scope.id);
      case "position":
        return [scope.position];
    }
  }

  function control(scope: LibrarySelectionScope) {
    const rows = scopeRows(scope);
    const count = rows.filter((row) => selected.has(positionKey(row))).length;
    const isDisabled =
      !rows.length ||
      (scope.kind !== "position" && membership?.kind !== "ready");
    return {
      total: rows.length,
      selected: count,
      isSelected: count > 0 && count === rows.length,
      isIndeterminate: count > 0 && count < rows.length,
      isDisabled,
      onChange: (value: boolean) => {
        if (!isDisabled) select(rows, value);
      },
    };
  }

  // A complete inventory also supplies the existing catalog order in the demo.
  const positions = data.inventory
    ? data.inventory.filter((row) => selected.has(positionKey(row)))
    : [...selected.values()];
  const closePreview = () => {
    previewRequest.current?.controller.abort();
    previewRequest.current = null;
    setPreview(undefined);
  };

  const preparePreview = async (
    positions: readonly Position[],
    retry = false,
  ) => {
    if (previewRequest.current && (!retry || previewRequest.current.pending))
      return;
    const request = { controller: new AbortController(), pending: true };
    previewRequest.current = request;
    const { signal } = request.controller;
    const setState = (state: LibrarySelectionPreviewState) => {
      if (!signal.aborted) setPreview({ key: previewKey, positions, state });
    };
    try {
      if (positions.length > maxLibraryPreviewPositions) {
        setState({ status: "limit" });
        return;
      }
      setState({ status: "loading" });
      const result = data.preview(positions, signal);
      setState("status" in result ? result : await result);
    } catch {
      setState({ status: "error" });
    } finally {
      request.pending = false;
    }
  };

  const deletionData = data.deletion;
  const frozen = new Set(deletion?.publications.map(publicationKey));
  const currentPublications =
    deletionData?.publications.filter((publication) =>
      frozen.has(publicationKey(publication)),
    ) ?? [];
  const visible = new Set(members.map(positionKey));
  const dock: LibrarySelectionDockModel = {
    locale,
    count: positions.length,
    hiddenCount:
      showReview && membership.kind === "ready"
        ? positions.filter((row) => !visible.has(positionKey(row))).length
        : undefined,
    onPreview: () => void preparePreview(positions),
    onClear: clear,
    review: showReview
      ? {
          rows: positions.map((row) => ({
            id: positionKey(row),
            title: row.title,
            releaseTitle: row.release_title,
          })),
          onDeselect: ({ id }) => {
            const row = selected.get(id);
            if (row) select([row], false);
          },
        }
      : undefined,
    deletion: deletionData
      ? {
          onOpen: () =>
            setDeletion({
              selected: positions.length,
              publications: deletionData.publications.filter((row) =>
                selected.has(positionKey(row)),
              ),
            }),
          dialog: {
            open: !!deletion,
            onOpenChange: (open) => {
              if (!open) setDeletion(undefined);
            },
            selected: deletion?.selected ?? 0,
            published: deletion?.publications.length ?? 0,
            rows: currentPublications.map((row) => ({
              id: positionKey(row),
              release: row.release_title,
              position: row.position,
              title: row.title,
              path: row.path,
            })),
            notice: deletionData.notice,
            onConfirm: () => {
              if (!currentPublications.length) return;
              const outcome = deletionData.execute(currentPublications);
              setDeletion(undefined);
              if (outcome === "queued") navigateHash(meloTrovePaths.operations);
            },
          },
        }
      : undefined,
  };
  return {
    control,
    frame: {
      dock,
      dockSpace: positions.length > 0,
      preview:
        preview?.key === previewKey
          ? {
              locale,
              positions: preview.positions,
              state:
                preview.state.status === "error"
                  ? {
                      status: "error" as const,
                      onRetry: () =>
                        void preparePreview(preview.positions, true),
                    }
                  : preview.state,
              onClose: closePreview,
            }
          : undefined,
    },
  };
}
