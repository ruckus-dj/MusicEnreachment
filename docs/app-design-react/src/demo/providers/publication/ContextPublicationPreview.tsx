import { useLayoutEffect, useState } from "react";
import { firstPublicationPreviewMessages } from "../../../ui/features/library/firstPublicationPreviewMessages";
import type { PublicationPreviewDetailsState } from "../../../ui/features/library/PublicationPreviewDetailsView";
import type {
  ContextPublicationPreviewDialogControl,
  ContextPublicationPreviewMode,
  ContextPublicationPreviewModel,
  ContextPublicationPreviewSource,
  ContextPublicationPreviewWorkflow,
} from "../../../ui/features/publication/ContextPublicationPreview";
import { publicationMessage } from "../../../ui/features/publication/publicationMessages";
import { useI18n } from "../demoPreferences";
import {
  type IncomingFiles,
  type IncomingPlan,
  type IncomingReleases,
  type IncomingState,
  makeReleasePlan,
  planPositionRow,
  selectedSourceId,
  sourceIds,
  type TagMap,
  usableFile,
} from "../incoming/incomingModel";
import {
  type CatalogArtist,
  type OriginalRelease,
  publicationMetadataIssueMessages,
} from "../library/catalogData";
import {
  contributorProjectionIntent,
  omitsStructuredPerformer,
} from "../library/metadata/scopedContributors";
import { sameTagValues } from "../library/tagEquality";
import { publicationNoticeMessage } from "../notices/publicationNoticeMessages";
import { demoPathInside } from "../sources/demoPathValidation";
import {
  type ContextualPublicationPreparation,
  contextualReference,
  prepareContextualPublication,
  retainedCurrentUnavailable,
} from "./contextualPublicationJob";
import { individualPublicationDetails } from "./individualPublicationDetails";
import {
  type PublicationAuthority,
  publicationPathOwned,
} from "./libraryPublicationDemo";
import { publicationArtistNotices } from "./publicationArtistNotices";
import {
  fixturePublicationDestination,
  type PublicationDestination,
  retainedOutputIssue,
} from "./publicationOutput";

/**
 * A demo source file is one analyzed media variant with one audio stream. Its
 * known location and variant are the only source identities available here, so
 * stream `0` is the variant's single stream rather than a fabricated choice.
 */
function publicationSourceCandidates(
  plan: IncomingPlan,
  files: IncomingFiles,
  positionId: string,
): PublicationPreviewDetailsState["inspection"]["sourceCandidates"] {
  const assignment = plan.assignments[positionId];
  if (!assignment) return [];
  const selectedId = selectedSourceId(assignment);
  const linked = [
    ...new Set([...sourceIds(assignment), ...(selectedId ? [selectedId] : [])]),
  ];
  return linked.flatMap((id) => {
    const file = files[id];
    const location = file?.locations?.[0];
    if (!file || !location || !file.codec || !usableFile(file)) return [];
    return [
      {
        audio_stream_count: 1,
        codec: file.codec,
        language: "",
        location_id: location.id,
        media_variant_id: file.id,
        requires_explicit_stream_selection: false,
        root_id: location.rootId,
        stream_index: 0,
        title: file.name,
        unsupported_audio_stream_count: 0,
      },
    ];
  });
}

function planWithSource(
  plan: IncomingPlan,
  positionId: string,
  sourceId: string | null,
) {
  const assignment = plan.assignments[positionId];
  if (!assignment || selectedSourceId(assignment) === sourceId) return plan;
  return {
    ...plan,
    assignments: {
      ...plan.assignments,
      [positionId]: { ...assignment, selectedSourceId: sourceId },
    },
  };
}

function capturePosition(release: OriginalRelease, positionId: string) {
  const { tracks, ...releaseFields } = release;
  return JSON.stringify([
    releaseFields,
    tracks.find((track) => track.id === positionId),
  ]);
}

type PositionPreviewSnapshot = {
  destination: PublicationDestination;
  source: { id: string; codec: string; path: string } | null;
  renderedPath?: string;
  renderedContainer?: string;
  tags: TagMap;
};

function capturePositionPreview(
  plan: IncomingPlan,
  destination: PublicationDestination,
  files: IncomingFiles,
  releases: IncomingReleases,
  providers: IncomingReleases,
  artists: CatalogArtist[],
  positionId: string,
): PositionPreviewSnapshot | null {
  const row = planPositionRow(
    plan,
    files,
    releases,
    providers,
    artists,
    destination,
    positionId,
  );
  if (!row) return null;
  return {
    destination: { ...destination },
    source: row.file
      ? { id: row.file.id, codec: row.file.codec, path: row.file.path }
      : null,
    renderedPath: row.renderedPath,
    renderedContainer: row.renderedContainer,
    tags: structuredClone(row.nextTags),
  };
}

function samePositionPreview(
  left: PositionPreviewSnapshot | null,
  right: PositionPreviewSnapshot | null,
) {
  if (!left || !right) return left === right;
  const sameSource =
    left.source === null || right.source === null
      ? left.source === right.source
      : left.source.id === right.source.id &&
        left.source.codec === right.source.codec &&
        left.source.path === right.source.path;
  return (
    left.destination.outputDirectory === right.destination.outputDirectory &&
    left.destination.format === right.destination.format &&
    sameSource &&
    left.renderedPath === right.renderedPath &&
    left.renderedContainer === right.renderedContainer &&
    sameTagValues(left.tags, right.tags)
  );
}

type DemoPublicationQueue = (
  prepared: ContextualPublicationPreparation,
) => void | "artwork" | "discography" | "lyrics";

type ContextPublicationPreviewArgs = PublicationAuthority & {
  sourceSnapshot?: string;
  destination?: PublicationDestination;
  plan: IncomingPlan | undefined;
  files: IncomingFiles;
  releases: IncomingReleases;
  providers: IncomingReleases;
  artists: CatalogArtist[];
  inventoryVersion: number;
  onAdmitted: () => void;
  onQueue: DemoPublicationQueue;
  controls?: Pick<
    ContextPublicationPreviewModel,
    "workflowControl" | "planControl"
  >;
  dialogControl?: ContextPublicationPreviewDialogControl;
  workflow: ContextPublicationPreviewWorkflow;
  previewStale?: boolean;
  hasCustomTemplate?: boolean;
};

function useDemoContextPublicationPreviewModel({
  publicationSource,
  publicationHeld,
  sourceSnapshot,
  destination = fixturePublicationDestination,
  plan,
  files,
  releases,
  providers,
  artists,
  inventoryVersion,
  onAdmitted,
  onQueue,
  controls,
  dialogControl,
  workflow,
  previewStale = false,
  hasCustomTemplate = false,
}: ContextPublicationPreviewArgs): ContextPublicationPreviewModel | null {
  const { locale } = useI18n();
  const [chosenSourceId, setChosenSourceId] = useState<string | null>();
  const [preparation, setPreparation] =
    useState<ReturnType<DemoPublicationQueue>>();
  const hasPlan = Boolean(plan);
  useLayoutEffect(() => {
    if (!hasPlan) {
      setChosenSourceId(undefined);
      setPreparation(undefined);
    }
  }, [hasPlan]);
  if (!plan?.positionId || plan.mode !== "local" || plan.groupId) return null;
  const { positionId } = plan;

  const resolvedWorkflow = workflow;
  const retainedWorkflow = resolvedWorkflow === "retained_same_path";
  const readOnly = resolvedWorkflow === "comparison";
  const assignment = plan.assignments[positionId];
  const defaultSourceId = selectedSourceId(assignment);
  const sourceCandidates =
    retainedWorkflow || plan.force
      ? []
      : publicationSourceCandidates(plan, files, positionId);
  const chosenCandidate =
    chosenSourceId === undefined || chosenSourceId === null
      ? undefined
      : sourceCandidates.find(
          ({ media_variant_id }) => media_variant_id === chosenSourceId,
        );
  const selectedChoice = chosenCandidate
    ? {
        location_id: chosenCandidate.location_id,
        media_variant_id: chosenCandidate.media_variant_id,
        stream_index: chosenCandidate.stream_index,
      }
    : null;
  const effectiveSourceId =
    chosenSourceId === undefined
      ? defaultSourceId
      : (chosenCandidate?.media_variant_id ?? null);
  const effectivePlan =
    effectiveSourceId === defaultSourceId
      ? plan
      : planWithSource(plan, positionId, effectiveSourceId);
  const needsExplicitChoice = sourceCandidates.length > 1;
  const release = releases.find((item) => item.id === plan.localReleaseId);
  const row = planPositionRow(
    effectivePlan,
    files,
    releases,
    providers,
    artists,
    destination,
    positionId,
  );
  const track = row?.track;
  const reference =
    release &&
    track &&
    contextualReference({ publicationSource }, release, track);
  const held = release && publicationHeld?.(release.id, positionId);
  const current = row?.previous;
  const positionChanged =
    !release ||
    track?.id !== positionId ||
    capturePosition(plan.target, positionId) !==
      capturePosition(release, positionId);
  const inventoryChanged = plan.inventoryVersion !== inventoryVersion;
  const currentOutsideOutput = Boolean(
    !readOnly &&
      plan.force &&
      current &&
      !demoPathInside(destination.outputDirectory, current.path),
  );
  const sourceId = selectedSourceId(row?.assignment);
  const source = row?.file;
  const metadataIssues =
    release && track
      ? publicationMetadataIssueMessages(release, track, locale, sourceId)
      : [];
  const observedCurrentUnavailable = Boolean(
    current && retainedCurrentUnavailable(track?.observedFile),
  );
  const outputPath = row?.retainedPath ?? row?.renderedPath;
  const outputBlocked = Boolean(
    !readOnly &&
      release &&
      outputPath &&
      (!demoPathInside(destination.outputDirectory, outputPath) ||
        publicationPathOwned(
          { releases },
          { release_id: release.id, position_id: positionId },
          outputPath,
        )),
  );
  const templateUnsupported = Boolean(hasCustomTemplate);
  const retainedIssue =
    retainedWorkflow && current && source
      ? retainedOutputIssue(current, source, destination)
      : undefined;
  const retainedSourceMismatch = Boolean(
    retainedWorkflow && current && source && current.sourceId !== source.id,
  );
  const retainedUnavailable = Boolean(
    retainedWorkflow &&
      (reference === null ||
        held ||
        !current ||
        !source ||
        retainedSourceMismatch ||
        retainedIssue ||
        observedCurrentUnavailable ||
        outputBlocked ||
        metadataIssues.length > 0 ||
        templateUnsupported),
  );
  const retainedStatus: "ready" | "unchanged" | "blocked" | undefined =
    retainedWorkflow
      ? retainedUnavailable
        ? "blocked"
        : row?.ordinaryUnchanged && !plan.force
          ? "unchanged"
          : "ready"
      : undefined;
  const error =
    reference === null
      ? locale === "ru"
        ? "Нельзя проверить пару и дату принятого источника для этой публикации."
        : "The accepted source pair and date cannot be verified for this publication."
      : previewStale || held || sourceSnapshot !== JSON.stringify(reference)
        ? publicationMessage(locale, "stalePreview")
        : positionChanged
          ? publicationMessage(locale, "stalePreview")
          : inventoryChanged
            ? publicationMessage(locale, "inventoryChanged")
            : templateUnsupported
              ? publicationMessage(locale, "pathUndetermined")
              : currentOutsideOutput
                ? publicationMessage(locale, "currentOutsideOutput")
                : retainedIssue
                  ? publicationMessage(locale, retainedIssue)
                  : outputBlocked
                    ? publicationMessage(locale, "pathUndetermined")
                    : "";
  const rebuildSource = Boolean(
    source &&
      (!current ||
        plan.force ||
        current.sourceId !== source.id ||
        current.codec !== row?.outputCodec),
  );
  const downgrade = Boolean(row?.downgrade && row.assignment?.included);
  const canConfirm = Boolean(
    !error &&
      !templateUnsupported &&
      !readOnly &&
      (!retainedWorkflow || retainedStatus === "ready") &&
      (!plan.force || current) &&
      (!needsExplicitChoice || selectedChoice !== null) &&
      row?.assignment?.included &&
      source &&
      metadataIssues.length === 0 &&
      (row.action === "Создать" || row.action === "Заменить"),
  );
  const reason = metadataIssues.length
    ? publicationNoticeMessage(locale, "invalidMetadata", {
        fields: metadataIssues.join("; "),
      })
    : publicationMessage(
        locale,
        !source
          ? sourceId
            ? "selectedFileUnavailable"
            : "noSource"
          : row?.action === "Без изменений"
            ? "sourceAndTagsSame"
            : current
              ? "selectedMetadataAndAudio"
              : "newPublicationSelectedSource",
      );
  const notices: string[] =
    release && track
      ? publicationArtistNotices(release, track, artists, locale)
      : [];
  const outputContainer = (
    rebuildSource
      ? row?.renderedContainer
      : (current?.container ?? row?.renderedContainer)
  )?.toUpperCase();
  if (
    outputContainer &&
    omitsStructuredPerformer(
      contributorProjectionIntent(
        track?.positionContributors,
        track?.recordingContributors,
        "publication",
      ),
      outputContainer,
    )
  ) {
    notices.push(
      locale === "ru"
        ? `Данные исполнителей не попадут в ${outputContainer}: запись через TagLib не сохраняет их структуру и инструменты.`
        : `structured performer data is omitted from ${outputContainer} output because the TagLib writer cannot preserve its performer and instrument/subrole structure`,
    );
  }
  const detailsState = row
    ? individualPublicationDetails({
        workflow: resolvedWorkflow,
        retainedCapability: retainedStatus,
        current: current ?? null,
        tags: row.nextTags,
        path:
          row.retainedPath ??
          (rebuildSource
            ? row.renderedPath
            : (current?.path ?? row.renderedPath)),
        renderedPath: row.renderedPath,
        source: source ? { codec: source.codec, path: source.path } : undefined,
        coverHash: track?.coverHash ?? null,
        lyrics: track?.lyrics ?? null,
        downgrade,
      })
    : undefined;
  const details = detailsState
    ? {
        ...detailsState,
        preparationStatus:
          preparation === "artwork"
            ? firstPublicationPreviewMessages[locale].artworkPreparing
            : preparation === "discography"
              ? firstPublicationPreviewMessages[locale].metadataPreparing
              : preparation === "lyrics"
                ? firstPublicationPreviewMessages[locale].lyricsPreparing
                : undefined,
        inspection: {
          ...detailsState.inspection,
          sourceCandidates,
          selectedChoice,
          needsExplicitChoice,
          sourceChoiceDisabled: false,
        },
      }
    : undefined;

  const confirm = () => {
    if (!canConfirm || !row?.assignment || !track) return;
    const prepared = prepareContextualPublication(
      {
        publicationSource,
        publicationHeld,
        releases,
        files,
        providers,
        artists,
        destination,
        inventoryVersion,
        hasCustomTemplate,
      },
      effectivePlan,
    );
    if (
      !prepared ||
      JSON.stringify(prepared.result.published?.sourceReference) !==
        sourceSnapshot
    )
      return;
    const pending = onQueue(prepared);
    setPreparation(pending);
    if (pending) return;
    onAdmitted();
  };

  return {
    ...controls,
    locale,
    error,
    readOnly,
    reason,
    notices,
    details,
    dialogControl,
    sourceGroupName: `demo-publication-source-${plan.localReleaseId}-${positionId}`,
    onSourceChoice: needsExplicitChoice
      ? (choice) => {
          setPreparation(undefined);
          setChosenSourceId(choice ? choice.media_variant_id : null);
        }
      : undefined,
    confirmControl: {
      label: current ? "retainedRepublish" : "publish",
      disabled: !canConfirm,
      onConfirm: confirm,
    },
  };
}

type DemoPositionPublicationArgs = PublicationAuthority & {
  destination: PublicationDestination;
  release: OriginalRelease;
  positionId: string;
  state: IncomingState;
  files: IncomingFiles;
  releases: IncomingReleases;
  providers: IncomingReleases;
  artists: CatalogArtist[];
  onQueue: DemoPublicationQueue;
  hasCustomTemplate?: boolean;
};

export type DemoPositionPublicationSource = ContextPublicationPreviewSource;

export function demoPositionPublicationSource(
  key: string,
  args: DemoPositionPublicationArgs,
): DemoPositionPublicationSource {
  return {
    key,
    useModel() {
      return useDemoPositionPublicationModel(args);
    },
  };
}

type PreparedPublication = {
  sourceSnapshot?: string;
  plan: IncomingPlan;
  destination: PublicationDestination;
  preview: PositionPreviewSnapshot | null;
};

function useDemoPositionPublicationModel({
  publicationSource,
  publicationHeld,
  destination,
  release,
  positionId,
  state,
  files,
  releases,
  providers: availableProviders,
  artists,
  onQueue,
  hasCustomTemplate = false,
}: DemoPositionPublicationArgs): ContextPublicationPreviewModel | null {
  const { locale } = useI18n();
  const [prepared, setPrepared] = useState<PreparedPublication>();
  const providers = publicationSource ? [] : availableProviders;
  const [admissionRevision, setAdmissionRevision] = useState(0);
  const [workflow, setWorkflow] = useState<"comparison" | "retained_same_path">(
    "comparison",
  );
  const [mode, setMode] = useState<ContextPublicationPreviewMode>("ordinary");
  const hasCurrent = Boolean(
    release.tracks.find(({ id }) => id === positionId)?.published,
  );
  const effectiveWorkflow: ContextPublicationPreviewWorkflow = hasCurrent
    ? workflow
    : "first";
  const compare = effectiveWorkflow === "comparison";
  const confirmable = effectiveWorkflow !== "comparison";
  const buildPrepared = (
    nextWorkflow: ContextPublicationPreviewWorkflow,
    nextMode: ContextPublicationPreviewMode,
  ): PreparedPublication => {
    const plan = makeReleasePlan(state, release, files, positionId);
    const preparedPlan = {
      ...plan,
      force:
        hasCurrent &&
        nextWorkflow === "retained_same_path" &&
        nextMode === "forced",
      retainCurrentPath: hasCurrent && nextWorkflow === "retained_same_path",
    };
    const destinationSnapshot = { ...destination };
    const track = release.tracks.find((item) => item.id === positionId);
    return {
      sourceSnapshot: JSON.stringify(
        track && contextualReference({ publicationSource }, release, track),
      ),
      plan: preparedPlan,
      destination: destinationSnapshot,
      preview: capturePositionPreview(
        preparedPlan,
        destinationSnapshot,
        files,
        releases,
        providers,
        artists,
        positionId,
      ),
    };
  };
  const requestPreview: ContextPublicationPreviewDialogControl["requestPreview"] =
    (nextWorkflow) => {
      if (nextWorkflow !== "first") setWorkflow(nextWorkflow);
      setPrepared(buildPrepared(nextWorkflow, mode));
    };
  const discardPreview = () => setPrepared(undefined);
  const dialogControl: ContextPublicationPreviewDialogControl = {
    admissionRevision,
    requestPreview,
    discardPreview,
  };
  const planControl = {
    disabled: false,
    onPreview: () => setPrepared(buildPrepared(effectiveWorkflow, mode)),
  };
  const controls = {
    planControl,
    workflowControl: hasCurrent
      ? {
          disabled: false,
          namePrefix: `${release.id}-${positionId}`,
          workflow,
          mode,
          onChange: (next: typeof workflow) => {
            setWorkflow(next);
            setPrepared(buildPrepared(next, mode));
          },
          onModeChange: (next: ContextPublicationPreviewMode) => {
            setMode(next);
            setPrepared(buildPrepared(workflow, next));
          },
        }
      : undefined,
  };
  const currentPreview = prepared
    ? capturePositionPreview(
        prepared.plan,
        destination,
        files,
        releases,
        providers,
        artists,
        positionId,
      )
    : null;
  const previewStale = Boolean(
    prepared && !samePositionPreview(prepared.preview, currentPreview),
  );
  const previewModel = useDemoContextPublicationPreviewModel({
    publicationSource,
    publicationHeld,
    sourceSnapshot: prepared?.sourceSnapshot,
    destination: prepared?.destination,
    previewStale,
    plan: prepared?.plan,
    files,
    releases,
    providers,
    artists,
    inventoryVersion: state.inventoryVersion,
    onAdmitted: () => {
      discardPreview();
      setAdmissionRevision((revision) => revision + 1);
    },
    onQueue,
    workflow: effectiveWorkflow,
    hasCustomTemplate,
    controls,
    dialogControl,
  });
  if (prepared) return previewModel;

  return {
    ...controls,
    locale,
    dialogControl,
    sourceGroupName: `demo-publication-source-${release.id}-${positionId}`,
    readOnly: compare,
    confirmControl: confirmable
      ? {
          label: hasCurrent ? "retainedRepublish" : "publish",
          disabled: true,
          onConfirm: () => {},
        }
      : undefined,
  };
}
