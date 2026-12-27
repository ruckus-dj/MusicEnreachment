import { useEffect, useRef, useState } from "react";
import type { BrowseDirectory } from "../../../ui/components/DirectoryPickerView";
import {
  type BackgroundLoadFieldID,
  type BackgroundLoadNumbers,
  backgroundLoadInvalidFields,
  backgroundLoadNumbers,
  backgroundLoadQueueFieldIDs,
  backgroundLoadQueueIDs,
  backgroundLoadValues,
} from "../../../ui/features/settings/backgroundLoadSettings";
import type { ProviderOrderModel } from "../../../ui/features/settings/ProviderOrder";
import { searchIntervalHours } from "../../../ui/features/settings/SettingsProvidersSection";
import type {
  SettingsScreenTabsViewProps,
  SettingsScreenViewProps,
} from "../../../ui/features/settings/SettingsScreenView";
import type { SettingsFocusField } from "../../../ui/features/settings/settingsFocus";
import type {
  SettingsActionResult,
  SettingsConflictGroup,
  SettingsDraftConflict,
  SettingsDraftSaveResult,
  SettingsNoticeCode,
  SettingsReview,
  SettingsReviewEvent,
} from "../../../ui/features/settings/settingsInteractions";
import { useI18n } from "../demoPreferences";
import { genreCatalog } from "../genres/catalogue";
import type {
  DemoToolMovePlan,
  SetupToolDownloadActivity,
} from "../setup/useSetupToolDownloadsDemoProvider";
import { overlapsAnyDemoPath } from "../sources/demoPathValidation";
import { useGitHubTokenDemo } from "../tools/useGitHubTokenDemo";
import { type ProviderPreferences, providerOrder } from "./providerOrder";
import {
  isValidMusicBrainzConfiguration,
  type MusicBrainzConfiguration,
  musicBrainzConfigurationFingerprint,
} from "./providerValidation";
import {
  defaultPublicationTemplate,
  validDemoPublicationTemplate,
} from "./publicationTemplateDemo";
import {
  backgroundLoadDraftField,
  backgroundLoadDraftFields,
  backgroundLoadDraftPatch,
  backgroundLoadTextFields,
  backgroundLoadValuesFromDraft,
  editSearchInterval,
  getSettingsDraftStorage,
  mergeSettingsDraft,
  readSettingsDraft,
  rebaseSettingsDraft,
  type SettingsDraftField,
  type SettingsTextDraft,
  searchIntervalFields,
  settingsDraftConflicts,
  settingsDraftIsDirty,
  validConcurrency,
  writeSettingsDraft,
} from "./settingsDraft";
import {
  activateDemoInstallation,
  availableToolReleases,
  canDeleteDemoInstallation,
  type DemoInstallation,
  initialDemoInstallations,
  initialDemoUnmanagedToolFiles,
  installPreflightDemo,
  isAbsoluteDemoServerPath,
  type ManagedToolPackage,
  managedDemoFileCount,
  movePreflightDemo,
} from "./ToolLifecycleDemo";
import { useToolCatalogDemoProvider } from "./useToolCatalogDemoProvider";

const inactiveDirectoryBrowse: BrowseDirectory = async (path) => ({
  currentPath: path || "/",
  parentPath: "",
  directories: [],
  offset: 0,
});

const validProviderDelay = (value: string) => {
  const trimmed = value.trim();
  return (
    trimmed === "" || (/^\d+(?:\.\d+)?$/.test(trimmed) && Number(trimmed) <= 60)
  );
};

const matchingThresholdNumber = (value: string) => {
  const normalized = value.trim().replace(",", ".");
  if (!/^(?:\d+(?:\.\d*)?|\.\d+)$/.test(normalized)) return undefined;
  const numeric = Number(normalized);
  if (!Number.isFinite(numeric) || numeric < 0 || numeric > 1) return undefined;
  return numeric;
};

export interface DemoSettings {
  preferences?: ProviderPreferences;
  toolsPath: string;
  workDirectory: string;
  publicationTemplate?: string;
  toolsChecked: boolean;
  toolsUpdated: boolean;
  pathChecked: boolean;
  genresLoaded: boolean;
  outputCandidate: string;
  outputDemoExecution: "idle" | "queued" | "running" | "claimed";
  currentOutput?: string;
  publicationFormat?: "" | "original" | "mka" | "m4a";
  musicBrainzMode?: "" | "public" | "self-hosted";
  musicBrainzURL?: string;
  musicBrainzThrottle?: boolean;
  musicBrainzDelay?: string;
  musicBrainzMetadataInterval?: string;
  searchIntervals?: Record<"musicbrainz" | "local", string>;
  musicBrainzVerified?: boolean;
  musicBrainzVerifiedFingerprint?: string;
  hasAcoustIDApplicationKey?: boolean;
  /** Mocked successful API check for the saved AcoustID key. */
  acoustIDVerified?: boolean;
  hasGitHubToken?: boolean;
  lrclibEnabled?: boolean;
  concurrency?: string;
  backgroundLoad?: BackgroundLoadNumbers;
  matchingPairThreshold?: string;
  logLevel?: "" | "debug" | "info" | "warn" | "error";
  platformMismatch?: boolean;
  installations?: DemoInstallation[];
  unmanagedToolFiles?: readonly string[];
  selectedRelease?: Partial<Record<ManagedToolPackage, string>>;
  setupVerified?: Partial<Record<ManagedToolPackage, string>>;
  toolCatalog?: Record<ManagedToolPackage, string[]>;
  runtimeSaved?: boolean;
  sourceCleanupEnabled?: boolean;
  publicationAutoCompleteAlbums?: boolean;
  setupFailures?: Partial<Record<ManagedToolPackage, string>>;
  outputChecked?: boolean;
}

const initialDemoBackgroundLoad: BackgroundLoadNumbers = {
  queue_workers: {
    "source-scan": 4,
    "matching-local": 4,
    "publication-preparation": 4,
  },
  subprocess_limit: 4,
  musicbrainz_self_hosted_concurrency: 4,
};

export const initialDemoSettings: DemoSettings = {
  toolsPath: "/var/lib/melotrove/tools",
  workDirectory: "",
  publicationTemplate: defaultPublicationTemplate,
  toolsChecked: false,
  toolsUpdated: false,
  pathChecked: false,
  genresLoaded: false,
  outputCandidate: "",
  outputDemoExecution: "idle",
  currentOutput: "/srv/music",
  publicationFormat: "mka",
  musicBrainzMode: "",
  musicBrainzURL: "",
  musicBrainzThrottle: false,
  musicBrainzDelay: "",
  musicBrainzMetadataInterval: "336",
  musicBrainzVerified: false,
  hasAcoustIDApplicationKey: false,
  acoustIDVerified: false,
  lrclibEnabled: true,
  concurrency: "4",
  backgroundLoad: initialDemoBackgroundLoad,
  matchingPairThreshold: "0.70",
  logLevel: "info",
  platformMismatch: false,
  installations: initialDemoInstallations,
  unmanagedToolFiles: initialDemoUnmanagedToolFiles,
  selectedRelease: {},
  toolCatalog: availableToolReleases,
  runtimeSaved: false,
  sourceCleanupEnabled: false,
  publicationAutoCompleteAlbums: false,
};

type DemoMusicBrainzCheckResult = { ok: boolean };
export type DemoMusicBrainzCheck = (
  configuration: MusicBrainzConfiguration,
) => DemoMusicBrainzCheckResult | Promise<DemoMusicBrainzCheckResult>;

type PendingMusicBrainzCheck = {
  check: DemoMusicBrainzCheck;
  configuration: MusicBrainzConfiguration;
  fingerprint: string;
  draftSignature: string;
  saving: boolean;
};

export type SettingsScreenProps = {
  libraryPriorities?: ProviderOrderModel["library"];
  settings: DemoSettings;
  onSettings: (settings: DemoSettings) => void;
  onOutputReset?: (nextPath: string) => void;
  workDirectoryBusy?: boolean;
  sourceRoots?: string[];
  browseDirectory?: BrowseDirectory;
  resolveDirectoryPath?: (path: string) => string;
  /** Optional demo check; omitted keeps the immediate accepted result. */
  checkMusicBrainz?: DemoMusicBrainzCheck;
  /** Route-independent tool-download host owned above Settings. */
  toolActivity?: Partial<SetupToolDownloadActivity>;
  toolMoves?: {
    active: boolean;
    visible: boolean;
    start: (plan: DemoToolMovePlan) => void;
  };
};

type SearchIntervalField = (typeof searchIntervalFields)[number];
const searchIntervalCodes = {
  musicBrainzSearchInterval: "musicbrainz",
  localSearchInterval: "local",
} as const;

function settingsTextBaseline(settings: DemoSettings): SettingsTextDraft {
  return {
    concurrency: settings.concurrency ?? "4",
    matchingPairThreshold: settings.matchingPairThreshold ?? "0.70",
    toolsPath: settings.toolsPath,
    toolsPathCandidate: settings.toolsPath,
    publicationTemplate:
      settings.publicationTemplate ?? defaultPublicationTemplate,
    workDirectory: settings.workDirectory,
    outputDirectory: settings.currentOutput ?? "/srv/music",
    musicBrainzMode: settings.musicBrainzMode ?? "",
    musicBrainzURL: settings.musicBrainzURL ?? "",
    musicBrainzDelay: settings.musicBrainzDelay ?? "",
    musicBrainzMetadataInterval: settings.musicBrainzMetadataInterval ?? "336",
    musicBrainzSearchInterval: settings.searchIntervals?.musicbrainz ?? "720",
    localSearchInterval: settings.searchIntervals?.local ?? "720",
    ...backgroundLoadDraftPatch(
      backgroundLoadValues(
        settings.backgroundLoad ?? initialDemoBackgroundLoad,
      ),
    ),
  };
}

type FolderDraftField =
  | "publicationTemplate"
  | "workDirectory"
  | "outputDirectory";
type FolderReplacement = {
  field: FolderDraftField;
  saved: string;
  draft: string;
};

const conflictGroups: readonly SettingsConflictGroup[] = [
  "concurrency",
  "matchingThreshold",
  ...searchIntervalFields,
  "publicationTemplate",
  "workDirectory",
  "outputDirectory",
  "toolsDirectory",
  "musicBrainz",
  "backgroundLoad",
];

const conflictGroupFields: Record<
  SettingsConflictGroup,
  readonly (keyof SettingsTextDraft)[]
> = {
  concurrency: ["concurrency"],
  matchingThreshold: ["matchingPairThreshold"],
  musicBrainzSearchInterval: ["musicBrainzSearchInterval"],
  localSearchInterval: ["localSearchInterval"],
  publicationTemplate: ["publicationTemplate"],
  workDirectory: ["workDirectory"],
  outputDirectory: ["outputDirectory"],
  toolsDirectory: ["toolsPath"],
  musicBrainz: [
    "musicBrainzMode",
    "musicBrainzURL",
    "musicBrainzDelay",
    "musicBrainzMetadataInterval",
  ],
  backgroundLoad: backgroundLoadTextFields,
};

const displaySettingValue = (value: string) => `«${value}»`;

function conflictGroupValue(
  group: SettingsConflictGroup,
  values: SettingsTextDraft,
) {
  switch (group) {
    case "musicBrainz": {
      const mode = values.musicBrainzMode;
      if (mode !== "self-hosted")
        return [
          displaySettingValue(mode || "—"),
          displaySettingValue(values.musicBrainzMetadataInterval),
        ].join(" ");
      return [
        displaySettingValue(mode),
        displaySettingValue(values.musicBrainzURL),
        displaySettingValue(values.musicBrainzDelay),
        displaySettingValue(values.musicBrainzMetadataInterval),
      ].join(" ");
    }
    case "concurrency":
      return displaySettingValue(values.concurrency);
    case "matchingThreshold":
      return displaySettingValue(values.matchingPairThreshold);
    case "musicBrainzSearchInterval":
    case "localSearchInterval":
      return displaySettingValue(values[group]);
    case "publicationTemplate":
      return displaySettingValue(values.publicationTemplate);
    case "workDirectory":
      return displaySettingValue(values.workDirectory);
    case "outputDirectory":
      return displaySettingValue(values.outputDirectory);
    case "toolsDirectory":
      return displaySettingValue(values.toolsPath);
    case "backgroundLoad":
      return [
        ...backgroundLoadQueueIDs.map(
          (queue) =>
            `${queue} ${values[backgroundLoadDraftFields.queueWorkers[queue]]}`,
        ),
        `subprocesses ${values[backgroundLoadDraftFields.subprocessLimit]}`,
        `self-hosted MusicBrainz ${values[backgroundLoadDraftFields.selfHostedConcurrency]}`,
      ].join(", ");
  }
}

function conflictGroupValuesEqual(
  group: SettingsConflictGroup,
  left: SettingsTextDraft,
  right: SettingsTextDraft,
) {
  return (
    conflictGroupFields[group].every((field) => left[field] === right[field]) &&
    (group !== "toolsDirectory" ||
      left.toolsPathCandidate === right.toolsPathCandidate)
  );
}

function conflictGroupSignature(
  group: SettingsConflictGroup,
  values: SettingsTextDraft,
) {
  return JSON.stringify(
    conflictGroupFields[group].map((field) => values[field]),
  );
}

type SettingsPackage =
  SettingsScreenTabsViewProps["tools"]["packages"]["packages"][number];
const managedToolKinds = ["ffmpeg", "fpcalc"] as const;

type ValueReplacement = {
  group:
    | "concurrency"
    | "matchingThreshold"
    | SearchIntervalField
    | "musicBrainz"
    | "toolsDirectory"
    | "backgroundLoad";
  saved: SettingsTextDraft;
  draft: SettingsTextDraft;
  details: { saved: string; draft: string };
};

type MovePlan = ReturnType<typeof movePreflightDemo> & {
  sourceDirectory: string;
  removeOld: boolean;
};

type SettingsApproval =
  | { kind: "folder"; replacement: FolderReplacement }
  | { kind: "value"; replacement: ValueReplacement }
  | { kind: "outputReset"; path: string; expected: string }
  | { kind: "install"; preflight: ReturnType<typeof installPreflightDemo> }
  | { kind: "move"; preflight: MovePlan };

type ReviewRequired = Extract<SettingsActionResult, { kind: "review" }>;
type StaleConflict = Extract<SettingsActionResult, { kind: "staleConflict" }>;
type DraftValidation = Extract<SettingsDraftSaveResult, { kind: "invalid" }>;

const invalidField = (field: SettingsFocusField): DraftValidation => ({
  kind: "invalid",
  field,
});

/**
 * The demo provider owns draft persistence and command admission. Review
 * receipts retain their original preflight data, not the dialog's open state.
 */
export function useDemoSettingsModel({
  libraryPriorities,
  settings,
  onSettings,
  onOutputReset,
  workDirectoryBusy = false,
  sourceRoots = [],
  browseDirectory,
  resolveDirectoryPath,
  checkMusicBrainz,
  toolActivity,
  toolMoves,
}: SettingsScreenProps): SettingsScreenViewProps {
  const { locale } = useI18n();
  /**
   * Unrelated settings saves preserve AcoustID proof. Only a caller that
   * records an AcoustID change may set the tick, and it survives only while a
   * key is saved.
   */
  const commitSettings = (
    next: DemoSettings,
    acoustIDVerified?: boolean,
  ): void => {
    onSettings(
      acoustIDVerified === undefined
        ? next
        : {
            ...next,
            acoustIDVerified:
              acoustIDVerified === true &&
              next.hasAcoustIDApplicationKey === true,
          },
    );
  };
  const toolCatalog = useToolCatalogDemoProvider();
  const publishReview = useRef<((event: SettingsReviewEvent) => void) | null>(
    null,
  );
  const [authConfigured, setAuthConfigured] = useState(false);
  const [authEnabled, setAuthEnabled] = useState(false);
  const [authUsername, setAuthUsername] = useState("");
  const [authPassword, setAuthPassword] = useState("");
  const [notice, setNotice] = useState<SettingsNoticeCode | "">("");
  const [approvals] = useState(() => new WeakMap<object, SettingsApproval>());
  const requireReview = (
    approval: SettingsApproval,
    describe: (receipt: object) => SettingsReview,
  ): ReviewRequired => {
    const receipt = {};
    approvals.set(receipt, approval);
    return { kind: "review", review: describe(receipt) };
  };
  const [removeOld, setRemoveOld] = useState(false);
  const [moveError, setMoveError] = useState<"invalidPath" | "pathOverlap">();
  const [draftState, setDraftState] = useState(() => {
    const baseline = settingsTextBaseline(settings);
    const restored = readSettingsDraft(getSettingsDraftStorage());
    return restored
      ? rebaseSettingsDraft(restored, baseline)
      : { value: baseline, baseline };
  });
  const [pendingMusicBrainzCheck, setPendingMusicBrainzCheck] =
    useState<PendingMusicBrainzCheck>();
  const providerCheckLock = useRef(false);
  const [providerCheckFailed, setProviderCheckFailed] = useState(false);
  const latestProviderContext = useRef({ settings, draftState, onSettings });
  latestProviderContext.current = { settings, draftState, onSettings };
  useEffect(() => {
    if (!pendingMusicBrainzCheck) return;
    let active = true;
    const attempt = pendingMusicBrainzCheck;
    const complete = async () => {
      let ok = false;
      try {
        ok = (await attempt.check(attempt.configuration)).ok;
      } catch {
        // The prototype uses the same safe feedback for a failed check.
      }
      if (!active) return;
      providerCheckLock.current = false;
      setPendingMusicBrainzCheck(undefined);
      const { settings, draftState } = latestProviderContext.current;
      const configuration: MusicBrainzConfiguration = {
        mode: settings.musicBrainzMode ?? "",
        url: settings.musicBrainzURL,
        throttle: settings.musicBrainzThrottle,
        delay: settings.musicBrainzDelay,
      };
      if (
        musicBrainzConfigurationFingerprint(configuration) !==
          attempt.fingerprint ||
        conflictGroupSignature("musicBrainz", draftState.value) !==
          attempt.draftSignature
      ) {
        setNotice("staleSettings");
        return;
      }
      if (!ok) {
        setProviderCheckFailed(true);
        return;
      }
      commitSettings({
        ...settings,
        musicBrainzVerified: true,
        musicBrainzVerifiedFingerprint: attempt.fingerprint,
      });
      setNotice("musicBrainzChecked");
    };
    void complete();
    return () => {
      active = false;
    };
  }, [pendingMusicBrainzCheck]);
  const moveCandidate = draftState.value.toolsPathCandidate;
  const [lastGenreRefresh, setLastGenreRefresh] = useState<string | null>(null);
  const [fieldErrors, setFieldErrors] = useState<
    Partial<Record<keyof SettingsTextDraft, true>>
  >({});
  const [draftStorageWarning, setDraftStorageWarning] = useState(false);
  const previousDraftDirty = useRef(false);
  const currentDraftValues = settingsTextBaseline(settings);
  const draftConflicts = settingsDraftConflicts(
    draftState.baseline,
    currentDraftValues,
    draftState.value,
  );
  const draftDirty = settingsDraftIsDirty(
    draftState.value,
    draftState.baseline,
  );
  const conflictGroupsPresent = conflictGroups.filter((group) =>
    conflictGroupFields[group].some((field) => draftConflicts.includes(field)),
  );
  const updateDraft = (values: Partial<SettingsTextDraft>) =>
    setDraftState((current) => ({
      ...current,
      value: { ...current.value, ...values },
    }));
  const fieldDirty = (key: keyof SettingsTextDraft) =>
    draftState.value[key] !== draftState.baseline[key];
  const providerFields = [
    "musicBrainzMode",
    "musicBrainzURL",
    "musicBrainzDelay",
    "musicBrainzMetadataInterval",
  ] as const;
  const selfHostedDraft = draftState.value.musicBrainzMode === "self-hosted";
  const isApplicableProviderField = (field: keyof SettingsTextDraft) =>
    field === "musicBrainzMode" ||
    field === "musicBrainzMetadataInterval" ||
    (selfHostedDraft &&
      (field === "musicBrainzURL" || field === "musicBrainzDelay"));
  const providerDirty = providerFields.some(
    (field) => isApplicableProviderField(field) && fieldDirty(field),
  );
  const groupHasConflict = (group: SettingsConflictGroup) =>
    conflictGroupFields[group].some((field) => draftConflicts.includes(field));
  const takeSavedGroup = (group: SettingsConflictGroup) => {
    const saved = currentDraftValues;
    const fields = conflictGroupFields[group];
    setDraftState((current) => {
      const value = { ...current.value };
      const baseline = { ...current.baseline };
      for (const field of fields) {
        Object.assign(value, { [field]: saved[field] });
        Object.assign(baseline, { [field]: saved[field] });
      }
      if (group === "toolsDirectory") {
        value.toolsPathCandidate = saved.toolsPathCandidate;
        baseline.toolsPathCandidate = saved.toolsPathCandidate;
      }
      return { value, baseline };
    });
    setFieldErrors((current) => {
      const next = { ...current };
      for (const field of fields) delete next[field];
      return next;
    });
    if (group === "toolsDirectory") {
      setMoveError(undefined);
      setNotice("");
    }
  };
  const confirmValueConflict = (
    group: ValueReplacement["group"],
    approval?: ValueReplacement,
    options?: {
      details?: ValueReplacement["details"];
    },
  ): ReviewRequired | StaleConflict | undefined => {
    if (approval) {
      if (
        approval.group === group &&
        groupHasConflict(group) &&
        conflictGroupValuesEqual(group, currentDraftValues, approval.saved) &&
        conflictGroupValuesEqual(group, draftState.value, approval.draft)
      )
        return;
      setNotice("staleSettings");
      return { kind: "staleConflict", group };
    }
    if (!groupHasConflict(group)) return;
    const saved = { ...currentDraftValues };
    const draft = { ...draftState.value };
    const replacement = {
      group,
      saved,
      draft,
      details: options?.details ?? {
        saved: conflictGroupValue(group, saved),
        draft: conflictGroupValue(group, draft),
      },
    };
    return requireReview({ kind: "value", replacement }, (receipt) => ({
      kind: "conflict",
      receipt,
      values: replacement.details,
      ...(group in searchIntervalCodes && {
        replacement: { group, value: replacement.details.saved },
      }),
    }));
  };
  useEffect(() => {
    const persisted = writeSettingsDraft(
      getSettingsDraftStorage(),
      draftDirty ? draftState : null,
    );
    if (!persisted && (draftDirty || previousDraftDirty.current))
      setDraftStorageWarning(true);
    else if (persisted) setDraftStorageWarning(false);
    previousDraftDirty.current = draftDirty;
  }, [draftDirty, draftState]);
  useEffect(() => {
    const current = settingsTextBaseline(settings);
    setDraftState((draft) => rebaseSettingsDraft(draft, current));
  }, [settings]);
  const validateDraft = (value = draftState.value) => {
    const errors: Partial<Record<keyof SettingsTextDraft, true>> = {};
    if (providerDirty && !value.musicBrainzMode) errors.musicBrainzMode = true;
    if (!validConcurrency(value.concurrency)) errors.concurrency = true;
    if (matchingThresholdNumber(value.matchingPairThreshold) === undefined)
      errors.matchingPairThreshold = true;
    const backgroundInvalid = backgroundLoadInvalidFields(
      backgroundLoadValuesFromDraft(value),
    );
    const backgroundFieldIDs = [
      ...backgroundLoadQueueIDs.map(
        (queue) => backgroundLoadQueueFieldIDs[queue],
      ),
      "subprocess_limit" as const,
      "musicbrainz_self_hosted_concurrency" as const,
    ];
    for (const fieldID of backgroundFieldIDs)
      if (backgroundInvalid[fieldID])
        errors[backgroundLoadDraftField(fieldID)] = true;
    if (
      providerDirty &&
      value.musicBrainzMode === "self-hosted" &&
      !isValidMusicBrainzConfiguration({
        mode: value.musicBrainzMode,
        url: value.musicBrainzURL,
        throttle: settings.musicBrainzThrottle,
        delay: value.musicBrainzDelay,
      })
    )
      errors.musicBrainzURL = true;
    if (
      providerDirty &&
      value.musicBrainzMode === "self-hosted" &&
      !validProviderDelay(value.musicBrainzDelay)
    )
      errors.musicBrainzDelay = true;
    if (
      providerDirty &&
      (!/^\d+$/.test(value.musicBrainzMetadataInterval) ||
        Number(value.musicBrainzMetadataInterval) < 24 ||
        Number(value.musicBrainzMetadataInterval) > 2562047)
    )
      errors.musicBrainzMetadataInterval = true;
    setFieldErrors(errors);
    if (Object.keys(errors).length) {
      const firstBackground = backgroundLoadTextFields.find(
        (field) => errors[field],
      );
      const first = errors.concurrency
        ? "concurrency"
        : firstBackground
          ? firstBackground
          : errors.matchingPairThreshold
            ? "matchingThreshold"
            : errors.musicBrainzMode
              ? "musicBrainzMode"
              : errors.musicBrainzURL
                ? "musicBrainzURL"
                : errors.musicBrainzDelay
                  ? "musicBrainzDelay"
                  : "musicBrainzMetadataInterval";
      const leaveMessages = {
        concurrency: "concurrencyMustBePositive",
        matchingThreshold: "matchingThresholdMustBeInRange",
        musicBrainzMode: "saveLeaveInvalid",
        musicBrainzURL: "invalidMusicBrainzUrl",
        musicBrainzDelay: "invalidMusicBrainzDelay",
        musicBrainzMetadataInterval: "saveLeaveInvalid",
      } as const;
      return {
        ...invalidField(first as SettingsFocusField),
        reason: firstBackground
          ? "backgroundLoadMustBeInRange"
          : leaveMessages[first as keyof typeof leaveMessages],
      } satisfies DraftValidation;
    }
    return undefined;
  };
  const commitDraft = (): SettingsDraftSaveResult => {
    if (!draftDirty) return { kind: "saved" };
    if (draftConflicts.length) return { kind: "blocked" };
    setNotice("");
    const merged = mergeSettingsDraft(draftState, currentDraftValues);
    const invalid = validateDraft(merged);
    if (invalid) return invalid;
    const intervals = {
      musicBrainzSearchInterval: merged.musicBrainzSearchInterval,
      localSearchInterval: merged.localSearchInterval,
    };
    for (const field of searchIntervalFields) {
      const hours = searchIntervalHours(merged[field]);
      if (hours === undefined)
        return { ...invalidField(field), reason: "saveLeaveInvalid" };
      intervals[field] = String(hours);
    }
    const {
      concurrency,
      matchingPairThreshold,
      musicBrainzMode,
      publicationTemplate,
      workDirectory,
    } = merged;
    const musicBrainzURL = selfHostedDraft
      ? merged.musicBrainzURL
      : currentDraftValues.musicBrainzURL;
    const musicBrainzDelay = selfHostedDraft
      ? merged.musicBrainzDelay
      : currentDraftValues.musicBrainzDelay;
    if (fieldDirty("publicationTemplate")) {
      const reason = validateTemplate(publicationTemplate);
      if (reason) return { kind: "blocked", reason };
    }
    if (fieldDirty("workDirectory")) {
      const reason = validateWorkDirectory(workDirectory);
      if (reason) return { kind: "blocked", reason };
    }
    const configuration = {
      mode: musicBrainzMode,
      url: musicBrainzURL,
      throttle: settings.musicBrainzThrottle,
      delay: musicBrainzDelay,
    };
    if (providerDirty && !isValidMusicBrainzConfiguration(configuration)) {
      const field = musicBrainzMode ? "musicBrainzURL" : "musicBrainzMode";
      setFieldErrors((current) => ({
        ...current,
        [field]: true,
      }));
      return invalidField(field);
    }
    const backgroundNumbers = backgroundLoadNumbers(
      backgroundLoadValuesFromDraft(merged),
    );
    if (!backgroundNumbers) return { kind: "blocked" };
    const backgroundPatch = backgroundLoadDraftPatch(
      backgroundLoadValues(backgroundNumbers),
    );
    const baseline = {
      ...draftState.baseline,
      ...backgroundPatch,
      ...intervals,
      concurrency,
      matchingPairThreshold,
      musicBrainzMode,
      musicBrainzURL,
      musicBrainzDelay,
      musicBrainzMetadataInterval: merged.musicBrainzMetadataInterval,
      publicationTemplate,
      workDirectory,
    };
    const value = {
      ...draftState.value,
      ...backgroundPatch,
      ...intervals,
      concurrency,
      matchingPairThreshold,
      musicBrainzMode,
      musicBrainzMetadataInterval: merged.musicBrainzMetadataInterval,
      ...(selfHostedDraft && { musicBrainzURL, musicBrainzDelay }),
      publicationTemplate,
      workDirectory,
    };
    commitSettings({
      ...settings,
      backgroundLoad: backgroundNumbers,
      searchIntervals: {
        musicbrainz: intervals.musicBrainzSearchInterval,
        local: intervals.localSearchInterval,
      },
      concurrency,
      matchingPairThreshold,
      musicBrainzMode,
      musicBrainzURL,
      musicBrainzDelay,
      musicBrainzMetadataInterval: merged.musicBrainzMetadataInterval,
      publicationTemplate,
      workDirectory,
      ...(providerDirty && {
        musicBrainzVerified: true,
        musicBrainzVerifiedFingerprint:
          musicBrainzConfigurationFingerprint(configuration),
      }),
      runtimeSaved: true,
    });
    setDraftState({ value, baseline });
    // Navigation can unmount this screen before the draft effect runs.
    setDraftStorageWarning(
      !writeSettingsDraft(
        getSettingsDraftStorage(),
        settingsDraftIsDirty(value, baseline) ? { value, baseline } : null,
      ),
    );
    setFieldErrors({});
    setNotice("saved");
    return { kind: "saved" };
  };
  const commitSearchInterval = (
    field: SearchIntervalField,
    approval?: ValueReplacement,
  ): SettingsActionResult => {
    const conflict = confirmValueConflict(field, approval);
    if (conflict) return conflict;
    const hours = searchIntervalHours(draftState.value[field]);
    if (hours === undefined) return invalidField(field);
    const value = String(hours);
    update({
      searchIntervals: {
        musicbrainz: currentDraftValues.musicBrainzSearchInterval,
        local: currentDraftValues.localSearchInterval,
        [searchIntervalCodes[field]]: value,
      },
    });
    setDraftState((current) => ({
      baseline: { ...current.baseline, [field]: value },
      value: { ...current.value, [field]: value },
    }));
    setNotice("saved");
  };
  const commitConcurrency = (approval?: ValueReplacement) => {
    if (!validConcurrency(draftState.value.concurrency)) {
      setFieldErrors((current) => ({
        ...current,
        concurrency: true,
      }));
      return invalidField("concurrency");
    }
    const merged = mergeSettingsDraft(draftState, currentDraftValues, [
      "concurrency",
    ]);
    const concurrency = merged.concurrency;
    const conflict = confirmValueConflict("concurrency", approval);
    if (conflict) return conflict;
    commitSettings({ ...settings, concurrency, runtimeSaved: true });
    setDraftState((current) => ({
      baseline: { ...current.baseline, concurrency },
      value: { ...current.value, concurrency },
    }));
    setFieldErrors((current) => ({ ...current, concurrency: undefined }));
    setNotice("saved");
  };
  const commitBackgroundLoad = (approval?: ValueReplacement) => {
    const merged = mergeSettingsDraft(
      draftState,
      currentDraftValues,
      backgroundLoadTextFields as SettingsDraftField[],
    );
    const values = backgroundLoadValuesFromDraft(merged);
    const invalid = backgroundLoadInvalidFields(values);
    const fieldIDs = [
      ...backgroundLoadQueueIDs.map(
        (queue) => backgroundLoadQueueFieldIDs[queue],
      ),
      "subprocess_limit" as const,
      "musicbrainz_self_hosted_concurrency" as const,
    ];
    const invalidDraftFields = fieldIDs
      .filter((field) => invalid[field])
      .map((field) => backgroundLoadDraftField(field));
    if (invalidDraftFields.length) {
      setFieldErrors((current) => {
        const next = { ...current };
        for (const field of invalidDraftFields) next[field] = true;
        return next;
      });
      return invalidField(invalidDraftFields[0] as SettingsFocusField);
    }
    const numbers = backgroundLoadNumbers(values);
    if (!numbers) return;
    const conflict = confirmValueConflict("backgroundLoad", approval);
    if (conflict) return conflict;
    const patch = backgroundLoadDraftPatch(backgroundLoadValues(numbers));
    commitSettings({
      ...settings,
      backgroundLoad: numbers,
      runtimeSaved: true,
    });
    setDraftState((current) => ({
      baseline: { ...current.baseline, ...patch },
      value: { ...current.value, ...patch },
    }));
    setFieldErrors((current) => {
      const next = { ...current };
      for (const field of backgroundLoadTextFields) delete next[field];
      return next;
    });
    setNotice("backgroundLoadSaved");
  };
  const commitMatchingThreshold = (approval?: ValueReplacement) => {
    if (
      matchingThresholdNumber(draftState.value.matchingPairThreshold) ===
      undefined
    ) {
      setFieldErrors((current) => ({
        ...current,
        matchingPairThreshold: true,
      }));
      return invalidField("matchingThreshold");
    }
    const merged = mergeSettingsDraft(draftState, currentDraftValues, [
      "matchingPairThreshold",
    ]);
    const matchingPairThreshold = merged.matchingPairThreshold;
    const conflict = confirmValueConflict("matchingThreshold", approval);
    if (conflict) return conflict;
    commitSettings({
      ...settings,
      matchingPairThreshold,
      runtimeSaved: true,
    });
    setDraftState((current) => ({
      baseline: { ...current.baseline, matchingPairThreshold },
      value: { ...current.value, matchingPairThreshold },
    }));
    setFieldErrors((current) => ({
      ...current,
      matchingPairThreshold: undefined,
    }));
    setNotice("saved");
  };
  const confirmFolderConflict = (
    field: FolderDraftField,
    approval?: FolderReplacement,
  ): ReviewRequired | StaleConflict | undefined => {
    const saved = currentDraftValues[field];
    const draft = draftState.value[field];
    if (approval) {
      if (
        approval.field === field &&
        groupHasConflict(field) &&
        approval.saved === saved &&
        approval.draft === draft
      )
        return;
      setNotice("staleSettings");
      return { kind: "staleConflict", group: field };
    }
    if (!draftConflicts.includes(field)) return;
    const replacement = { field, saved, draft };
    return requireReview({ kind: "folder", replacement }, (receipt) => ({
      kind: "conflict",
      receipt,
      values: { saved, draft },
    }));
  };
  const validateTemplate = (template: string) => {
    if (validDemoPublicationTemplate(template)) return;
    setNotice("invalidTemplate");
    return "invalidTemplate" as const;
  };
  const commitTemplate = (approval?: FolderReplacement) => {
    const merged = mergeSettingsDraft(draftState, currentDraftValues, [
      "publicationTemplate",
    ]);
    const publicationTemplate = merged.publicationTemplate;
    if (validateTemplate(publicationTemplate)) return;
    const conflict = confirmFolderConflict("publicationTemplate", approval);
    if (conflict) return conflict;
    commitSettings({ ...settings, publicationTemplate });
    setDraftState((current) => ({
      baseline: { ...current.baseline, publicationTemplate },
      value: { ...current.value, publicationTemplate },
    }));
    setNotice("saved");
  };
  const validateWorkDirectory = (workDirectory: string) => {
    if (workDirectory === settings.workDirectory) return;
    if (workDirectoryBusy) {
      setNotice("busy");
      return "busy" as const;
    }
    if (workDirectory && !isAbsoluteDemoServerPath(workDirectory)) {
      setNotice("invalidPath");
      return "invalidPath" as const;
    }
    if (
      workDirectory &&
      overlapsAnyDemoPath(workDirectory, [
        settings.toolsPath,
        currentOutput,
        ...sourceRoots,
      ])
    ) {
      setNotice("pathOverlap");
      return "pathOverlap" as const;
    }
  };
  const commitWorkDirectory = (approval?: FolderReplacement) => {
    const merged = mergeSettingsDraft(draftState, currentDraftValues, [
      "workDirectory",
    ]);
    const workDirectory = merged.workDirectory.trim();
    if (validateWorkDirectory(workDirectory)) return;
    const conflict = confirmFolderConflict("workDirectory", approval);
    if (conflict) return conflict;
    commitSettings({ ...settings, workDirectory });
    setDraftState((current) => ({
      baseline: { ...current.baseline, workDirectory },
      value: { ...current.value, workDirectory },
    }));
    setNotice("saved");
  };
  const saveProviders = (
    musicBrainzMode: SettingsTextDraft["musicBrainzMode"],
    musicBrainzURL: string,
    musicBrainzDelay: string,
  ) => {
    if (providerCheckLock.current) return;
    const selfHosted = musicBrainzMode === "self-hosted";
    const savedMusicBrainzURL = selfHosted
      ? musicBrainzURL
      : (settings.musicBrainzURL ?? "");
    const savedMusicBrainzDelay = selfHosted
      ? musicBrainzDelay
      : (settings.musicBrainzDelay ?? "");
    const configuration = {
      mode: musicBrainzMode,
      url: savedMusicBrainzURL,
      throttle: settings.musicBrainzThrottle,
      delay: savedMusicBrainzDelay,
    };
    if (!isValidMusicBrainzConfiguration(configuration)) {
      const field = musicBrainzMode ? "musicBrainzURL" : "musicBrainzMode";
      setFieldErrors((current) => ({
        ...current,
        [field]: true,
      }));
      return invalidField(field);
    }
    const fingerprint = musicBrainzConfigurationFingerprint(configuration);
    const preserveProof =
      settings.musicBrainzVerified === true &&
      settings.musicBrainzVerifiedFingerprint === fingerprint;
    const providerDraft = {
      ...draftState.value,
      musicBrainzMode,
      ...(selfHosted && {
        musicBrainzURL: savedMusicBrainzURL,
        musicBrainzDelay: savedMusicBrainzDelay,
      }),
    };
    setProviderCheckFailed(false);
    commitSettings({
      ...settings,
      musicBrainzMode,
      musicBrainzURL: savedMusicBrainzURL,
      musicBrainzDelay: savedMusicBrainzDelay,
      musicBrainzMetadataInterval: draftState.value.musicBrainzMetadataInterval,
      musicBrainzVerified: checkMusicBrainz ? preserveProof : true,
      musicBrainzVerifiedFingerprint: fingerprint,
    });
    setDraftState((current) => ({
      baseline: {
        ...current.baseline,
        musicBrainzMode,
        musicBrainzMetadataInterval: current.value.musicBrainzMetadataInterval,
        ...(selfHosted && {
          musicBrainzURL: savedMusicBrainzURL,
          musicBrainzDelay: savedMusicBrainzDelay,
        }),
      },
      value: selfHosted
        ? {
            ...current.value,
            musicBrainzMode,
            musicBrainzURL,
            musicBrainzDelay,
          }
        : { ...current.value, musicBrainzMode },
    }));
    setNotice(checkMusicBrainz ? "" : "providerSaved");
    if (checkMusicBrainz) {
      providerCheckLock.current = true;
      setPendingMusicBrainzCheck({
        check: checkMusicBrainz,
        configuration,
        fingerprint,
        draftSignature: conflictGroupSignature("musicBrainz", providerDraft),
        saving:
          settings.musicBrainzMode !== musicBrainzMode ||
          (selfHosted &&
            (settings.musicBrainzURL !== savedMusicBrainzURL ||
              settings.musicBrainzDelay !== savedMusicBrainzDelay)),
      });
    }
  };
  const commitProviders = (approval?: ValueReplacement) => {
    const merged = mergeSettingsDraft(draftState, currentDraftValues, [
      "musicBrainzMode",
      "musicBrainzURL",
      "musicBrainzDelay",
      "musicBrainzMetadataInterval",
    ]);
    const { musicBrainzMode } = merged;
    const selfHosted = musicBrainzMode === "self-hosted";
    const musicBrainzURL = selfHosted ? merged.musicBrainzURL : "";
    const musicBrainzDelay = selfHosted ? merged.musicBrainzDelay : "";
    const errors: Partial<Record<keyof SettingsTextDraft, true>> = {};
    const interval = Number(merged.musicBrainzMetadataInterval);
    if (
      !/^\d+$/.test(merged.musicBrainzMetadataInterval) ||
      interval < 24 ||
      interval > 2562047
    )
      errors.musicBrainzMetadataInterval = true;
    if (!musicBrainzMode) errors.musicBrainzMode = true;
    if (
      musicBrainzMode === "self-hosted" &&
      !isValidMusicBrainzConfiguration({
        mode: musicBrainzMode,
        url: musicBrainzURL,
        throttle: settings.musicBrainzThrottle,
        delay: musicBrainzDelay,
      })
    )
      errors.musicBrainzURL = true;
    if (
      musicBrainzMode === "self-hosted" &&
      !validProviderDelay(musicBrainzDelay)
    )
      errors.musicBrainzDelay = true;
    setFieldErrors((current) => ({
      ...current,
      musicBrainzMode: errors.musicBrainzMode,
      musicBrainzURL: errors.musicBrainzURL,
      musicBrainzDelay: errors.musicBrainzDelay,
      musicBrainzMetadataInterval: errors.musicBrainzMetadataInterval,
    }));
    if (Object.keys(errors).length) {
      return invalidField(
        errors.musicBrainzMode
          ? "musicBrainzMode"
          : errors.musicBrainzURL
            ? "musicBrainzURL"
            : errors.musicBrainzDelay
              ? "musicBrainzDelay"
              : "musicBrainzMetadataInterval",
      );
    }
    if (
      approval ||
      selfHosted ||
      draftConflicts.includes("musicBrainzMode") ||
      draftConflicts.includes("musicBrainzMetadataInterval")
    ) {
      const conflict = confirmValueConflict("musicBrainz", approval, {
        details: {
          saved: conflictGroupValue("musicBrainz", currentDraftValues),
          draft: conflictGroupValue("musicBrainz", merged),
        },
      });
      if (conflict) return conflict;
    }
    setAuthConfigured(authEnabled);
    setAuthUsername("");
    setAuthPassword("");
    return saveProviders(musicBrainzMode, musicBrainzURL, musicBrainzDelay);
  };
  const selectMusicBrainzMode = (
    musicBrainzMode: SettingsTextDraft["musicBrainzMode"],
  ) => {
    const musicBrainzURL = settings.musicBrainzURL ?? "";
    const musicBrainzDelay = settings.musicBrainzDelay ?? "";
    const configuration = {
      mode: musicBrainzMode,
      url: musicBrainzURL,
      throttle: settings.musicBrainzThrottle,
      delay: musicBrainzDelay,
    };
    const providerGroupConflicts = groupHasConflict("musicBrainz");
    const delayValid =
      musicBrainzDelay.trim() === "" ||
      /^\d+(?:\.\d+)?$/.test(musicBrainzDelay.trim());
    if (
      isValidMusicBrainzConfiguration(configuration) &&
      delayValid &&
      !providerGroupConflicts
    ) {
      if (musicBrainzMode !== (settings.musicBrainzMode ?? "")) {
        commitSettings({
          ...settings,
          musicBrainzMode,
          musicBrainzVerified: true,
          musicBrainzVerifiedFingerprint:
            musicBrainzConfigurationFingerprint(configuration),
        });
      }
      setDraftState((current) => ({
        baseline: { ...current.baseline, musicBrainzMode },
        value: { ...current.value, musicBrainzMode },
      }));
      return;
    }
    updateDraft({ musicBrainzMode });
  };
  const update = (values: Partial<DemoSettings>) => {
    if (values.hasAcoustIDApplicationKey === undefined) {
      commitSettings({ ...settings, ...values });
      return;
    }
    // The ordinary update path does not run the mocked AcoustID check.
    commitSettings({ ...settings, ...values }, false);
  };
  const currentOutput = settings.currentOutput ?? "/srv/music";
  const platformMismatch = settings.platformMismatch ?? false;
  const installations = settings.installations ?? initialDemoInstallations;
  const unmanagedToolFiles =
    settings.unmanagedToolFiles ?? initialDemoUnmanagedToolFiles;
  const selectedRelease = settings.selectedRelease ?? {};
  const catalog = settings.toolCatalog ?? availableToolReleases;
  const blocked = ["running", "claimed"].includes(settings.outputDemoExecution);
  const candidate = draftState.value.outputDirectory;
  const outputDirty = candidate !== draftState.baseline.outputDirectory;
  const managedCount = managedDemoFileCount(installations);
  const musicBrainzFingerprint = musicBrainzConfigurationFingerprint({
    mode: draftState.value.musicBrainzMode,
    url: draftState.value.musicBrainzURL,
    throttle: settings.musicBrainzThrottle,
    delay: draftState.value.musicBrainzDelay,
  });
  const musicBrainzIsVerified =
    settings.musicBrainzVerified &&
    settings.musicBrainzVerifiedFingerprint === musicBrainzFingerprint;
  const managedPackages = managedToolKinds.map<SettingsPackage>((kind) => {
    const releases = catalog[kind] ?? [];
    return {
      kind,
      installations: installations
        .filter((item) => item.package === kind)
        .map((item): SettingsPackage["installations"][number] => ({
          id: item.id,
          release: { identity: item.release },
          active: item.status === "active",
          lifeState: "ready",
          occupied: item.occupied,
          activate:
            item.status === "installed"
              ? {
                  disabled: platformMismatch || item.occupied,
                  onPress: () =>
                    update({
                      installations: activateDemoInstallation(
                        installations,
                        item.id,
                      ),
                    }),
                }
              : undefined,
          remove: canDeleteDemoInstallation(item)
            ? {
                disabled: platformMismatch,
                onPress: () => {
                  if (!canDeleteDemoInstallation(item)) return;
                  update({
                    installations: installations.filter(
                      (candidate) => candidate.id !== item.id,
                    ),
                  });
                },
              }
            : undefined,
        })),
      catalog:
        releases.length > 0
          ? {
              state: "loaded",
              releases: releases.map((identity) => ({ identity })),
            }
          : { state: "empty" },
      selectedRelease: selectedRelease[kind],
      onReleaseChange: (identity) =>
        update({
          selectedRelease: {
            ...selectedRelease,
            [kind]: identity || undefined,
          },
        }),
      downloadAndVerify: {
        disabled:
          platformMismatch ||
          !selectedRelease[kind] ||
          (toolActivity?.busyKinds?.has(kind) ?? false),
        onPress: () => {
          const release = selectedRelease[kind];
          if (
            platformMismatch ||
            !release ||
            toolActivity?.busyKinds?.has(kind)
          )
            return;
          const preflight = installPreflightDemo(
            settings.toolsPath,
            kind,
            release,
            installations,
            unmanagedToolFiles,
          );
          if (preflight.conflicts.length === 0) {
            toolActivity?.start?.(preflight, "settings");
            setNotice("");
            return;
          }
          return requireReview({ kind: "install", preflight }, (receipt) => ({
            kind: "install",
            receipt,
            preflight: {
              release: preflight.release,
              targets: [...preflight.targets],
              conflicts: [...preflight.conflicts],
            },
          }));
        },
      },
    };
  });
  const saveAcoustIDApplicationKey = (key: string) => {
    if (!key) return false;
    // The prototype has no network: saving the write-only draft stands in for
    // a successful AcoustID API check.
    commitSettings({ ...settings, hasAcoustIDApplicationKey: true }, true);
    return true;
  };
  const deleteAcoustIDApplicationKey = () => {
    commitSettings({ ...settings, hasAcoustIDApplicationKey: false }, false);
    return true;
  };
  const discardDraft = () => {
    setDraftStorageWarning(
      !writeSettingsDraft(getSettingsDraftStorage(), null),
    );
    const baseline = settingsTextBaseline(settings);
    setDraftState({ value: baseline, baseline });
  };

  const openOutputReset = (approval?: FolderReplacement) => {
    const conflict = confirmFolderConflict("outputDirectory", approval);
    if (conflict) return conflict;
    return requireReview(
      { kind: "outputReset", path: candidate, expected: currentOutput },
      (receipt) => ({ kind: "outputReset", receipt }),
    );
  };
  const confirmOutputReset = ({
    path,
    expected,
  }: Extract<
    SettingsApproval,
    { kind: "outputReset" }
  >): SettingsActionResult => {
    if (blocked) {
      return { kind: "outputBlocked", reason: "running" };
    }
    if (candidate !== path || expected !== currentOutput) {
      return { kind: "outputBlocked", reason: "staleOutput" };
    }
    if (
      overlapsAnyDemoPath(path, [
        settings.workDirectory,
        settings.toolsPath,
        ...sourceRoots,
      ])
    ) {
      return { kind: "outputBlocked", reason: "pathOverlap" };
    }
    update({ currentOutput: path });
    setDraftState((current) => ({
      baseline: { ...current.baseline, outputDirectory: path },
      value: { ...current.value, outputDirectory: path },
    }));
    onOutputReset?.(path);
    setNotice("");
  };
  const startInstall = (
    installPlan: ReturnType<typeof installPreflightDemo>,
  ): SettingsActionResult => {
    if (platformMismatch) return { kind: "pending" };
    const { kind } = installPlan;
    const release = selectedRelease[kind];
    if (!release) {
      setNotice("staleInstall");
      return;
    }
    const fresh = installPreflightDemo(
      settings.toolsPath,
      kind,
      release,
      installations,
      unmanagedToolFiles,
    );
    if (fresh.token !== installPlan.token) {
      setNotice("staleInstall");
      return;
    }
    if (toolActivity?.busyKinds?.has(kind)) {
      return;
    }
    toolActivity?.start?.(fresh, "settings");
    setNotice("");
  };
  const startMove = (candidatePath: string) => {
    if (!toolMoves || toolMoves.active) return;
    setMoveError(undefined);
    if (!isAbsoluteDemoServerPath(candidatePath.trim())) {
      setMoveError("invalidPath");
      return;
    }
    if (
      overlapsAnyDemoPath(candidatePath, [
        settings.workDirectory,
        currentOutput,
        settings.toolsPath,
        ...sourceRoots,
      ])
    ) {
      setMoveError("pathOverlap");
      return;
    }
    const preflight = {
      ...movePreflightDemo(candidatePath, managedCount),
      sourceDirectory: settings.toolsPath,
      removeOld,
    };
    return requireReview({ kind: "move", preflight }, (receipt) => ({
      kind: "move",
      receipt,
      preflight: {
        sourceDirectory: preflight.sourceDirectory,
        destinationDirectory: preflight.path,
        managedCount: preflight.managedCount,
        removeOld: preflight.removeOld,
        conflicts: [...preflight.conflicts],
      },
    }));
  };
  const requestMove = (approval?: ValueReplacement) => {
    const candidatePath = moveCandidate;
    const conflict = confirmValueConflict("toolsDirectory", approval, {
      details: {
        saved: conflictGroupValue("toolsDirectory", currentDraftValues),
        draft: displaySettingValue(candidatePath.trim()),
      },
    });
    if (conflict) return conflict;
    return startMove(candidatePath);
  };
  const confirmMove = (movePlan: MovePlan): SettingsActionResult => {
    if (!toolMoves || toolMoves.active) return { kind: "pending" };
    if (!isAbsoluteDemoServerPath(moveCandidate.trim())) {
      setNotice("invalidPath");
      return;
    }
    const freshPlan = movePreflightDemo(moveCandidate, managedCount);
    if (
      overlapsAnyDemoPath(freshPlan.path, [
        settings.workDirectory,
        currentOutput,
        settings.toolsPath,
        ...sourceRoots,
      ])
    ) {
      setNotice("pathOverlap");
      return;
    }
    if (
      platformMismatch ||
      settings.toolsPath !== movePlan.sourceDirectory ||
      removeOld !== movePlan.removeOld ||
      freshPlan.token !== movePlan.token
    ) {
      setNotice(platformMismatch ? "conflicts" : "staleMove");
      return;
    }
    toolMoves.start(movePlan);
    setNotice("");
  };
  const confirmReview = (receipt: object): SettingsActionResult => {
    const approval = approvals.get(receipt);
    if (!approval) return;
    approvals.delete(receipt);
    let result: SettingsActionResult;
    switch (approval.kind) {
      case "folder":
        switch (approval.replacement.field) {
          case "publicationTemplate":
            result = commitTemplate(approval.replacement);
            break;
          case "workDirectory":
            result = commitWorkDirectory(approval.replacement);
            break;
          case "outputDirectory":
            result = openOutputReset(approval.replacement);
            break;
        }
        break;
      case "value":
        switch (approval.replacement.group) {
          case "concurrency":
            result = commitConcurrency(approval.replacement);
            break;
          case "matchingThreshold":
            result = commitMatchingThreshold(approval.replacement);
            break;
          case "musicBrainzSearchInterval":
          case "localSearchInterval":
            result = commitSearchInterval(
              approval.replacement.group,
              approval.replacement,
            );
            break;
          case "musicBrainz":
            result = commitProviders(approval.replacement);
            break;
          case "backgroundLoad":
            result = commitBackgroundLoad(approval.replacement);
            break;
          case "toolsDirectory":
            result = requestMove(approval.replacement);
            break;
        }
        break;
      case "outputReset":
        result = confirmOutputReset(approval);
        break;
      case "install":
        result = startInstall(approval.preflight);
        break;
      case "move":
        result = confirmMove(approval.preflight);
        break;
    }
    if (result?.kind === "pending" || result?.kind === "outputBlocked")
      approvals.set(receipt, approval);
    return result;
  };

  const conflictFacts: SettingsDraftConflict[] = conflictGroupsPresent.map(
    (group) => ({
      group,
      savedRevision: conflictGroupSignature(group, currentDraftValues),
      savedValue: conflictGroupValue(group, currentDraftValues),
      inactiveProviderDraft:
        group === "musicBrainz" &&
        !selfHostedDraft &&
        (draftConflicts.includes("musicBrainzURL") ||
          draftConflicts.includes("musicBrainzDelay")),
      takeSaved: () => takeSavedGroup(group),
    }),
  );

  const githubToken = useGitHubTokenDemo({
    locale,
    hasGitHubToken: settings.hasGitHubToken ?? false,
    onGitHubTokenChange: (hasGitHubToken) => update({ hasGitHubToken }),
  });
  const genreItems = settings.genresLoaded ? genreCatalog : [];
  const genreCount = genreItems.length;
  const backgroundValues = backgroundLoadValuesFromDraft(draftState.value);
  const backgroundInvalid = backgroundLoadInvalidFields(backgroundValues);
  const backgroundDirty = backgroundLoadTextFields.some((field) =>
    fieldDirty(field),
  );
  const tabs: SettingsScreenTabsViewProps = {
    general: {
      locale,
      format: {
        value:
          settings.publicationFormat === "original"
            ? "source"
            : settings.publicationFormat || "mka",
        choices: ["source", "mka", "m4a"],
        onChange: (publicationFormat) =>
          update({
            publicationFormat:
              publicationFormat === "source" ? "original" : publicationFormat,
          }),
      },
      concurrency: {
        value: draftState.value.concurrency,
        invalid: Boolean(fieldErrors.concurrency),
        dirty: draftState.value.concurrency !== draftState.baseline.concurrency,
        saveDisabled: false,
        onChange: (concurrency) => updateDraft({ concurrency }),
        onSave: () => commitConcurrency(),
      },
      matchingThreshold: {
        value: draftState.value.matchingPairThreshold,
        invalid: Boolean(fieldErrors.matchingPairThreshold),
        dirty: fieldDirty("matchingPairThreshold"),
        saveDisabled: false,
        onChange: (matchingPairThreshold) =>
          updateDraft({ matchingPairThreshold }),
        onSave: () => commitMatchingThreshold(),
      },
      logLevel: {
        value: settings.logLevel ?? "info",
        onChange: (logLevel) =>
          update({
            logLevel: logLevel as NonNullable<DemoSettings["logLevel"]>,
          }),
      },
      cleanup: {
        enabled: settings.sourceCleanupEnabled ?? false,
        dirty: false,
        onChange: (sourceCleanupEnabled) => update({ sourceCleanupEnabled }),
      },
      albumCompletion: {
        enabled: settings.publicationAutoCompleteAlbums ?? false,
        dirty: false,
        onChange: (publicationAutoCompleteAlbums) =>
          update({ publicationAutoCompleteAlbums }),
      },
    },
    backgroundLoad: {
      locale,
      values: backgroundValues,
      invalid: backgroundInvalid,
      dirty: backgroundDirty,
      saveDisabled: false,
      onChange: (field: BackgroundLoadFieldID, value: string) =>
        updateDraft({ [backgroundLoadDraftField(field)]: value }),
      onSave: () => commitBackgroundLoad(),
    },
    folders: {
      locale,
      browse: browseDirectory ?? inactiveDirectoryBrowse,
      resolveInitialPath: resolveDirectoryPath,
      busy: false,
      output: {
        value: candidate,
        dirty: outputDirty,
        matchesSaved: candidate === currentOutput,
        onChange: (outputDirectory) => updateDraft({ outputDirectory }),
        onReset: () => openOutputReset(),
      },
      template: {
        value: draftState.value.publicationTemplate,
        dirty:
          draftState.value.publicationTemplate !==
          draftState.baseline.publicationTemplate,
        onChange: (publicationTemplate) => updateDraft({ publicationTemplate }),
        onSave: () => commitTemplate(),
      },
      work: {
        value: draftState.value.workDirectory,
        dirty:
          draftState.value.workDirectory !== draftState.baseline.workDirectory,
        onChange: (workDirectory) => updateDraft({ workDirectory }),
        onSave: () => commitWorkDirectory(),
        locked: workDirectoryBusy,
      },
    },
    tools: {
      root: {
        locale,
        savedDirectory: settings.toolsPath,
        operationsHref: toolMoves?.visible ? "#/operations" : undefined,
      },
      token: githubToken,
      catalog: {
        locale,
        refresh: {
          checkedAt: toolCatalog.checkedAt,
          busy: toolCatalog.busy,
          onRefresh: toolCatalog.refresh,
        },
      },
      packages: {
        locale,
        packages: managedPackages,
      },
      move: {
        locale,
        destination: {
          value: moveCandidate,
          onChange: (value) => {
            updateDraft({ toolsPathCandidate: value });
            setMoveError(undefined);
            setNotice("");
          },
          browse: browseDirectory ?? inactiveDirectoryBrowse,
          resolveInitialPath: resolveDirectoryPath,
        },
        removeOld: {
          checked: removeOld,
          onChange: (value) => {
            setRemoveOld(value);
          },
        },
        failureCode: moveError,
        preflight: {
          disabled: platformMismatch || !toolMoves || toolMoves.active,
          onPress: () => requestMove(),
        },
      },
    },
    providers: {
      locale,
      snapshot: {
        busy: pendingMusicBrainzCheck?.saving ?? false,
        acoustID: {
          hasKey: settings.hasAcoustIDApplicationKey ?? false,
        },
        musicBrainz: {
          mode: draftState.value.musicBrainzMode,
          baseURL: draftState.value.musicBrainzURL,
          throttle: settings.musicBrainzThrottle ?? false,
          throttleDisabled: settings.musicBrainzMode !== "self-hosted",
          delaySeconds: draftState.value.musicBrainzDelay,
          metadataInterval: draftState.value.musicBrainzMetadataInterval,
          verifiedAt: null,
          checked: musicBrainzIsVerified,
          dirty: providerDirty,
          basicAuth: {
            configured: authConfigured,
            enabled: authEnabled,
            username: authUsername,
            password: authPassword,
            disabled: pendingMusicBrainzCheck?.saving,
            onEnabledChange: (enabled) => {
              setAuthEnabled(enabled);
              setAuthUsername("");
              setAuthPassword("");
            },
            onUsernameChange: setAuthUsername,
            onPasswordChange: setAuthPassword,
          },
          checkDisabled:
            authEnabled &&
            (!authConfigured || !!authUsername || !!authPassword) &&
            (!authUsername.trim() || !authPassword),
        },
        searchIntervals: {
          rows: searchIntervalFields.map((field) => ({
            code: searchIntervalCodes[field],
            saved: currentDraftValues[field],
            value: draftState.value[field],
            onChange: (value: string) =>
              setDraftState((draft) =>
                editSearchInterval(
                  draft,
                  field,
                  value,
                  currentDraftValues[field],
                ),
              ),
            onSave: () => {
              const result = commitSearchInterval(field);
              if (result?.kind === "review")
                publishReview.current?.({
                  type: "review",
                  review: result.review,
                });
            },
          })),
        },
        order: providerOrder(settings, update, libraryPriorities),
        errors: {
          musicBrainzMode: Boolean(fieldErrors.musicBrainzMode),
          musicBrainzBaseURL: Boolean(fieldErrors.musicBrainzURL),
          musicBrainzDelaySeconds: Boolean(fieldErrors.musicBrainzDelay),
          musicBrainzMetadataInterval: Boolean(
            fieldErrors.musicBrainzMetadataInterval,
          ),
        },
      },
      actions: {
        onSaveAcoustIDApplicationKey: saveAcoustIDApplicationKey,
        onDeleteAcoustIDApplicationKey: deleteAcoustIDApplicationKey,
        onMusicBrainzModeChange: (mode) => {
          setAuthConfigured(false);
          setAuthEnabled(false);
          setAuthUsername("");
          setAuthPassword("");
          selectMusicBrainzMode(mode);
        },
        onMusicBrainzBaseURLChange: (musicBrainzURL) => {
          setAuthConfigured(false);
          setAuthEnabled(false);
          setAuthUsername("");
          setAuthPassword("");
          updateDraft({ musicBrainzURL });
        },
        onMusicBrainzThrottleChange: (musicBrainzThrottle) =>
          update({ musicBrainzThrottle }),
        onMusicBrainzDelaySecondsChange: (musicBrainzDelay) =>
          updateDraft({ musicBrainzDelay }),
        onMusicBrainzMetadataIntervalChange: (musicBrainzMetadataInterval) =>
          updateDraft({ musicBrainzMetadataInterval }),
        onSaveAndCheckMusicBrainz: () => commitProviders(),
      },
    },
    genres: {
      locale,
      items: genreItems,
      status: {
        count: genreCount,
        available: genreCount > 0,
        updatedAt: lastGenreRefresh,
        attemptedAt: lastGenreRefresh,
      },
      refreshState: "idle",
      onRefresh: () => {
        setLastGenreRefresh(new Date().toISOString());
        update({ genresLoaded: true });
      },
    },
  };

  return {
    locale,
    status: {
      code: notice || undefined,
      storageUnavailable: draftStorageWarning,
    },
    providerCheckFailed,
    draftConflicts: conflictFacts,
    ready: { tabs },
    draftNavigation: {
      dirty: draftDirty,
      hasConflicts: draftConflicts.length > 0,
      storageUnavailable: draftStorageWarning,
      discard: discardDraft,
      save: () => {
        if (draftConflicts.length) return { kind: "blocked" };
        if (!outputDirty) return commitDraft();
        const result = openOutputReset();
        return result?.kind === "review" ? result : { kind: "blocked" };
      },
    },
    confirmReview,
    reviewSource: {
      subscribe(listener) {
        publishReview.current = listener;
        return () => {
          publishReview.current = null;
        };
      },
      confirm(receipt) {
        confirmReview(receipt);
        publishReview.current?.({ type: "invalidate", kind: "conflict" });
      },
      abandon(receipt) {
        approvals.delete(receipt);
      },
    },
    toolReviewDisabled: platformMismatch,
  };
}
