import { useCallback, useEffect, useRef, useState } from "react";
import {
  checkSetupPaths,
  completeSetup,
  getSetupState,
  saveSetupRuntime,
} from "../../api/generated/client";
import type {
  SaveRuntimeBodyPublicationFormat,
  SetupStateBody,
  UpdateMusicBrainzBodyMode,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type { SetupLiveViewProps } from "../../ui/features/setup/SetupScreenView";
import {
  type SetupFeedback,
  setupFeedback,
  setupHttpError,
  setupMessage,
} from "../../ui/features/setup/setupMessages";
import { setupSteps } from "../../ui/features/setup/setupStepRoute";
import type {
  SetupLiveCommandContext,
  SetupLiveOutcome,
} from "../../ui/features/setup/setupWorkflow";
import { browseServerDirectory } from "../components/DirectoryPicker";
import {
  type SetupMetadataAction,
  type SetupMetadataDraft,
  type SetupMusicBrainzFailure,
  useSetupMetadataModel,
} from "./SetupMetadata";
import { useSetupSummaryModel } from "./SetupSummary";
import { useSetupToolsModel } from "./SetupTools";
import {
  clearSetupDraft,
  readSetupDraft,
  type SetupDraft,
  type SetupDraftProvider,
  type SetupDraftToolKind,
  setupDraftEntry,
  setupDraftURL,
  setupDraftValue,
  setupDraftVersion,
  writeSetupDraft,
} from "./setupDraft";
import { useSetupGenreCatalogProvider } from "./useSetupGenreCatalogProvider";

const stepKey = "melotrove.setup.step";
function storedStep() {
  try {
    const stored = localStorage.getItem(stepKey);
    const step = (setupSteps as readonly string[]).indexOf(stored ?? "");
    return step >= 0 ? step : undefined;
  } catch {
    return undefined;
  }
}
function rememberStep(step: number) {
  try {
    localStorage.setItem(stepKey, setupSteps[step]);
  } catch {
    // The current step is still available for this page session.
  }
}
function setupMode(value: string): UpdateMusicBrainzBodyMode {
  return value === "self-hosted" ? "self-hosted" : "public";
}
function providerDraftMatches(
  provider: SetupDraftProvider,
  state: SetupStateBody,
) {
  const savedBaseURL = setupDraftURL(state.settings.musicbrainz_base_url);
  return (
    savedBaseURL !== undefined &&
    provider.identity === state.musicbrainz_configuration_identity &&
    provider.savedMode === setupMode(state.settings.musicbrainz_mode) &&
    provider.savedBaseURL === savedBaseURL
  );
}
function hasPendingMetadataDraft(
  state: SetupStateBody,
  draft: SetupDraft,
): boolean {
  const metadata = draft.metadata;
  if (!metadata) return false;
  const provider = metadata.provider;
  if (provider && providerDraftMatches(provider, state)) {
    const savedBaseURL = setupDraftURL(state.settings.musicbrainz_base_url);
    if (provider.mode !== setupMode(state.settings.musicbrainz_mode))
      return true;
    if (savedBaseURL === undefined || provider.baseURL !== savedBaseURL)
      return true;
  }
  const lrclib = setupDraftValue(
    metadata.lrclib,
    state.settings.lrclib_enabled,
  );
  return lrclib !== undefined && lrclib !== state.settings.lrclib_enabled;
}
function hasPendingPublicationDraft(
  state: SetupStateBody,
  draft: SetupDraft,
): boolean {
  const tools = setupDraftValue(
    draft.directories?.tools,
    state.settings.tools_directory,
  );
  if (tools !== undefined && tools !== state.settings.tools_directory)
    return true;
  const output = setupDraftValue(
    draft.directories?.output,
    state.settings.output_directory,
  );
  if (output !== undefined && output !== state.settings.output_directory)
    return true;
  const format = setupDraftValue(
    draft.publication?.format,
    state.settings.publication_format,
  );
  if (format !== undefined && format !== state.settings.publication_format)
    return true;
  const autoCompleteAlbums = setupDraftValue(
    draft.publication?.autoCompleteAlbums,
    state.settings.publication_auto_complete_albums,
  );
  if (
    autoCompleteAlbums !== undefined &&
    autoCompleteAlbums !== state.settings.publication_auto_complete_albums
  )
    return true;
  const removeSources = setupDraftValue(
    draft.publication?.removeSources,
    state.settings.publication_remove_sources,
  );
  return (
    removeSources !== undefined &&
    removeSources !== state.settings.publication_remove_sources
  );
}
function knownFormat(
  value: string,
): SaveRuntimeBodyPublicationFormat | undefined {
  return value === "source" || value === "mka" || value === "m4a"
    ? value
    : undefined;
}
function toolsInstalled({ settings }: SetupStateBody) {
  return Boolean(
    settings.active_ffmpeg_installation_id &&
      settings.active_fpcalc_installation_id,
  );
}

type SetupManagerProps = {
  onCompleted: () => void;
  initialState: SetupStateBody;
};

export function useProductionSetupModel({
  onCompleted,
  initialState,
}: SetupManagerProps): SetupLiveViewProps {
  const { locale } = useI18n();
  const [persistedStep, setPersistedStep] = useState(storedStep);
  const onPersistStep = useCallback((step: number) => {
    setPersistedStep(step);
    rememberStep(step);
  }, []);
  const [restoredDraft] = useState(() => readSetupDraft());
  const draftRef = useRef<SetupDraft>(
    restoredDraft ?? { version: setupDraftVersion },
  );
  const [state, setState] = useState(initialState);
  const [verificationFailure, setVerificationFailure] =
    useState<SetupMusicBrainzFailure | null>(null);
  const notifiedCompletion = useRef(false);
  useEffect(() => {
    if (!state.completed || notifiedCompletion.current) return;
    notifiedCompletion.current = true;
    try {
      localStorage.removeItem(stepKey);
    } catch {
      // Setup completed on the server even if storage is unavailable.
    }
    clearSetupDraft();
    onCompleted();
  }, [onCompleted, state.completed]);
  const [toolsDirectory, setToolsDirectory] = useState(
    () =>
      setupDraftValue(
        restoredDraft?.directories?.tools,
        initialState.settings.tools_directory,
      ) ?? initialState.settings.tools_directory,
  );
  const [outputDirectory, setOutputDirectory] = useState(
    () =>
      setupDraftValue(
        restoredDraft?.directories?.output,
        initialState.settings.output_directory,
      ) ?? initialState.settings.output_directory,
  );
  const [format, setFormat] = useState<SaveRuntimeBodyPublicationFormat | "">(
    () =>
      setupDraftValue(
        restoredDraft?.publication?.format,
        initialState.settings.publication_format,
      ) ??
      knownFormat(initialState.settings.publication_format) ??
      "",
  );
  const [autoCompleteDraft, setAutoCompleteDraft] = useState(
    () => restoredDraft?.publication?.autoCompleteAlbums,
  );
  const autoCompleteAlbums =
    setupDraftValue(
      autoCompleteDraft,
      state.settings.publication_auto_complete_albums,
    ) ?? state.settings.publication_auto_complete_albums;
  const [removeSources, setRemoveSources] = useState(
    () =>
      setupDraftValue(
        restoredDraft?.publication?.removeSources,
        initialState.settings.publication_remove_sources,
      ) ?? initialState.settings.publication_remove_sources,
  );
  const [toolSelection, setToolSelection] = useState<
    Partial<Record<SetupDraftToolKind, string>>
  >(() => restoredDraft?.tools ?? {});
  const [pending, setPending] = useState(false);
  const [toolsBlocked, setToolsBlocked] = useState(false);
  const [catalogError, setCatalogError] = useState<SetupFeedback>();
  const [catalogObserved, setCatalogObserved] = useState(false);
  const actionInFlight = useRef(false);
  const metadataAction = useRef<SetupMetadataAction | null>(null);
  const [metadataBusy, setMetadataBusy] = useState(false);
  const [providerDirty, setProviderDirty] = useState(false);
  const stateRef = useRef(state);
  stateRef.current = state;
  const refreshSequence = useRef(0);
  const appliedRefresh = useRef(0);
  const acoustIDReadFence = useRef(0);
  const providerFailed =
    verificationFailure?.mode === setupMode(state.settings.musicbrainz_mode) &&
    verificationFailure.baseURL === state.settings.musicbrainz_base_url;
  function updateDraft(mutate: (draft: SetupDraft) => SetupDraft) {
    const next = mutate(draftRef.current);
    draftRef.current = next;
    writeSetupDraft(next);
  }
  function selectToolsDirectory(value: string) {
    setToolsDirectory(value);
    updateDraft((draft) => ({
      ...draft,
      directories: {
        ...draft.directories,
        tools: setupDraftEntry(
          value,
          stateRef.current.settings.tools_directory,
        ),
      },
    }));
  }
  function selectOutputDirectory(value: string) {
    setOutputDirectory(value);
    updateDraft((draft) => ({
      ...draft,
      directories: {
        ...draft.directories,
        output: setupDraftEntry(
          value,
          stateRef.current.settings.output_directory,
        ),
      },
    }));
  }
  function selectFormat(value: SaveRuntimeBodyPublicationFormat) {
    setFormat(value);
    updateDraft((draft) => ({
      ...draft,
      publication: {
        ...draft.publication,
        format: setupDraftEntry(
          value,
          stateRef.current.settings.publication_format,
        ),
      },
    }));
  }
  function selectAutoCompleteAlbums(value: boolean) {
    const entry = setupDraftEntry(
      value,
      stateRef.current.settings.publication_auto_complete_albums,
    );
    setAutoCompleteDraft(entry);
    updateDraft((draft) => ({
      ...draft,
      publication: {
        ...draft.publication,
        autoCompleteAlbums: entry,
      },
    }));
  }
  function selectRemoveSources(value: boolean) {
    setRemoveSources(value);
    updateDraft((draft) => ({
      ...draft,
      publication: {
        ...draft.publication,
        removeSources: setupDraftEntry(
          value,
          stateRef.current.settings.publication_remove_sources,
        ),
      },
    }));
  }
  function rememberMetadataDraft(values: SetupMetadataDraft) {
    const setup = stateRef.current;
    const settings = setup.settings;
    const savedMode = setupMode(settings.musicbrainz_mode);
    const savedBaseURL = setupDraftURL(settings.musicbrainz_base_url);
    const baseURL = setupDraftURL(values.baseURL);
    const providerChanged =
      values.mode !== savedMode ||
      savedBaseURL === undefined ||
      baseURL === undefined ||
      baseURL !== savedBaseURL;
    updateDraft((draft) => ({
      ...draft,
      metadata: {
        ...draft.metadata,
        provider:
          providerChanged && baseURL !== undefined && savedBaseURL !== undefined
            ? {
                identity: setup.musicbrainz_configuration_identity,
                savedMode,
                savedBaseURL,
                mode: values.mode,
                baseURL,
              }
            : undefined,
        lrclib: setupDraftEntry(values.lrclib, settings.lrclib_enabled),
      },
    }));
  }
  function rememberToolSelection(
    selection: Partial<Record<SetupDraftToolKind, string>>,
  ) {
    setToolSelection(selection);
    updateDraft((draft) => ({
      ...draft,
      tools: Object.keys(selection).length > 0 ? selection : undefined,
    }));
  }
  const updateToolsBlocked = useCallback((blocked: boolean) => {
    setToolsBlocked(blocked);
  }, []);
  const refresh = useCallback(
    async (shouldApply: () => boolean = () => true) => {
      const sequence = ++refreshSequence.current;
      const response = await getSetupState({ cache: "no-store" });
      if (sequence < appliedRefresh.current) return stateRef.current;
      if (response.status !== 200) throw setupHttpError(response);
      // An older read can settle after a successful completion request.
      const current =
        stateRef.current.completed && !response.data.completed
          ? { ...response.data, completed: true }
          : response.data;
      // An older read can still carry a newer genre catalog. Protect only
      // the credential flags acknowledged since that read was started.
      if (sequence <= acoustIDReadFence.current) {
        const saved = stateRef.current.settings;
        current.settings = {
          ...current.settings,
          has_acoustid_application_key: saved.has_acoustid_application_key,
          has_acoustid_user_key: saved.has_acoustid_user_key,
          acoustid_keys_verified: saved.acoustid_keys_verified ?? false,
        };
      }
      if (shouldApply()) {
        appliedRefresh.current = sequence;
        stateRef.current = current;
        setState(current);
      }
      return current;
    },
    [],
  );
  const reportCatalogError = useCallback((reason: unknown) => {
    setCatalogError(setupFeedback(reason, "unknownError"));
  }, []);
  const clearCatalogError = useCallback(() => {
    setCatalogError(undefined);
  }, []);
  const verifiedIdentity = useCallback(
    () => metadataAction.current?.verifiedIdentity(),
    [],
  );
  // The Publication outlet acquires the observer. Keep the admitted operation
  // ID in the adapter so remounting can resume it without a second POST.
  const genreCatalog = useSetupGenreCatalogProvider({
    state,
    enabled: catalogObserved,
    verifiedIdentity,
    refresh,
    onError: reportCatalogError,
    onClearError: clearCatalogError,
  });
  const catalogLoading = genreCatalog.state === "loading";
  const platformBlocked =
    !state.platform.supported || state.platform.diagnostic;
  async function runCommand(
    { isCurrent }: SetupLiveCommandContext,
    action: () => Promise<SetupLiveOutcome>,
  ): Promise<SetupLiveOutcome> {
    if (
      !isCurrent() ||
      platformBlocked ||
      stateRef.current.completed ||
      actionInFlight.current ||
      metadataAction.current?.isBusy()
    )
      return { kind: "ignored" };
    actionInFlight.current = true;
    setPending(true);
    clearCatalogError();
    try {
      return await action();
    } catch (reason) {
      return isCurrent()
        ? { kind: "rejected", feedback: setupFeedback(reason, "unknownError") }
        : { kind: "ignored" };
    } finally {
      actionInFlight.current = false;
      setPending(false);
    }
  }
  function saveToolsDirectory(context: SetupLiveCommandContext) {
    return runCommand(context, async () => {
      if (!toolsDirectory) throw setupMessage("toolsDirectoryRequired");
      const saved = await saveSetupRuntime({ tools_directory: toolsDirectory });
      if (saved.status !== 204) throw setupHttpError(saved);
      const fresh = await refresh(context.isCurrent);
      if (!context.isCurrent()) return { kind: "ignored" };
      setToolsDirectory(fresh.settings.tools_directory);
      return { kind: "accepted" };
    });
  }
  function verifyTools(context: SetupLiveCommandContext) {
    return runCommand(context, async () => {
      if (toolsBlocked) return { kind: "ignored" };
      const fresh = await refresh(context.isCurrent);
      if (!context.isCurrent()) return { kind: "ignored" };
      if (!toolsInstalled(fresh)) throw setupMessage("activateTools");
      return { kind: "accepted" };
    });
  }
  function savePublication(context: SetupLiveCommandContext) {
    return runCommand(context, async () => {
      if (!metadataAction.current) return { kind: "ignored" };
      if (!outputDirectory) throw setupMessage("outputDirectoryRequired");
      if (!format) throw setupMessage("chooseFormat");
      const expectedIdentity = state.musicbrainz_configuration_identity;
      if (
        providerDirty ||
        catalogLoading ||
        !state.genre_catalog.ready ||
        !expectedIdentity
      )
        throw setupMessage("genreCatalogRequired");
      const checked = await checkSetupPaths({
        tools_directory: state.settings.tools_directory,
        output_directory: outputDirectory,
      });
      if (checked.status !== 200) throw setupHttpError(checked);
      if (!context.isCurrent()) return { kind: "ignored" };
      const autoCompleteAlbumsDraft = setupDraftValue(
        draftRef.current.publication?.autoCompleteAlbums,
        stateRef.current.settings.publication_auto_complete_albums,
      );
      const saved = await saveSetupRuntime({
        output_directory: outputDirectory,
        publication_format: format,
        ...(autoCompleteAlbumsDraft !== undefined
          ? { publication_auto_complete_albums: autoCompleteAlbumsDraft }
          : {}),
        publication_remove_sources: removeSources,
      });
      if (saved.status !== 204) throw setupHttpError(saved);
      if (!context.isCurrent()) return { kind: "ignored" };
      const fresh = await refresh(context.isCurrent);
      if (!context.isCurrent()) return { kind: "ignored" };
      setOutputDirectory(fresh.settings.output_directory);
      const action = metadataAction.current;
      if (!action || !(await action.continue()) || !context.isCurrent())
        return { kind: "ignored" };
      const live = await refresh(context.isCurrent);
      if (!context.isCurrent()) return { kind: "ignored" };
      if (!live.genre_catalog.ready || !live.musicbrainz_configuration_identity)
        throw setupMessage("genreCatalogRequired");
      if (live.musicbrainz_configuration_identity !== expectedIdentity)
        throw setupMessage("genreCatalogOutdated");
      return {
        kind: "accepted",
        configurationIdentity: live.musicbrainz_configuration_identity,
      };
    });
  }
  async function readSummary({
    isCurrent,
    summaryIdentity,
  }: SetupLiveCommandContext) {
    const fresh = await refresh(isCurrent);
    if (!isCurrent()) return { kind: "ignored" } as const;
    if (fresh.completed) return { kind: "completed" } as const;
    if (
      !summaryIdentity ||
      !fresh.genre_catalog.ready ||
      fresh.musicbrainz_configuration_identity !== summaryIdentity
    ) {
      return {
        kind: "catalog-outdated",
        feedback: setupMessage("genreCatalogOutdated"),
      } as const;
    }
    return { kind: "ready", fresh, summaryIdentity } as const;
  }
  function finish(context: SetupLiveCommandContext) {
    return runCommand(context, async () => {
      const summary = await readSummary(context);
      if (summary.kind !== "ready") return summary;
      if (!context.isCurrent()) return { kind: "ignored" };
      const { fresh, summaryIdentity } = summary;
      if (!fresh.platform.supported || fresh.platform.diagnostic)
        throw setupMessage("setupNotReady");
      if (!fresh.configuration_health.healthy) {
        const problems = fresh.configuration_health.problems;
        if (problems?.length) throw new Error(problems.join(", "));
        throw setupMessage("setupNotReady");
      }
      try {
        const completed = await completeSetup({
          configuration_identity: summaryIdentity,
        });
        if (completed.status !== 204) throw setupHttpError(completed);
        // This is a server fact, even if the wizard has since changed steps.
        const completedState = { ...stateRef.current, completed: true };
        stateRef.current = completedState;
        setState(completedState);
      } catch (reason) {
        // Another client or an ambiguous POST may already have finished Setup.
        const current = await refresh().catch(() => undefined);
        if (!current?.completed) throw reason;
      }
      return { kind: "completed" };
    });
  }
  function recheck(context: SetupLiveCommandContext) {
    return runCommand(context, async () => {
      const summary = await readSummary(context);
      return summary.kind === "ready" ? { kind: "checked" } : summary;
    });
  }
  const storedProvider = draftRef.current.metadata?.provider;
  const providerDraft =
    storedProvider && providerDraftMatches(storedProvider, state)
      ? storedProvider
      : undefined;
  const metadataDraft: SetupMetadataDraft = {
    mode: providerDraft?.mode ?? setupMode(state.settings.musicbrainz_mode),
    baseURL: providerDraft?.baseURL ?? state.settings.musicbrainz_base_url,
    lrclib:
      setupDraftValue(
        draftRef.current.metadata?.lrclib,
        state.settings.lrclib_enabled,
      ) ?? state.settings.lrclib_enabled,
  };
  const catalogRequiresVerification =
    providerDirty ||
    !state.settings.musicbrainz_verified_at ||
    !state.musicbrainz_configuration_identity;
  return {
    locale,
    liveWorkflow: {
      persistedStep,
      onPersistStep,
      configurationIdentity:
        state.musicbrainz_configuration_identity || undefined,
      catalogError,
      readiness: {
        toolsDirectorySaved: Boolean(state.settings.tools_directory),
        toolsInstalled: toolsInstalled(state),
        publicationSaved: Boolean(
          state.settings.output_directory &&
            knownFormat(state.settings.publication_format) &&
            state.settings.musicbrainz_verified_at &&
            state.genre_catalog.ready &&
            state.musicbrainz_configuration_identity,
        ),
        publicationDirty:
          providerDirty ||
          providerFailed ||
          hasPendingMetadataDraft(state, draftRef.current) ||
          hasPendingPublicationDraft(state, draftRef.current),
        platformBlocked,
        toolsBlocked,
        metadataBusy,
        catalogReady:
          !catalogRequiresVerification &&
          !catalogLoading &&
          state.genre_catalog.ready,
        commandPending: pending,
      },
      saveToolsDirectory,
      verifyTools,
      savePublication,
      finish,
      recheck,
    },
    platform: {
      locale,
      goos: state.platform.goos,
      goarch: state.platform.goarch,
      supported: state.platform.supported,
      reason: state.platform.reason,
    },
    directories: {
      kind: "tools",
      selected:
        toolsDirectory !== "" &&
        toolsDirectory === state.settings.tools_directory,
      fields: [
        {
          kind: "tools",
          value: toolsDirectory,
          onSelect: selectToolsDirectory,
        },
      ],
      locale,
      browse: browseServerDirectory,
      disabled: pending,
    },
    tools: {
      useModel() {
        return useSetupToolsModel({
          toolsDirectory: state.settings.tools_directory,
          onBlockedChange: updateToolsBlocked,
          hasGitHubToken: state.settings.has_github_token,
          onGitHubTokenChanged: async () => {
            await refresh();
          },
          initialSelected: toolSelection,
          onSelectedChange: rememberToolSelection,
        });
      },
    },
    publication: {
      directory: {
        kind: "output",
        fields: [
          {
            kind: "output",
            value: outputDirectory,
            onSelect: selectOutputDirectory,
          },
        ],
        locale,
        browse: browseServerDirectory,
        disabled: pending,
      },
      options: {
        locale,
        format,
        autoCompleteAlbums,
        removeSources,
        disabled: pending,
        onFormat: selectFormat,
        onAutoCompleteAlbums: selectAutoCompleteAlbums,
        onRemoveSources: selectRemoveSources,
      },
      metadata: {
        useModel() {
          return useSetupMetadataModel({
            state,
            refresh,
            onAcoustIDUnread(patch) {
              // An earlier GET must not restore a deleted key.
              acoustIDReadFence.current = refreshSequence.current;
              const current = stateRef.current;
              stateRef.current = {
                ...current,
                settings: { ...current.settings, ...patch },
              };
              setState(stateRef.current);
            },
            initialDraft: metadataDraft,
            onDraftChange: rememberMetadataDraft,
            verificationFailure,
            onVerificationFailure: setVerificationFailure,
            disabled: pending,
            onBusyChange: setMetadataBusy,
            onConfigurationDirtyChange: setProviderDirty,
            actionRef: metadataAction,
          });
        },
      },
      genres: {
        useModel() {
          useEffect(() => {
            setCatalogObserved(true);
            return () => setCatalogObserved(false);
          }, []);
          return {
            locale,
            state: catalogLoading
              ? "loading"
              : catalogRequiresVerification
                ? "idle"
                : genreCatalog.state,
            count: catalogRequiresVerification ? undefined : genreCatalog.count,
            requiresVerification: catalogRequiresVerification,
            disabled:
              pending ||
              metadataBusy ||
              platformBlocked ||
              catalogRequiresVerification,
            onLoad: genreCatalog.load,
          };
        },
      },
    },
    summary: {
      useModel() {
        return useSetupSummaryModel(state);
      },
    },
  };
}
