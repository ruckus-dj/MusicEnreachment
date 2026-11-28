import {
  type AggregateDisposition,
  type AggregateInspectorPresentation,
  type AggregatePositionView,
  AggregatePublicationPreviewView,
} from "../../../ui/features/library/AggregatePublicationPreviewView";
import type { PublicationPreviewPlan } from "../../../ui/features/library/PublicationPreviewDetailsView";
import { useI18n } from "../demoPreferences";
import { type OriginalRelease, trackNumberLabel } from "../library/catalogData";
import type { DemoPublicationJob } from "../operations/useOperationsDemoProvider";
import {
  type DemoPublicationCatalog,
  type DemoPublicationRow,
  isReadyPublication,
  planDemoPublication,
} from "./libraryPublicationDemo";
import {
  type ReleasePublicationPreviewState,
  useReleasePublicationPreviewState,
} from "./useReleasePublicationPreviewState";

export interface ReleasePublicationDemoProvider {
  catalog: DemoPublicationCatalog;
  pending: readonly DemoPublicationJob[];
  onQueue: (plans: readonly DemoPublicationRow[]) => void;
}

function inspectorPlan(row: DemoPublicationRow): PublicationPreviewPlan {
  const currentTags = row.current?.tags ?? {};
  const plannedTags = row.output?.tags ?? {};
  const tagDifferences = row.output
    ? [...new Set([...Object.keys(currentTags), ...Object.keys(plannedTags)])]
        .filter(
          (key) =>
            JSON.stringify(currentTags[key]) !==
            JSON.stringify(plannedTags[key]),
        )
        .map((key) => ({
          key,
          current: currentTags[key],
          current_present: Object.hasOwn(currentTags, key),
          desired: plannedTags[key],
          desired_present: Object.hasOwn(plannedTags, key),
        }))
    : undefined;
  const currentCover = row.current?.coverHash ?? null;
  const plannedCover = row.output?.coverHash ?? null;
  const currentLyrics = row.current?.lyrics ?? null;
  const plannedLyrics = row.output?.lyrics ?? null;
  const assets = row.output && {
    cover:
      currentCover !== plannedCover
        ? { current: currentCover, planned: plannedCover }
        : undefined,
    lyrics:
      currentLyrics !== plannedLyrics
        ? { current: currentLyrics, planned: plannedLyrics }
        : undefined,
  };
  return {
    asset_changes: assets || undefined,
    blockers: row.reason ? [row.reason] : undefined,
    confirmation_capability: row.current
      ? { status: isReadyPublication(row) ? "ready" : row.disposition }
      : undefined,
    current_comparison: row.current
      ? {
          current_components: [row.current.path],
          rendered_components: row.renderedPath
            ? [row.renderedPath]
            : undefined,
          resolved_components: row.resolved_path
            ? [row.resolved_path]
            : undefined,
          audio_status:
            row.source && row.source.id === row.current.sourceId
              ? "matches"
              : "",
          cover_status: row.output
            ? currentCover === plannedCover
              ? "matches"
              : "differs"
            : "",
          tag_differences: tagDifferences,
        }
      : undefined,
    desired_tags: row.output?.tags,
    resolved_path: row.resolved_path,
    selected_source: row.source
      ? { codec: row.source.codec, path: row.source.path }
      : undefined,
    showAudioComparisonBasis: false,
    transform: row.output
      ? {
          action: "copy",
          bitrate: 0,
          extension: "",
          output_container: row.output.container,
        }
      : undefined,
    warnings: row.downgrade ? ["output_quality_would_downgrade"] : undefined,
  };
}

const emptyPrepared = new Map<string, DemoPublicationRow>();

export function ReleasePublicationDemo({
  release,
  provider,
  selectedIds,
  preview,
}: {
  release: OriginalRelease;
  provider: ReleasePublicationDemoProvider;
  /** Release positions the workspace selected for the aggregate preview. */
  selectedIds: ReadonlySet<string>;
  /** Host-owned state kept across dialog mounts. */
  preview?: ReleasePublicationPreviewState;
}) {
  const { locale } = useI18n();
  const localPreview = useReleasePublicationPreviewState(release.id);
  const {
    mode,
    selectedPositionId,
    prepared,
    preparedFor,
    onModeChange,
    onSelectPosition,
    onPrepared,
  } = preview ?? localPreview;
  const running = new Map(
    provider.pending
      .filter((job) => job.releaseId === release.id)
      .map((job) => [job.positionId, job.id]),
  );
  const selectedTracks = release.tracks.filter(({ id }) => selectedIds.has(id));
  const selectionSignature = selectedTracks.map(({ id }) => id).join("\u0000");
  const preparedCurrent =
    preparedFor?.mode === mode && preparedFor.signature === selectionSignature;
  const currentPrepared = preparedCurrent ? prepared : emptyPrepared;
  const ready: DemoPublicationRow[] = [];
  const counts: Record<AggregateDisposition, number> = {
    create: 0,
    update: 0,
    unchanged: 0,
    skipped: 0,
    unprocessable: 0,
    blocked: 0,
  };
  let hasCounts = false;
  const positions = selectedTracks.map((track): AggregatePositionView => {
    const row = currentPrepared.get(track.id);
    const job = running.get(track.id);
    const label = `${trackNumberLabel(release, track)}. ${track.title}`;
    if (!row && !job) {
      return {
        id: track.id,
        label,
        status: { kind: "not-prepared" },
      };
    }
    const disposition: AggregateDisposition = row
      ? job
        ? "blocked"
        : row.disposition
      : "blocked";
    counts[disposition]++;
    hasCounts = true;
    if (row && !job && isReadyPublication(row)) ready.push(row);
    return {
      id: track.id,
      label,
      status: { kind: "disposition", disposition },
      diagnostic: row?.downgrade ? { kind: "quality-downgrade" } : undefined,
    };
  });
  const canPrepare = selectedTracks.length > 0;
  const canConfirm =
    preparedCurrent &&
    ready.length > 0 &&
    !counts.blocked &&
    !counts.unprocessable;
  const position =
    positions.find(({ id }) => id === selectedPositionId) ?? positions[0];
  const detail = position ? currentPrepared.get(position.id) : undefined;
  const operationId = position ? running.get(position.id) : undefined;
  const inspector: AggregateInspectorPresentation =
    detail || operationId
      ? {
          kind: "publication",
          details: {
            error: "",
            admittedOperationID: operationId ?? "",
            admissionUncertain: false,
            loading: false,
            inspection: {
              workflow: detail?.current ? "retained_same_path" : "first",
              preview: detail ? inspectorPlan(detail) : undefined,
              sourceCandidates: [],
              selectedChoice: null,
              needsExplicitChoice: false,
              sourceChoiceDisabled: true,
            },
          },
          onRefresh: prepare,
        }
      : { kind: position ? "not-prepared" : "empty" };

  function prepare() {
    if (!selectedTracks.length) return;
    const rows = planDemoPublication(
      provider.catalog,
      selectedTracks.map((track) => ({
        release_id: release.id,
        position_id: track.id,
      })),
      mode,
    );
    onPrepared(rows, mode, selectionSignature);
  }

  return (
    <AggregatePublicationPreviewView
      locale={locale}
      mode={mode}
      counts={hasCounts ? counts : undefined}
      positions={positions}
      selectedPositionId={selectedPositionId}
      canPrepare={canPrepare}
      canConfirm={canConfirm}
      preparing={false}
      inspector={inspector}
      inlineInspector
      hideHeading
      onSelectPosition={onSelectPosition}
      onModeChange={onModeChange}
      onPrepare={prepare}
      onConfirm={() => {
        if (!canConfirm) return;
        const live = planDemoPublication(provider.catalog, ready, mode);
        const retained: DemoPublicationRow[] = [];
        const stale: DemoPublicationRow[] = [];
        for (const [index, row] of ready.entries()) {
          if (row.evidence && row.evidence === live[index]?.evidence) {
            retained.push(row);
          } else {
            stale.push({
              ...row,
              disposition: "blocked",
              reason: "stale_authority",
            });
          }
        }
        if (retained.length) provider.onQueue(retained);
        onPrepared(stale, mode, selectionSignature);
      }}
    />
  );
}
