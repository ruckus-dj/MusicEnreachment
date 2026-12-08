import { useEffect, useRef, useState } from "react";
import type {
  SetupManagedToolCard,
  SetupWorkflowViewProps,
} from "../../../ui/features/setup/SetupScreenView";
import { setupMessages } from "../../../ui/features/setup/setupMessages";
import type { SetupReadiness } from "../../../ui/features/setup/setupStepValidation";
import type {
  SetupConfirmInstallOutcome,
  SetupInstallOutcome,
  SetupInstallPlan,
} from "../../../ui/features/setup/setupWorkflow";
import {
  browseDemoDirectory,
  demoDirectoryStart,
} from "../../fixtures/directoryBrowseDemo";
import { useI18n } from "../demoPreferences";
import {
  isValidMusicBrainzConfiguration,
  musicBrainzConfigurationFingerprint,
} from "../settings/providerValidation";
import type {
  DemoSettings,
  SettingsScreenProps,
} from "../settings/SettingsScreen";
import {
  initialDemoUnmanagedToolFiles,
  installPreflightDemo,
  isAbsoluteDemoServerPath,
} from "../settings/ToolLifecycleDemo";
import { toolDemoMessages } from "../tools/toolDemoMessages";
import type { SetupDraftSnapshot } from "./setupDraft";
import {
  type SetupToolKind,
  setupToolExecutables,
  setupToolReleases,
} from "./setupToolsLifecycle";
import {
  setupGenreCatalogEndpoint,
  useSetupGenreCatalogDemoProvider,
} from "./useSetupGenreCatalogDemoProvider";
import type { SetupToolDownloadActivity } from "./useSetupToolDownloadsDemoProvider";

/** Demo scheduling: the in-memory connection check must remain visibly busy. */
const demoMusicBrainzCheckDelayMs = 400;

type SetupScreenProps = SettingsScreenProps & {
  persistedStep?: number;
  onPersistStep?: (step: number) => void;
  routed?: boolean;
  /** Current tool activity supplied by the prototype data host, if available. */
  toolActivity?: Partial<SetupToolDownloadActivity>;
  initialDraft?: Pick<
    SetupDraftSnapshot,
    "toolsDirectory" | "lrclib" | "publicationAutoCompleteAlbums"
  >;
  onDraftChange?: (draft: {
    toolsDirectory?: string;
    lrclib?: boolean;
    publicationAutoCompleteAlbums?: boolean;
  }) => void;
  /** Endpoint whose genre catalog was already loaded in this tab. */
  initialGenreCatalogEndpoint?: string;
  onGenreCatalogReady?: (endpoint: string) => void;
};

/**
 * Demo data and commands for Setup, including draft persistence, tool
 * preflight and the simulated provider/catalog checks.
 */
export function useSetupScreenDemoProvider({
  settings,
  onSettings,
  persistedStep,
  onPersistStep,
  routed,
  toolActivity,
  initialDraft,
  onDraftChange,
  initialGenreCatalogEndpoint,
  onGenreCatalogReady,
}: SetupScreenProps): SetupWorkflowViewProps {
  const { locale } = useI18n();
  const [toolsDirectory, setToolsDirectory] = useState(
    initialDraft?.toolsDirectory ?? settings.toolsPath,
  );
  const lrclibDefault = initialDraft?.lrclib ?? settings.lrclibEnabled ?? true;
  const [lrclibDraft, setLrclibDraft] = useState(lrclibDefault);
  const autoCompleteAlbumsDefault =
    initialDraft?.publicationAutoCompleteAlbums ??
    settings.publicationAutoCompleteAlbums ??
    false;
  const [autoCompleteAlbumsDraft, setAutoCompleteAlbumsDraft] = useState(
    autoCompleteAlbumsDefault,
  );
  const [musicBrainzChanged, setMusicBrainzChanged] = useState(false);
  const [musicBrainzInvalid, setMusicBrainzInvalid] = useState(false);
  const [authConfigured, setAuthConfigured] = useState(false);
  const [authEnabled, setAuthEnabled] = useState(false);
  const [authUsername, setAuthUsername] = useState("");
  const [authPassword, setAuthPassword] = useState("");
  const [musicBrainzVerificationPending, setMusicBrainzVerificationPending] =
    useState(false);
  const checkTimer = useRef<ReturnType<typeof setTimeout> | undefined>(
    undefined,
  );
  const urlEdited = useRef(false);
  const latestSettings = useRef(settings);
  latestSettings.current = settings;
  const update = (values: Partial<DemoSettings>) =>
    onSettings(
      values.hasAcoustIDApplicationKey === undefined
        ? { ...settings, ...values }
        : {
            ...settings,
            ...values,
            // A direct key replacement keeps the tick only when the caller
            // also records the mocked API check.
            acoustIDVerified:
              values.acoustIDVerified === true &&
              values.hasAcoustIDApplicationKey === true,
          },
    );
  const toolSelection = settings.selectedRelease ?? {};
  const installations = settings.installations ?? [];
  const unmanagedToolFiles =
    settings.unmanagedToolFiles ?? initialDemoUnmanagedToolFiles;
  const activeInstallation = (kind: SetupToolKind) =>
    installations.find(
      (item) => item.package === kind && item.status === "active",
    );
  const verifiedInstallation = (kind: SetupToolKind) => {
    const active = activeInstallation(kind);
    const selected = toolSelection[kind];
    if (
      active &&
      selected &&
      settings.setupVerified?.[kind] === selected &&
      active.release === selected
    ) {
      return active;
    }
    return undefined;
  };
  const ffmpeg = verifiedInstallation("ffmpeg");
  const fpcalc = verifiedInstallation("fpcalc");
  const toolsReady = Boolean(ffmpeg && fpcalc);
  const platformMismatch = settings.platformMismatch ?? false;
  const outputPath = settings.outputCandidate;
  const format =
    settings.publicationFormat === "original"
      ? "source"
      : (settings.publicationFormat ?? "");
  const musicBrainzMode = settings.musicBrainzMode ?? "";
  const musicBrainzURL = settings.musicBrainzURL ?? "";
  const providerReady = isValidMusicBrainzConfiguration({
    mode: musicBrainzMode,
    url: musicBrainzURL,
  });
  const providerFingerprint = musicBrainzConfigurationFingerprint({
    mode: musicBrainzMode,
    url: musicBrainzURL,
    throttle: settings.musicBrainzThrottle,
    delay: settings.musicBrainzDelay,
  });
  const providerVerified =
    settings.musicBrainzVerified === true &&
    settings.musicBrainzVerifiedFingerprint === providerFingerprint &&
    authEnabled === authConfigured &&
    !authUsername &&
    !authPassword &&
    !musicBrainzVerificationPending;
  useEffect(
    () => () => {
      if (checkTimer.current !== undefined) {
        clearTimeout(checkTimer.current);
        checkTimer.current = undefined;
      }
    },
    [],
  );
  /**
   * The demo check performs no network work. It only settles a tab-local
   * proof for the exact mode, endpoint and request settings that were on
   * screen when it started.
   */
  const checkProvider = (mode: "" | "public" | "self-hosted", url: string) => {
    if (platformMismatch || checkTimer.current !== undefined) return;
    if (mode === "") return;
    if (!isValidMusicBrainzConfiguration({ mode, url })) {
      setMusicBrainzInvalid(true);
      setMusicBrainzChanged(true);
      return;
    }
    setMusicBrainzInvalid(false);
    setMusicBrainzChanged(true);
    setMusicBrainzVerificationPending(true);
    const fingerprint = musicBrainzConfigurationFingerprint({
      mode,
      url,
      throttle: latestSettings.current.musicBrainzThrottle,
      delay: latestSettings.current.musicBrainzDelay,
    });
    checkTimer.current = setTimeout(() => {
      checkTimer.current = undefined;
      setMusicBrainzVerificationPending(false);
      const current = latestSettings.current;
      const currentFingerprint = musicBrainzConfigurationFingerprint({
        mode: current.musicBrainzMode ?? "",
        url: current.musicBrainzURL ?? "",
        throttle: current.musicBrainzThrottle,
        delay: current.musicBrainzDelay,
      });
      if (currentFingerprint !== fingerprint) return;
      setMusicBrainzChanged(false);
      onSettings({
        ...current,
        musicBrainzVerified: true,
        musicBrainzVerifiedFingerprint: fingerprint,
      });
    }, demoMusicBrainzCheckDelayMs);
  };
  const genreCatalogEndpoint = setupGenreCatalogEndpoint(
    musicBrainzMode,
    musicBrainzURL,
  );
  const genreCatalog = useSetupGenreCatalogDemoProvider({
    endpoint: genreCatalogEndpoint,
    // A persisted catalog is proof only while the same configuration is also
    // known to have passed the separate connection check.
    initialReadyEndpoint: providerVerified
      ? initialGenreCatalogEndpoint
      : undefined,
  });
  const genreCatalogReady = providerVerified && genreCatalog.state === "ready";

  useEffect(() => {
    if (!genreCatalogReady || !genreCatalogEndpoint) return;
    onGenreCatalogReady?.(genreCatalogEndpoint);
  }, [genreCatalogEndpoint, genreCatalogReady, onGenreCatalogReady]);

  const nextTool = (["ffmpeg", "fpcalc"] as const).find(
    (kind) => !verifiedInstallation(kind),
  );

  const candidateToolsDirectory = toolsDirectory.trim();
  const outputValid = isAbsoluteDemoServerPath(outputPath.trim());
  const readiness: SetupReadiness = {
    platformBlocked: platformMismatch,
    pathChecked: settings.pathChecked,
    toolsDirectory: candidateToolsDirectory,
    toolsDirectoryValid: isAbsoluteDemoServerPath(candidateToolsDirectory),
    toolsDirectoryCommitted:
      settings.pathChecked &&
      candidateToolsDirectory === settings.toolsPath.trim(),
    toolsReady,
    outputSelected: Boolean(outputPath),
    outputValid,
    outputChecked: settings.outputChecked ?? false,
    formatSelected: Boolean(format),
    providerSelected: Boolean(musicBrainzMode),
    selfHosted: musicBrainzMode === "self-hosted",
    providerValid: providerReady,
    providerVerified,
    catalogReady: genreCatalogReady,
    publicationDirty:
      autoCompleteAlbumsDraft !==
      (settings.publicationAutoCompleteAlbums ?? false),
  };
  const changeToolsDirectory = (value: string) => {
    setToolsDirectory(value);
    onDraftChange?.({ toolsDirectory: value });
  };
  const changeLrclibDraft = (enabled: boolean) => {
    setLrclibDraft(enabled);
    onDraftChange?.({ lrclib: enabled });
  };
  // The checkbox only records a tab-local draft; Continue commits it so
  // automatic matching cannot start from an unconfirmed click.
  const changeAutoCompleteAlbumsDraft = (enabled: boolean) => {
    setAutoCompleteAlbumsDraft(enabled);
    onDraftChange?.({ publicationAutoCompleteAlbums: enabled });
  };
  const chooseOutputPath = (path: string) => {
    const candidate = path.trim();
    const accepted = isAbsoluteDemoServerPath(candidate);
    update({
      outputCandidate: candidate,
      outputChecked: accepted,
      musicBrainzVerified: false,
    });
    return accepted;
  };
  const preflightInstall = (kind: SetupToolKind, release: string) =>
    // Mirror the server: a clean preflight starts directly, and only exact
    // conflicts retain a plan for explicit approval.
    installPreflightDemo(
      settings.toolsPath,
      kind,
      release,
      installations,
      unmanagedToolFiles,
    );
  const requestInstall = (kind: SetupToolKind): SetupInstallOutcome => {
    const release = toolSelection[kind];
    if (!release || platformMismatch || toolActivity?.busyKinds?.has(kind))
      return { kind: "unavailable" };
    if (!isAbsoluteDemoServerPath(settings.toolsPath))
      return { kind: "missingPath" };
    const preflight = preflightInstall(kind, release);
    if (!preflight.conflicts.length) {
      toolActivity?.start?.(preflight);
      return { kind: "started" };
    }
    return {
      kind: "conflicts",
      plan: {
        kind,
        release,
        executables: setupToolExecutables(kind),
        conflicts: preflight.conflicts,
        targets: preflight.targets,
        token: preflight.token,
      },
    };
  };
  const confirmInstall = (
    plan: SetupInstallPlan,
  ): SetupConfirmInstallOutcome => {
    const release = toolSelection[plan.kind];
    const fresh =
      !platformMismatch &&
      !toolActivity?.busyKinds?.has(plan.kind) &&
      release &&
      isAbsoluteDemoServerPath(settings.toolsPath)
        ? preflightInstall(plan.kind, release)
        : undefined;
    if (!fresh || fresh.token !== plan.token)
      return {
        kind: "rejected",
        feedback: { kind: "message", key: "staleInstall" },
      };
    toolActivity?.start?.(fresh);
    return { kind: "started" };
  };
  const saveToolsDirectory = () => {
    if (platformMismatch || !readiness.toolsDirectoryValid) return false;
    const candidate = candidateToolsDirectory;
    changeToolsDirectory(candidate);
    if (candidate !== settings.toolsPath || !settings.pathChecked) {
      update({
        toolsPath: candidate,
        pathChecked: true,
        ...(candidate !== settings.toolsPath ? { setupVerified: {} } : {}),
      });
    }
    return true;
  };
  const publicationProven =
    outputValid &&
    Boolean(format) &&
    providerReady &&
    providerVerified &&
    genreCatalogReady;
  const savePublication = () => {
    if (platformMismatch || !publicationProven) return false;
    // Saving selections cannot earn connection or catalog proof.
    update({
      outputChecked: true,
      genresLoaded: true,
      lrclibEnabled: lrclibDraft,
      publicationAutoCompleteAlbums: autoCompleteAlbumsDraft,
    });
    return true;
  };
  const finish = () => {
    if (
      platformMismatch ||
      !readiness.toolsDirectoryCommitted ||
      !toolsReady ||
      !settings.outputChecked ||
      !publicationProven ||
      readiness.publicationDirty
    )
      return false;
    update({ currentOutput: outputPath });
    return true;
  };

  return {
    locale,
    workflow: {
      readiness,
      persistedStep,
      onPersistStep,
      routed,
      saveToolsDirectory,
      savePublication,
      finish,
      resetLrclibDraft: () => changeLrclibDraft(settings.lrclibEnabled ?? true),
      summaryHelp:
        locale === "ru"
          ? "Итог составлен по выбранным данным прототипа. Если что-то не готово, вернитесь к нужному шагу."
          : "The summary uses the prototype’s selections. If anything is not ready, return to the relevant step.",
      summaryCheckedNotice:
        locale === "ru"
          ? "Настройки прототипа проверены."
          : "Prototype selections checked.",
    },
    directories: {
      kind: "tools",
      selected: settings.pathChecked && toolsDirectory === settings.toolsPath,
      fields: [
        {
          kind: "tools",
          value: toolsDirectory,
          onSelect: changeToolsDirectory,
        },
      ],
      locale,
      browse: browseDemoDirectory,
      resolveInitialPath: demoDirectoryStart,
    },
    tools: {
      locale,
      description: setupMessages[locale].toolDescription,
      managed: {
        requestInstall,
        confirmInstall,
        downloads: toolActivity?.downloads,
        token: {
          simulatedCopy: toolDemoMessages[locale],
          hasToken: settings.hasGitHubToken ?? false,
          save: (draft) => {
            if (!draft.trim()) return false;
            update({ hasGitHubToken: true });
            return true;
          },
          remove: () => update({ hasGitHubToken: false }),
        },
        cards: {
          installDisabled: platformMismatch,
          tools: (["ffmpeg", "fpcalc"] as const).map(
            (kind): SetupManagedToolCard => {
              const verified = verifiedInstallation(kind);
              if (verified) {
                return {
                  kind,
                  state: "ready",
                  versions: [
                    {
                      id: verified.id,
                      version: verified.release,
                      active: verified.status === "active",
                    },
                  ],
                };
              }
              const selected = toolSelection[kind];
              const pendingDownload =
                toolActivity?.busyKinds?.has(kind) ?? false;
              return {
                kind,
                state: "install",
                releases: setupToolReleases[kind].map((identity) => ({
                  identity,
                })),
                selected: selected ?? null,
                pending: pendingDownload,
                onSelect: (identity) =>
                  update({
                    selectedRelease: {
                      ...toolSelection,
                      [kind]: identity ?? undefined,
                    },
                    setupVerified: {
                      ...settings.setupVerified,
                      [kind]: undefined,
                    },
                    setupFailures: {
                      ...settings.setupFailures,
                      [kind]: undefined,
                    },
                  }),
                verification: { state: "available" },
                executables: setupToolExecutables(kind),
              };
            },
          ),
          nextTool: toolsReady ? undefined : nextTool,
        },
      },
    },
    publication: {
      directory: {
        kind: "output",
        fields: [
          {
            kind: "output",
            value: outputPath,
            onSelect: chooseOutputPath,
          },
        ],
        locale,
        browse: browseDemoDirectory,
        resolveInitialPath: demoDirectoryStart,
      },
      options: {
        locale,
        format,
        autoCompleteAlbums: autoCompleteAlbumsDraft,
        removeSources: settings.sourceCleanupEnabled ?? false,
        onFormat: (value) =>
          update({
            publicationFormat: value === "source" ? "original" : value,
          }),
        onAutoCompleteAlbums: changeAutoCompleteAlbumsDraft,
        onRemoveSources: (sourceCleanupEnabled) =>
          update({ sourceCleanupEnabled }),
      },
      metadata: {
        providers: {
          locale,
          mode: musicBrainzMode,
          baseURL: musicBrainzURL,
          verification: providerVerified
            ? "verified"
            : musicBrainzChanged
              ? "changed"
              : "untested",
          verificationPending: musicBrainzVerificationPending,
          disabled: platformMismatch || musicBrainzVerificationPending,
          basicAuth: {
            configured: authConfigured,
            enabled: authEnabled,
            username: authUsername,
            password: authPassword,
            disabled: platformMismatch || musicBrainzVerificationPending,
            onEnabledChange: (enabled) => {
              setAuthEnabled(enabled);
              setAuthUsername("");
              setAuthPassword("");
            },
            onUsernameChange: setAuthUsername,
            onPasswordChange: setAuthPassword,
          },
          verifyDisabled:
            authEnabled &&
            (!authConfigured || !!authUsername || !!authPassword) &&
            (!authUsername.trim() || !authPassword),
          lrclib: { enabled: lrclibDraft, onChange: changeLrclibDraft },
          onVerify: () => {
            urlEdited.current = false;
            setAuthConfigured(authEnabled);
            setAuthUsername("");
            setAuthPassword("");
            checkProvider(musicBrainzMode, musicBrainzURL);
          },
          onBaseURLBlur: () => {
            if (!urlEdited.current || musicBrainzMode !== "self-hosted") return;
            urlEdited.current = false;
            if (!musicBrainzURL.trim()) return;
            checkProvider("self-hosted", musicBrainzURL);
          },
          onModeChange: (mode) => {
            setAuthConfigured(false);
            setAuthEnabled(false);
            setAuthUsername("");
            setAuthPassword("");
            urlEdited.current = false;
            setMusicBrainzInvalid(false);
            setMusicBrainzChanged(true);
            update({ musicBrainzMode: mode, musicBrainzVerified: false });
            // The public service proves itself as soon as it is chosen; a
            // self-hosted address waits until the user finishes editing it.
            if (mode === "public") checkProvider("public", "");
          },
          onBaseURLChange: (musicBrainzURL) => {
            setAuthConfigured(false);
            setAuthEnabled(false);
            setAuthUsername("");
            setAuthPassword("");
            urlEdited.current = true;
            setMusicBrainzInvalid(false);
            setMusicBrainzChanged(true);
            update({ musicBrainzURL, musicBrainzVerified: false });
          },
        },
        invalidConfiguration: musicBrainzInvalid,
        acoustIDCommands: platformMismatch
          ? undefined
          : {
              hasKey: settings.hasAcoustIDApplicationKey ?? false,
              verified:
                settings.hasAcoustIDApplicationKey === true &&
                settings.acoustIDVerified === true,
              save: (draft) => {
                if (!draft) return false;
                // The prototype stands in for a successful write-only API check.
                update({
                  hasAcoustIDApplicationKey: true,
                  acoustIDVerified: true,
                });
                return true;
              },
              remove: () =>
                update({
                  hasAcoustIDApplicationKey: false,
                  acoustIDVerified: false,
                }),
            },
      },
      genres: {
        locale,
        state: genreCatalog.state,
        count: genreCatalog.count,
        disabled:
          musicBrainzMode === "" || platformMismatch || !providerVerified,
        requiresVerification: !providerVerified,
        // Loading the catalog never doubles as a connection check: it only
        // reads the fixture for the already verified configuration.
        onLoad: () => {
          if (!providerVerified) return;
          genreCatalog.load();
        },
      },
    },
    summaryValues: {
      publication: {
        directory: outputPath,
        format,
        removeSources: settings.sourceCleanupEnabled ?? false,
        autoCompleteAlbums: settings.publicationAutoCompleteAlbums ?? false,
      },
      tools: {
        ffmpeg: ffmpeg
          ? { state: "ready", version: ffmpeg.release }
          : { state: "unknown" },
        fpcalc: fpcalc
          ? { state: "ready", version: fpcalc.release }
          : { state: "unknown" },
      },
      metadata: {
        lrclibEnabled: settings.lrclibEnabled ?? true,
        hasAcoustIdKey: settings.hasAcoustIDApplicationKey ?? false,
        musicbrainz: {
          verified: providerVerified,
          endpoint:
            musicBrainzMode === "self-hosted" ? musicBrainzURL : undefined,
        },
        genreCatalogReady,
      },
      technical: {
        toolsDirectory: settings.toolsPath,
      },
      showNextStep: true,
    },
  };
}
