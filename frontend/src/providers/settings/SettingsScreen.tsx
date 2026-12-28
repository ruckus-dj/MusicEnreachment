import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  activateToolInstallation,
  checkSettingsMusicbrainz,
  deleteAcoustidApplicationKey,
  deleteToolInstallation,
  getBackgroundLoadSettings,
  getCatalogSearchIntervals,
  getSettings,
  listInstallations,
  listOperations,
  preflightToolsRootMove,
  setAcoustidApplicationKey,
  startToolsRootMove,
  updateBackgroundLoadSettings,
  updateCatalogSearchInterval,
  updateLogLevel,
  updateLrclibSetting,
  updateMusicbrainzSettings,
  updateSettings,
} from "../../api/generated/client";
import type {
  BackgroundLoadSettings,
  CatalogBody,
  InstallationActionInputBodyPackageKind,
  InstallationResponse,
  InstallationsBody,
  InstallPreflightBody,
  MovePreflightBody,
  OperationResponse,
  SetupStateBody,
  UpdateLogLevelBodyLevel,
  UpdateMusicBrainzBodyMode,
  UpdateMusicBrainzExpectedBody,
  UpdateSettingsBodyPublicationFormat,
  UpdateSettingsExpectedBody,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import {
  type BackgroundLoadFieldID,
  type BackgroundLoadNumbers,
  type BackgroundLoadQueueID,
  type BackgroundLoadValues,
  backgroundLoadFieldIDs,
  backgroundLoadInvalidFields,
  backgroundLoadMaxWorkers,
  backgroundLoadNumbers,
  backgroundLoadQueueFieldIDs,
  backgroundLoadQueueIDs,
  backgroundLoadValues,
  backgroundLoadValuesEqual,
  emptyBackgroundLoadValues,
  withBackgroundLoadField,
} from "../../ui/features/settings/backgroundLoadSettings";
import type { SettingsGeneralFailureModel } from "../../ui/features/settings/SettingsGeneralSection";
import type {
  ManagedPackageCatalog,
  ManagedPackageLifeState,
} from "../../ui/features/settings/SettingsManagedPackageCards";
import { searchIntervalHours } from "../../ui/features/settings/SettingsProvidersSection";
import type {
  SettingsScreenTabsViewProps,
  SettingsScreenViewProps,
} from "../../ui/features/settings/SettingsScreenView";
import type { SettingsTokenSource } from "../../ui/features/settings/SettingsTokenOutlet";
import type { SettingsFocusField } from "../../ui/features/settings/settingsFocus";
import type {
  SettingsDraftConflict,
  SettingsGuardedSaveEvent,
  SettingsGuardedSaveOutcome,
  SettingsReview,
  SettingsReviewEvent,
} from "../../ui/features/settings/settingsInteractions";
import {
  SettingsMessageError,
  type SettingsMessageKey,
  type SettingsMessageValues,
  settingsHttpError,
  settingsMessage,
} from "../../ui/features/settings/settingsMessages";
import { browseServerDirectory } from "../components/DirectoryPicker";
import { normalizeMusicBrainzBaseURL } from "../musicBrainzWebsite";
import { useGitHubTokenFormModel } from "../tools/GitHubTokenForm";
import {
  loadManagedToolCatalogs,
  preflightManagedToolInstall,
  startManagedToolInstall,
} from "../tools/toolWorkflow";
import { useGenreCatalogModel } from "./GenreCatalogPanel";
import {
  getSettingsDraftStorage,
  readSettingsDraft,
  type SettingsDraftField,
  type SettingsDraftSnapshot,
  type SettingsDraftValue,
  settingsDraftIsDirty,
  writeSettingsDraft,
} from "./settingsDraft";
import { useCatalogPriorities } from "./useCatalogPriorities";
import { useSettingsToolOperations } from "./useSettingsToolOperations";

const catalogCheckedKey = "melotrove.catalog-checked-at";
const cooldownMs = 24 * 60 * 60 * 1000;
const backgroundFocusFields = {
  "queue:source-scan": "backgroundQueueSourceScan",
  "queue:matching-local": "backgroundQueueMatchingLocal",
  "queue:publication-preparation": "backgroundQueuePublicationPreparation",
  subprocess_limit: "backgroundSubprocessLimit",
  musicbrainz_self_hosted_concurrency: "backgroundSelfHostedConcurrency",
} as const satisfies Record<BackgroundLoadFieldID, SettingsFocusField>;
let generalSettingsQueue: Promise<void> = Promise.resolve();
type Kind = InstallationActionInputBodyPackageKind;
type SettingsPackage =
  SettingsScreenTabsViewProps["tools"]["packages"]["packages"][number];
type InstallPlan = {
  plan: InstallPreflightBody;
  sessionRevision: number;
  requestRevision: number;
};
type MovePlan = {
  attemptId?: number;
  directory: string;
  removeOld: boolean;
  sourceDirectory: string;
  inputRevision: number;
  sessionRevision: number;
  requestRevision: number;
  plan: MovePreflightBody;
};
type GeneralSettingKey = "publicationFormat" | "logLevel";
type ConflictGroup =
  | "concurrency"
  | "matchingThreshold"
  | "localSearchInterval"
  | "musicBrainzSearchInterval"
  | "publicationTemplate"
  | "musicBrainz"
  | "backgroundLoad"
  | "workDirectory"
  | "toolsDirectory"
  | "outputDirectory";
type ConflictConfirmation = {
  group: ConflictGroup;
  currentValue: unknown;
  onConfirm: () => void;
};
type ReviewApproval =
  | { kind: "install"; preflight: InstallPlan }
  | { kind: "move"; preflight: MovePlan }
  | { kind: "outputReset"; revision: number; value: string }
  | { kind: "conflict"; confirmation: ConflictConfirmation };
type GeneralFailurePhase = "write" | "confirm";
type GeneralSettingFailure = {
  revision: number;
  phase: GeneralFailurePhase;
  value: UpdateSettingsBodyPublicationFormat | UpdateLogLevelBodyLevel;
};
type MusicBrainzSavedSnapshot = {
  mode: UpdateMusicBrainzBodyMode;
  baseURL: string;
  delay: number;
  throttle: boolean;
  metadataInterval: number;
};
type SettingsNotice = {
  key: SettingsMessageKey;
  values?: SettingsMessageValues;
};
type SettingsFeedback = string | SettingsNotice;
const settingsNotice = (
  key: SettingsMessageKey,
  values?: SettingsMessageValues,
): SettingsNotice => ({ key, values });

function persistedTextDraft(
  value: unknown,
  baseline: unknown,
  revision: number,
): SettingsDraftValue | undefined {
  if (typeof value !== "string" || typeof baseline !== "string")
    return undefined;
  return { value, baseline, revision };
}

const backgroundLoadDraftFields: {
  queueWorkers: Record<BackgroundLoadQueueID, SettingsDraftField>;
  subprocessLimit: SettingsDraftField;
  selfHostedConcurrency: SettingsDraftField;
} = {
  queueWorkers: {
    "source-scan": "backgroundQueueSourceScan",
    "matching-local": "backgroundQueueMatchingLocal",
    "publication-preparation": "backgroundQueuePublicationPreparation",
  },
  subprocessLimit: "backgroundSubprocessLimit",
  selfHostedConcurrency: "backgroundSelfHostedConcurrency",
};

function backgroundLoadDraftEntries(
  value: BackgroundLoadValues,
  baseline: BackgroundLoadValues,
) {
  return [
    ...backgroundLoadQueueIDs.map(
      (queue) =>
        [
          backgroundLoadDraftFields.queueWorkers[queue],
          backgroundLoadQueueFieldIDs[queue],
          value.queueWorkers[queue],
          baseline.queueWorkers[queue],
        ] as const,
    ),
    [
      backgroundLoadDraftFields.subprocessLimit,
      "subprocess_limit",
      value.subprocessLimit,
      baseline.subprocessLimit,
    ] as const,
    [
      backgroundLoadDraftFields.selfHostedConcurrency,
      "musicbrainz_self_hosted_concurrency",
      value.musicBrainzSelfHostedConcurrency,
      baseline.musicBrainzSelfHostedConcurrency,
    ] as const,
  ];
}

function backgroundLoadDraftSnapshot(
  value: BackgroundLoadValues | undefined,
  baseline: BackgroundLoadValues | undefined,
  revision: number,
): SettingsDraftSnapshot {
  if (!value || !baseline) return {};
  return Object.fromEntries(
    backgroundLoadDraftEntries(value, baseline).map(
      ([field, , draftValue, draftBaseline]) => [
        field,
        { value: draftValue, baseline: draftBaseline, revision },
      ],
    ),
  ) as SettingsDraftSnapshot;
}

function restoredBackgroundLoadDraft(snapshot: SettingsDraftSnapshot | null):
  | {
      value: BackgroundLoadValues;
      baseline: BackgroundLoadValues;
      revision: number;
    }
  | undefined {
  if (!snapshot) return undefined;
  let value = emptyBackgroundLoadValues();
  let baseline = emptyBackgroundLoadValues();
  let revision: number | undefined;
  for (const queue of backgroundLoadQueueIDs) {
    const field = backgroundLoadDraftFields.queueWorkers[queue];
    const entry = snapshot[field];
    if (!entry) return undefined;
    if (revision === undefined) revision = entry.revision;
    const fieldID = backgroundLoadQueueFieldIDs[queue];
    value = withBackgroundLoadField(value, fieldID, entry.value);
    baseline = withBackgroundLoadField(baseline, fieldID, entry.baseline);
  }
  for (const [field, fieldID] of [
    [backgroundLoadDraftFields.subprocessLimit, "subprocess_limit"] as const,
    [
      backgroundLoadDraftFields.selfHostedConcurrency,
      "musicbrainz_self_hosted_concurrency",
    ] as const,
  ]) {
    const entry = snapshot[field];
    if (!entry) return undefined;
    if (revision === undefined) revision = entry.revision;
    value = withBackgroundLoadField(value, fieldID, entry.value);
    baseline = withBackgroundLoadField(baseline, fieldID, entry.baseline);
  }
  if (revision === undefined) return undefined;
  return { value, baseline, revision };
}

function backgroundLoadConflictText(load: BackgroundLoadSettings) {
  return [
    ...backgroundLoadQueueIDs.map(
      (queue) => `${queue} ${load.queue_workers[queue]}`,
    ),
    `subprocesses ${load.subprocess_limit}`,
    `self-hosted MusicBrainz ${load.musicbrainz_self_hosted_concurrency}`,
  ].join(", ");
}

function isBackgroundLoadSettings(
  value: unknown,
): value is BackgroundLoadSettings {
  return (
    typeof value === "object" &&
    value !== null &&
    "queue_workers" in value &&
    "subprocess_limit" in value &&
    "musicbrainz_self_hosted_concurrency" in value
  );
}

type SettingsSaveOutcome = SettingsGuardedSaveOutcome & {
  group:
    | "concurrency"
    | "matchingThreshold"
    | "publicationTemplate"
    | "workDirectory"
    | "musicBrainz"
    | "backgroundLoad"
    | "outputDirectory"
    | "toolsDirectory"
    | "searchIntervals"
    | "all";
  validSavedTarget?: boolean;
  confirmationRead?: boolean;
};
class SettingsLocalizedError extends SettingsMessageError {}
class SettingsConflictError extends SettingsLocalizedError {}
class SettingsValidationError extends Error {
  readonly feedback: SettingsFeedback;

  constructor(reason: Error) {
    super();
    this.feedback =
      reason instanceof SettingsMessageError
        ? reason.descriptor
        : reason.message;
  }
}

function displaySettingValue(value: unknown) {
  return typeof value === "string" ? `«${value}»` : JSON.stringify(value);
}

function musicBrainzSavedSnapshot(
  settings: SetupStateBody["settings"],
): MusicBrainzSavedSnapshot {
  return {
    mode:
      settings.musicbrainz_mode === "self-hosted" ? "self-hosted" : "public",
    baseURL: settings.musicbrainz_base_url,
    delay: settings.musicbrainz_self_hosted_delay_seconds,
    throttle: settings.musicbrainz_self_hosted_throttle,
    metadataInterval: settings.musicbrainz_metadata_ttl_hours,
  };
}

type SectionDraft<T> = {
  value: T | undefined;
  baseline: T | undefined;
  revision: number;
};

function useSectionDraft<T>(
  equal: (left: T, right: T) => boolean = Object.is,
  restored?: { value: unknown; baseline: unknown; revision: number },
) {
  const [draft, setDraft] = useState<SectionDraft<T>>(() => ({
    value: restored?.value as T | undefined,
    baseline: restored?.baseline as T | undefined,
    revision: restored?.revision ?? 0,
  }));
  const current = useRef(draft);
  const pendingRevision = useRef<number | undefined>(undefined);
  const update = useCallback((value: T) => {
    const next = {
      ...current.current,
      value,
      revision: current.current.revision + 1,
    };
    current.current = next;
    setDraft(next);
  }, []);
  const sync = useCallback(
    (value: T) => {
      const previous = current.current;
      const pristine =
        pendingRevision.current === undefined &&
        (previous.value === undefined ||
          (previous.baseline !== undefined &&
            equal(previous.value, previous.baseline)));
      let baseline = pristine ? value : previous.baseline;
      let draftValue = pristine ? value : previous.value;
      if (
        !pristine &&
        typeof previous.value === "object" &&
        previous.value !== null &&
        typeof previous.baseline === "object" &&
        previous.baseline !== null &&
        typeof value === "object" &&
        value !== null
      ) {
        baseline = { ...previous.baseline };
        draftValue = { ...previous.value };
        for (const key of Object.keys(value)) {
          if (
            Object.is(
              (previous.value as Record<string, unknown>)[key],
              (previous.baseline as Record<string, unknown>)[key],
            )
          ) {
            (baseline as Record<string, unknown>)[key] = (
              value as Record<string, unknown>
            )[key];
            (draftValue as Record<string, unknown>)[key] = (
              value as Record<string, unknown>
            )[key];
            continue;
          }
          const previousValue = (previous.value as Record<string, unknown>)[
            key
          ];
          const previousBaseline = (
            previous.baseline as Record<string, unknown>
          )[key];
          const fresh = (value as Record<string, unknown>)[key];
          if (
            typeof previousValue !== "object" ||
            previousValue === null ||
            typeof previousBaseline !== "object" ||
            previousBaseline === null ||
            typeof fresh !== "object" ||
            fresh === null
          )
            continue;
          const nestedValue: Record<string, unknown> = {
            ...(previousValue as Record<string, unknown>),
          };
          const nestedBaseline: Record<string, unknown> = {
            ...(previousBaseline as Record<string, unknown>),
          };
          let nestedChanged = false;
          for (const nestedKey of Object.keys(fresh)) {
            if (Object.is(nestedValue[nestedKey], nestedBaseline[nestedKey])) {
              nestedValue[nestedKey] = (fresh as Record<string, unknown>)[
                nestedKey
              ];
              nestedBaseline[nestedKey] = (fresh as Record<string, unknown>)[
                nestedKey
              ];
              nestedChanged = true;
            }
          }
          if (nestedChanged) {
            (baseline as Record<string, unknown>)[key] = nestedBaseline;
            (draftValue as Record<string, unknown>)[key] = nestedValue;
          }
        }
      }
      const next = { ...previous, baseline, value: draftValue };
      current.current = next;
      setDraft(next);
    },
    [equal],
  );
  const capture = useCallback(
    () => ({
      value: current.current.value,
      baseline: current.current.baseline,
      revision: current.current.revision,
    }),
    [],
  );
  const beginSave = useCallback((revision: number) => {
    pendingRevision.current = revision;
  }, []);
  const endSave = useCallback((revision: number) => {
    if (pendingRevision.current === revision)
      pendingRevision.current = undefined;
  }, []);
  const acknowledge = useCallback((value: T, revision: number | undefined) => {
    const previous = current.current;
    const next = {
      ...previous,
      baseline: value,
      value: previous.revision === revision ? value : previous.value,
    };
    current.current = next;
    setDraft(next);
  }, []);
  const acknowledgeField = useCallback(
    <K extends keyof T>(
      field: K,
      submitted: T[K],
      saved: T[K],
      preserveDraft = false,
    ) => {
      const previous = current.current;
      if (
        typeof previous.value !== "object" ||
        previous.value === null ||
        typeof previous.baseline !== "object" ||
        previous.baseline === null
      )
        return;
      const baseline = { ...previous.baseline, [field]: saved };
      const value = {
        ...previous.value,
        [field]:
          !preserveDraft && Object.is(previous.value[field], submitted)
            ? saved
            : previous.value[field],
      };
      const next = { ...previous, value, baseline };
      current.current = next;
      setDraft(next);
    },
    [],
  );
  const dirty =
    draft.value !== undefined &&
    draft.baseline !== undefined &&
    !equal(draft.value, draft.baseline);
  const persisted = useCallback((): SettingsDraftValue | undefined => {
    const value = current.current.value;
    const baseline = current.current.baseline;
    if (typeof value !== "string" || typeof baseline !== "string")
      return undefined;
    return { value, baseline, revision: current.current.revision };
  }, []);
  const snapshot = useCallback(() => current.current, []);
  const isPristineAndIdle = useCallback(
    () =>
      pendingRevision.current === undefined &&
      (current.current.value === undefined ||
        (current.current.baseline !== undefined &&
          equal(current.current.value, current.current.baseline))),
    [equal],
  );
  return {
    value: draft.value,
    baseline: draft.baseline,
    revision: draft.revision,
    dirty,
    update,
    sync,
    capture,
    beginSave,
    endSave,
    acknowledge,
    acknowledgeField,
    persisted,
    snapshot,
    isPristineAndIdle,
  };
}

const sameMusicBrainz = (
  left: {
    mode: UpdateMusicBrainzBodyMode;
    baseURL: string;
    selfHostedThrottle: boolean;
    selfHostedDelaySeconds: string;
    metadataInterval: string;
  },
  right: {
    mode: UpdateMusicBrainzBodyMode;
    baseURL: string;
    selfHostedThrottle: boolean;
    selfHostedDelaySeconds: string;
    metadataInterval: string;
  },
) =>
  left.mode === right.mode &&
  left.baseURL === right.baseURL &&
  left.selfHostedThrottle === right.selfHostedThrottle &&
  left.selfHostedDelaySeconds === right.selfHostedDelaySeconds &&
  left.metadataInterval === right.metadataInterval;

function matchingThresholdNumber(value: string): number | undefined {
  const normalized = value.trim().replace(",", ".");
  if (!/^(?:\d+(?:\.\d*)?|\.\d+)$/.test(normalized)) return undefined;
  const numeric = Number(normalized);
  if (!Number.isFinite(numeric) || numeric < 0 || numeric > 1) return undefined;
  return numeric;
}

function formatMatchingThreshold(value: number) {
  const fixed = value.toFixed(2);
  return Number(fixed) === value ? fixed : String(value);
}

function message(reason: unknown): SettingsFeedback {
  if (reason instanceof SettingsMessageError) return reason.descriptor;
  if (reason instanceof SettingsValidationError) return reason.feedback;
  if (reason instanceof Error) return reason.message;
  return settingsNotice("requestFailed");
}

function feedbackText(feedback: SettingsFeedback, locale: "en" | "ru") {
  return typeof feedback === "string"
    ? feedback
    : settingsMessage(locale, feedback.key, feedback.values);
}

function settingsSuccessful<
  T extends { status: number },
  S extends T["status"],
>(response: T, status: S): Extract<T, { status: S }> {
  if (response.status !== status) throw settingsHttpError(response);
  return response as Extract<T, { status: S }>;
}

function activeOperation(operation: OperationResponse) {
  return (
    operation.state === "queued" ||
    operation.state === "running" ||
    operation.state === "failed"
  );
}

function tokenSource(
  hasToken: boolean,
  onChanged: () => void | Promise<void>,
): SettingsTokenSource {
  return {
    useModel: function useModel() {
      return useGitHubTokenFormModel({ hasToken, onChanged });
    },
  };
}

const searchCatalogs = ["musicbrainz", "local"] as const;
type SearchCatalog = (typeof searchCatalogs)[number];
const searchFields = {
  local: "localSearchInterval",
  musicbrainz: "musicBrainzSearchInterval",
} as const;

function useIntervalDraft(restored?: SettingsDraftValue) {
  const draft = useSectionDraft<string>(Object.is, restored);
  const { capture, acknowledge, persisted, update } = draft;
  // Dirty compares against the latest server value. Keep the original
  // expectation separately until the user resolves a conflicting edit.
  const [expected, setExpected] = useState(restored?.expectedHours);
  const load = useCallback(
    (saved: string) => {
      const current = capture();
      const keep =
        current.value !== current.baseline && current.value !== saved;
      setExpected((previous) => {
        const original = previous ?? current.baseline;
        return keep && original !== saved ? original : undefined;
      });
      acknowledge(saved, keep ? undefined : current.revision);
    },
    [capture, acknowledge],
  );
  const withExpectation = useCallback(
    (entry?: SettingsDraftValue) =>
      entry && expected !== undefined && entry.value !== entry.baseline
        ? { ...entry, expectedHours: expected }
        : entry,
    [expected],
  );
  const snapshot = useCallback(
    () => withExpectation(persisted()),
    [persisted, withExpectation],
  );
  const { value, baseline, revision } = draft;
  const entry = useMemo(
    () => withExpectation(persistedTextDraft(value, baseline, revision)),
    [value, baseline, revision, withExpectation],
  );
  return {
    ...draft,
    load,
    expected,
    snapshot,
    entry,
    update(value: string) {
      if (value === capture().baseline) setExpected(undefined);
      update(value);
    },
    acknowledge(value: string, revision: number) {
      setExpected(undefined);
      acknowledge(value, revision);
    },
  };
}

function intervalDrafts(
  local?: SettingsDraftValue,
  mb?: SettingsDraftValue,
): SettingsDraftSnapshot {
  return {
    ...(local ? { localSearchInterval: local } : {}),
    ...(mb ? { musicBrainzSearchInterval: mb } : {}),
  };
}

function useCatalogSearchIntervals(restored: SettingsDraftSnapshot | null) {
  const local = useIntervalDraft(restored?.localSearchInterval);
  const musicbrainz = useIntervalDraft(restored?.musicBrainzSearchInterval);
  const [saved, setSaved] = useState<Record<SearchCatalog, string> | null>();
  useEffect(() => {
    if (saved !== undefined) return;
    const controller = new AbortController();
    async function load() {
      const result = await getCatalogSearchIntervals({
        signal: controller.signal,
        cache: "no-store",
      });
      if (controller.signal.aborted) return;
      const rows = settingsSuccessful(result, 200).data;
      const read = (code: SearchCatalog) => {
        const value = String(
          rows?.find((row) => row.code === code)?.search_interval_hours,
        );
        if (!searchIntervalHours(value))
          throw new Error("Missing search interval");
        return value;
      };
      const values = { local: read("local"), musicbrainz: read("musicbrainz") };
      local.load(values.local);
      musicbrainz.load(values.musicbrainz);
      setSaved(values);
    }
    void load().catch(() => {
      if (!controller.signal.aborted) setSaved(null);
    });
    return () => controller.abort();
  }, [saved, local.load, musicbrainz.load]);

  return {
    local,
    musicbrainz,
    saved,
    setSaved,
    retry: () => setSaved(undefined),
  };
}

export function useProductionSettingsModel(): SettingsScreenViewProps {
  const { locale } = useI18n();
  const t = (
    key: Parameters<typeof settingsMessage>[1],
    values?: Parameters<typeof settingsMessage>[2],
  ) => settingsMessage(locale, key, values);
  const [restoredSettingsDraft] = useState(() =>
    readSettingsDraft(getSettingsDraftStorage()),
  );
  const intervals = useCatalogSearchIntervals(restoredSettingsDraft);
  const [state, setState] = useState<SetupStateBody>();
  const [backgroundLoad, setBackgroundLoad] =
    useState<BackgroundLoadSettings>();
  const [backgroundLoadError, setBackgroundLoadError] = useState<
    SettingsFeedback | ""
  >("");
  const [backgroundLoadLoading, setBackgroundLoadLoading] = useState(false);
  const backgroundLoadRef = useRef<BackgroundLoadSettings | undefined>(
    undefined,
  );
  const backgroundLoadErrorRef = useRef<SettingsFeedback | "">("");
  const [conflictGeneration, refreshConflictNotices] = useState(0);
  const [reviewApprovals] = useState(
    () => new WeakMap<object, ReviewApproval>(),
  );
  const reviewListener =
    useRef<(event: SettingsReviewEvent) => void>(undefined);
  const subscribeReviews = useCallback(
    (listener: (event: SettingsReviewEvent) => void) => {
      reviewListener.current = listener;
      return () => {
        if (reviewListener.current === listener)
          reviewListener.current = undefined;
      };
    },
    [],
  );
  const publishReviewEvent = useCallback((event: SettingsReviewEvent) => {
    reviewListener.current?.(event);
  }, []);
  const issueReview = (
    approval: ReviewApproval,
    describe: (receipt: object) => SettingsReview,
  ) => {
    const receipt = {};
    reviewApprovals.set(receipt, approval);
    publishReviewEvent({ type: "review", review: describe(receipt) });
  };
  const authorizedConflictExpected = useRef<
    Partial<Record<ConflictGroup, unknown>>
  >({});
  const [installations, setInstallations] = useState<InstallationResponse[]>(
    [],
  );
  const [catalog, setCatalog] = useState<Partial<Record<Kind, CatalogBody>>>(
    {},
  );
  const [catalogBusy, setCatalogBusy] = useState(false);
  const [catalogError, setCatalogError] = useState<SettingsFeedback | "">("");
  const [checkedAt, setCheckedAt] = useState(
    () => localStorage.getItem(catalogCheckedKey) || "",
  );
  const [initialLoadComplete, setInitialLoadComplete] = useState(false);
  const [draftStorageWarning, setDraftStorageWarning] = useState(false);
  const [operations, setOperations] = useState<OperationResponse[]>([]);
  const [authEnabledDraft, setAuthEnabledDraft] = useState<
    boolean | undefined
  >();
  const [authUsername, setAuthUsername] = useState("");
  const [authPassword, setAuthPassword] = useState("");
  const [authConflict, setAuthConflict] = useState(false);
  const authIdentity = useRef<string | undefined>(undefined);
  const addressIdentity = useRef<string | null | undefined>(
    restoredSettingsDraft?.musicBrainzURL &&
      (restoredSettingsDraft.musicBrainzURL.value !==
        restoredSettingsDraft.musicBrainzURL.baseline ||
        restoredSettingsDraft.musicBrainzMode?.value !==
          restoredSettingsDraft.musicBrainzMode?.baseline)
      ? (restoredSettingsDraft.musicBrainzURL.configurationIdentity ?? null)
      : undefined,
  );
  const outputDirectory = useSectionDraft<string>(
    Object.is,
    restoredSettingsDraft?.outputDirectory,
  );
  const workDirectory = useSectionDraft<string>(
    Object.is,
    restoredSettingsDraft?.workDirectory,
  );
  const publicationFormat =
    useSectionDraft<UpdateSettingsBodyPublicationFormat>();
  const confirmedPublicationFormat = useRef<
    UpdateSettingsBodyPublicationFormat | undefined
  >(undefined);
  const publicationPathTemplate = useSectionDraft<string>(
    Object.is,
    restoredSettingsDraft?.publicationPathTemplate,
  );
  const publicationRemoveSources = useSectionDraft<boolean>();
  const publicationAutoCompleteAlbums = useSectionDraft<boolean>();
  const sourceFileConcurrency = useSectionDraft<string>(
    Object.is,
    restoredSettingsDraft?.sourceFileConcurrency,
  );
  const backgroundLoadDraft = useSectionDraft<BackgroundLoadValues>(
    backgroundLoadValuesEqual,
    restoredBackgroundLoadDraft(restoredSettingsDraft),
  );
  const matchingThreshold = useSectionDraft<string>(
    Object.is,
    restoredSettingsDraft?.matchingPairThreshold,
  );
  const musicBrainz = useSectionDraft(
    sameMusicBrainz,
    (() => {
      const mode = restoredSettingsDraft?.musicBrainzMode;
      const url = restoredSettingsDraft?.musicBrainzURL;
      const delay = restoredSettingsDraft?.musicBrainzDelay;
      const interval = restoredSettingsDraft?.musicBrainzMetadataInterval;
      if (!mode || !url || !delay) return undefined;
      return {
        value: {
          mode: mode.value as UpdateMusicBrainzBodyMode,
          baseURL: url.value,
          selfHostedThrottle: false,
          selfHostedDelaySeconds: delay.value,
          metadataInterval: interval?.value ?? "336",
        },
        baseline: {
          mode: mode.baseline as UpdateMusicBrainzBodyMode,
          baseURL: url.baseline,
          selfHostedThrottle: false,
          selfHostedDelaySeconds: delay.baseline,
          metadataInterval: interval?.baseline ?? "336",
        },
        revision: Math.max(
          mode.revision,
          url.revision,
          delay.revision,
          interval?.revision ?? 0,
        ),
      };
    })(),
  );
  const lrclib = useSectionDraft<boolean>();
  const logLevel = useSectionDraft<UpdateLogLevelBodyLevel>();
  const settingsQueue = useRef<Promise<void>>(Promise.resolve());
  const [selectedRelease, setSelectedRelease] = useState<
    Partial<Record<Kind, string>>
  >({});
  const [moveDirectory, setMoveDirectory] = useState(
    () => restoredSettingsDraft?.toolsDirectoryCandidate?.value ?? "",
  );
  const [removeOld, setRemoveOld] = useState(false);
  const [busy, setBusy] = useState(false);
  const [generalPendingCount, setGeneralPendingCount] = useState(0);
  const generalPending = useRef(0);
  const [generalFailures, setGeneralFailures] = useState<
    Partial<Record<GeneralSettingKey, GeneralSettingFailure>>
  >({});
  const [error, setError] = useState<SettingsFeedback | "">("");
  const [loadError, setLoadError] = useState<SettingsFeedback | "">("");
  const [moveFailure, setMoveFailure] = useState<SettingsFeedback | "">("");
  const [notice, setNotice] = useState<SettingsNotice | null>(null);
  const latestNavigationAttempt = useRef<number>(undefined);
  const guardedSaveListener =
    useRef<(event: SettingsGuardedSaveEvent) => void>(undefined);
  const subscribeGuardedSaves = useCallback(
    (listener: (event: SettingsGuardedSaveEvent) => void) => {
      guardedSaveListener.current = listener;
      return () => {
        if (guardedSaveListener.current === listener)
          guardedSaveListener.current = undefined;
      };
    },
    [],
  );
  const publishGuardedSave = (
    attemptId: number,
    outcome: SettingsGuardedSaveOutcome,
  ) => guardedSaveListener.current?.({ attemptId, outcome });
  const automaticCatalogRequested = useRef(false);
  const catalogRequestInFlight = useRef(false);
  const screenLoadInFlight = useRef(false);
  const mountedRef = useRef(true);
  const mountGeneration = useRef(0);
  const screenLoadGeneration = useRef(0);
  const moveDirectoryRef = useRef(
    restoredSettingsDraft?.toolsDirectoryCandidate?.value ?? "",
  );
  const [moveDirectoryBaselineValue, setMoveDirectoryBaselineValue] = useState(
    restoredSettingsDraft?.toolsDirectoryCandidate?.baseline,
  );
  const moveDirectoryBaseline = useRef<string | undefined>(
    moveDirectoryBaselineValue,
  );
  const removeOldRef = useRef(false);
  const moveInputRevision = useRef(0);
  const moveSessionRevision = useRef(0);
  const moveRequestRevision = useRef(0);
  const movePendingRequest = useRef(0);
  const admittedMoves = useRef(
    new Map<string, { directory: string; inputRevision: number }>(),
  );
  const installSessionRevision = useRef(0);
  const installRequestRevision = useRef(0);
  const installPendingRequest = useRef(0);
  const installStartRevision = useRef(0);
  const moveStartRevision = useRef(0);
  const effectiveBusy = busy || generalPendingCount > 0;
  const order = useCatalogPriorities(Boolean(state), effectiveBusy);
  const isEffectivelyBusy = () => busy || generalPending.current > 0;

  const invalidateMovePlan = useCallback(() => {
    moveRequestRevision.current += 1;
    const hadPendingRequest = movePendingRequest.current !== 0;
    movePendingRequest.current = 0;
    publishReviewEvent({ type: "invalidate", kind: "move" });
    if (hadPendingRequest) setBusy(false);
  }, [publishReviewEvent]);
  const setMoveDirectoryValue = useCallback(
    (directory: string) => {
      moveDirectoryRef.current = directory;
      moveInputRevision.current += 1;
      invalidateMovePlan();
      setMoveDirectory(directory);
    },
    [invalidateMovePlan],
  );
  const setMoveDirectoryBaseline = useCallback((baseline: string) => {
    moveDirectoryBaseline.current = baseline;
    setMoveDirectoryBaselineValue(baseline);
  }, []);
  function setRemoveOldValue(remove: boolean) {
    removeOldRef.current = remove;
    moveInputRevision.current += 1;
    invalidateMovePlan();
    setRemoveOld(remove);
  }

  const readSettings = useCallback(() => {
    const request = settingsQueue.current.then(async () => {
      const [settings, backgroundLoad] = await Promise.allSettled([
        getSettings({ cache: "no-store" }),
        getBackgroundLoadSettings({ cache: "no-store" }),
      ]);
      return { settings, backgroundLoad };
    });
    settingsQueue.current = request.then(
      () => undefined,
      () => undefined,
    );
    return request;
  }, []);

  const syncForm = useCallback(
    (
      fresh: SetupStateBody,
      freshBackgroundLoad?: BackgroundLoadSettings,
      ack?: (fresh: SetupStateBody) => void,
    ) => {
      if (!mountedRef.current) return;
      setState(fresh);
      if (freshBackgroundLoad) {
        backgroundLoadRef.current = freshBackgroundLoad;
        setBackgroundLoad(freshBackgroundLoad);
        backgroundLoadDraft.sync(
          backgroundLoadValues(freshBackgroundLoad as BackgroundLoadNumbers),
        );
      }
      const settings = fresh.settings;
      outputDirectory.sync(settings.output_directory);
      workDirectory.sync(settings.work_directory);
      const freshPublicationFormat =
        settings.publication_format === "source"
          ? "source"
          : settings.publication_format === "m4a"
            ? "m4a"
            : "mka";
      const canAdoptPublicationFormat =
        publicationFormat.isPristineAndIdle() &&
        generalFailures.publicationFormat === undefined;
      publicationFormat.sync(freshPublicationFormat);
      if (canAdoptPublicationFormat)
        confirmedPublicationFormat.current = freshPublicationFormat;
      publicationPathTemplate.sync(settings.publication_path_template);
      publicationRemoveSources.sync(settings.publication_remove_sources);
      publicationAutoCompleteAlbums.sync(
        settings.publication_auto_complete_albums,
      );
      sourceFileConcurrency.sync(String(settings.source_file_concurrency));
      matchingThreshold.sync(
        formatMatchingThreshold(settings.matching_pair_threshold),
      );
      musicBrainz.sync({
        mode:
          settings.musicbrainz_mode === "self-hosted"
            ? "self-hosted"
            : "public",
        baseURL: settings.musicbrainz_base_url,
        selfHostedThrottle: settings.musicbrainz_self_hosted_throttle,
        selfHostedDelaySeconds: String(
          settings.musicbrainz_self_hosted_delay_seconds,
        ),
        metadataInterval: String(settings.musicbrainz_metadata_ttl_hours),
      });
      lrclib.sync(settings.lrclib_enabled);
      logLevel.sync(settings.log_level as UpdateLogLevelBodyLevel);
      const moveDirectoryDirty =
        moveDirectoryBaseline.current !== undefined &&
        moveDirectoryRef.current !== moveDirectoryBaseline.current;
      if (
        moveDirectoryBaseline.current !== undefined &&
        moveDirectoryBaseline.current !== settings.tools_directory
      )
        invalidateMovePlan();
      if (!moveDirectoryDirty) {
        if (moveDirectoryRef.current !== settings.tools_directory)
          setMoveDirectoryValue(settings.tools_directory);
        setMoveDirectoryBaseline(settings.tools_directory);
      }
      ack?.(fresh);
    },
    [
      setMoveDirectoryValue,
      setMoveDirectoryBaseline,
      generalFailures.publicationFormat,
      backgroundLoadDraft.sync,
      outputDirectory.sync,
      workDirectory.sync,
      publicationFormat.sync,
      publicationFormat.isPristineAndIdle,
      publicationPathTemplate.sync,
      publicationRemoveSources.sync,
      publicationAutoCompleteAlbums.sync,
      sourceFileConcurrency.sync,
      matchingThreshold.sync,
      musicBrainz.sync,
      lrclib.sync,
      logLevel.sync,
      invalidateMovePlan,
    ],
  );

  const currentSettingsDraftSnapshot =
    useCallback((): SettingsDraftSnapshot => {
      const musicDraft = musicBrainz.snapshot();
      const outputDraft = outputDirectory.persisted();
      const workDraft = workDirectory.persisted();
      const templateDraft = publicationPathTemplate.persisted();
      const concurrencyDraft = sourceFileConcurrency.persisted();
      const thresholdDraft = matchingThreshold.persisted();
      const backgroundDraft = backgroundLoadDraft.capture();
      return {
        ...intervalDrafts(
          intervals.local.snapshot(),
          intervals.musicbrainz.snapshot(),
        ),
        ...(outputDraft ? { outputDirectory: outputDraft } : {}),
        ...(workDraft ? { workDirectory: workDraft } : {}),
        ...(templateDraft ? { publicationPathTemplate: templateDraft } : {}),
        ...(concurrencyDraft
          ? { sourceFileConcurrency: concurrencyDraft }
          : {}),
        ...(thresholdDraft ? { matchingPairThreshold: thresholdDraft } : {}),
        ...backgroundLoadDraftSnapshot(
          backgroundDraft.value,
          backgroundDraft.baseline,
          backgroundDraft.revision,
        ),
        toolsDirectoryCandidate: {
          value: moveDirectoryRef.current,
          baseline: moveDirectoryBaseline.current ?? "",
          revision: moveInputRevision.current,
        },
        ...(musicDraft.value && musicDraft.baseline
          ? {
              musicBrainzMode: {
                value: musicDraft.value.mode,
                baseline: musicDraft.baseline.mode,
                revision: musicDraft.revision,
              },
              musicBrainzURL: {
                value: musicDraft.value.baseURL,
                baseline: musicDraft.baseline.baseURL,
                revision: musicDraft.revision,
                ...((musicDraft.value.baseURL !== musicDraft.baseline.baseURL ||
                  musicDraft.value.mode !== musicDraft.baseline.mode) &&
                typeof addressIdentity.current === "string"
                  ? { configurationIdentity: addressIdentity.current }
                  : {}),
              },
              musicBrainzDelay: {
                value: musicDraft.value.selfHostedDelaySeconds,
                baseline: musicDraft.baseline.selfHostedDelaySeconds,
                revision: musicDraft.revision,
              },
              musicBrainzMetadataInterval: {
                value: musicDraft.value.metadataInterval,
                baseline: musicDraft.baseline.metadataInterval,
                revision: musicDraft.revision,
              },
            }
          : {}),
      };
    }, [
      intervals.local.snapshot,
      intervals.musicbrainz.snapshot,
      musicBrainz.snapshot,
      outputDirectory.persisted,
      workDirectory.persisted,
      publicationPathTemplate.persisted,
      sourceFileConcurrency.persisted,
      matchingThreshold.persisted,
      backgroundLoadDraft.capture,
    ]);

  const hasUnsavedSettingsTextDrafts = useCallback(
    () =>
      settingsDraftIsDirty(currentSettingsDraftSnapshot()) ||
      authEnabledDraft !== undefined ||
      authUsername.length > 0 ||
      authPassword.length > 0,
    [
      currentSettingsDraftSnapshot,
      authEnabledDraft,
      authUsername,
      authPassword,
    ],
  );

  const refreshState = useCallback(
    async (
      ack?: (fresh: SetupStateBody) => void,
      isCurrent: () => boolean = () => mountedRef.current,
    ) => {
      const generation = mountGeneration.current;
      const { settings: settingsResult, backgroundLoad: loadResult } =
        await readSettings();
      if (settingsResult.status === "rejected") throw settingsResult.reason;
      const response = settingsSuccessful(settingsResult.value, 200);
      let load: BackgroundLoadSettings | undefined;
      let loadError: SettingsFeedback | "" = "";
      if (loadResult.status === "fulfilled") {
        try {
          load = settingsSuccessful(loadResult.value, 200).data;
        } catch (reason) {
          loadError = message(reason);
        }
      } else {
        loadError = message(loadResult.reason);
      }
      if (
        !mountedRef.current ||
        mountGeneration.current !== generation ||
        !isCurrent()
      )
        return response.data;
      backgroundLoadErrorRef.current = loadError;
      setBackgroundLoadError(loadError);
      syncForm(response.data, load, ack);
      return response.data;
    },
    [readSettings, syncForm],
  );

  const retryBackgroundLoad = useCallback(async () => {
    if (!mountedRef.current || backgroundLoadLoading) return;
    setBackgroundLoadLoading(true);
    try {
      const request = settingsQueue.current.then(() =>
        getBackgroundLoadSettings({ cache: "no-store" }),
      );
      settingsQueue.current = request.then(
        () => undefined,
        () => undefined,
      );
      const response = settingsSuccessful(await request, 200);
      if (!mountedRef.current) return;
      const load = response.data;
      backgroundLoadRef.current = load;
      setBackgroundLoad(load);
      backgroundLoadErrorRef.current = "";
      setBackgroundLoadError("");
      backgroundLoadDraft.sync(
        backgroundLoadValues(load as BackgroundLoadNumbers),
      );
    } catch (reason) {
      if (!mountedRef.current) return;
      const detail = message(reason);
      backgroundLoadErrorRef.current = detail;
      setBackgroundLoadError(detail);
    } finally {
      if (mountedRef.current) setBackgroundLoadLoading(false);
    }
  }, [backgroundLoadLoading, backgroundLoadDraft.sync]);

  function confirmConflictingSave(
    group: ConflictGroup,
    currentValue: unknown,
    onConfirm: () => void,
  ): boolean {
    if (
      !(group in conflictValues) ||
      Object.hasOwn(authorizedConflictExpected.current, group)
    ) {
      onConfirm();
      return false;
    }
    requestConflictApproval({ group, currentValue, onConfirm });
    return true;
  }

  function requestConflictApproval(confirmation: ConflictConfirmation) {
    issueReview({ kind: "conflict", confirmation }, (receipt) => ({
      kind: "conflict",
      receipt,
      replacement: {
        group: confirmation.group,
        value: displaySettingValue(confirmation.currentValue),
      },
    }));
  }

  function expectedForSave<T>(group: ConflictGroup, fallback: T): T {
    if (!Object.hasOwn(authorizedConflictExpected.current, group))
      return fallback;
    const expected = authorizedConflictExpected.current[group] as T;
    delete authorizedConflictExpected.current[group];
    return expected;
  }

  async function acceptSettingsWrite<
    T extends { status: number },
    S extends T["status"],
  >(response: T, expectedStatus: S) {
    if (response.status === 409) {
      try {
        await refreshState();
        refreshConflictNotices((generation) => generation + 1);
      } catch (reason) {
        throw new SettingsConflictError(
          settingsNotice("settingsConflictRefreshFailed", {
            detail: message(reason),
          }),
        );
      }
      throw new SettingsConflictError(
        settingsNotice("settingsConflictDraftKept"),
      );
    }
    if (response.status === 400 || response.status === 422)
      throw new SettingsValidationError(settingsHttpError(response));
    return settingsSuccessful(response, expectedStatus);
  }

  const refreshInstallations = useCallback(
    async (isCurrent: () => boolean = () => mountedRef.current) => {
      const generation = mountGeneration.current;
      const [ffmpeg, fpcalc] = await Promise.all([
        listInstallations({ package_kind: "ffmpeg" }),
        listInstallations({ package_kind: "fpcalc" }),
      ]);
      settingsSuccessful(ffmpeg, 200);
      settingsSuccessful(fpcalc, 200);
      if (
        !mountedRef.current ||
        mountGeneration.current !== generation ||
        !isCurrent()
      )
        return;
      setInstallations([
        ...((ffmpeg.data as InstallationsBody).installations || []),
        ...((fpcalc.data as InstallationsBody).installations || []),
      ]);
    },
    [],
  );

  const refreshOperations = useCallback(
    async (isCurrent: () => boolean = () => mountedRef.current) => {
      const generation = mountGeneration.current;
      const response = settingsSuccessful(
        await listOperations({ tool_discovery: "install_and_move" }),
        200,
      );
      const active = (response.data.operations || []).filter(activeOperation);
      if (
        !mountedRef.current ||
        mountGeneration.current !== generation ||
        !isCurrent()
      )
        return active;
      setOperations(active);
      return active;
    },
    [],
  );

  const readRunningOperations = useCallback(async () => {
    const response = settingsSuccessful(
      await listOperations({ state: "running" }),
      200,
    );
    return (response.data.operations || []).length > 0;
  }, []);

  const loadScreen = useCallback(async () => {
    if (!mountedRef.current || screenLoadInFlight.current) return;
    const generalSettingsBarrier = generalSettingsQueue;
    screenLoadInFlight.current = true;
    const generation = ++screenLoadGeneration.current;
    const isCurrent = () =>
      mountedRef.current && screenLoadGeneration.current === generation;
    setBusy(true);
    setInitialLoadComplete(false);
    try {
      const results = await Promise.allSettled([
        generalSettingsBarrier.then(() => refreshState(undefined, isCurrent)),
        refreshInstallations(isCurrent),
        refreshOperations(isCurrent),
      ]);
      const failure = results.find(
        (result): result is PromiseRejectedResult =>
          result.status === "rejected",
      );
      if (failure) throw failure.reason;
      if (isCurrent()) {
        setLoadError("");
        setInitialLoadComplete(true);
      }
    } catch (reason) {
      if (isCurrent()) setLoadError(message(reason));
    } finally {
      if (isCurrent()) {
        screenLoadInFlight.current = false;
        setBusy(false);
      }
    }
  }, [refreshInstallations, refreshOperations, refreshState]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      mountGeneration.current += 1;
      screenLoadGeneration.current += 1;
      screenLoadInFlight.current = false;
    };
  }, []);
  useEffect(() => {
    void loadScreen();
  }, [loadScreen]);
  const requestCatalog = useCallback(async () => {
    if (!mountedRef.current || catalogRequestInFlight.current) return;
    const generation = mountGeneration.current;
    const isCurrent = () =>
      mountedRef.current && mountGeneration.current === generation;
    catalogRequestInFlight.current = true;
    setCatalogBusy(true);
    setCatalogError("");
    try {
      const catalogs = await loadManagedToolCatalogs(settingsHttpError);
      if (!isCurrent()) return;
      setCatalog(catalogs);
      const timestamp = new Date().toISOString();
      localStorage.setItem(catalogCheckedKey, timestamp);
      setCheckedAt(timestamp);
    } catch (reason) {
      if (isCurrent()) setCatalogError(message(reason));
    } finally {
      catalogRequestInFlight.current = false;
      if (isCurrent()) setCatalogBusy(false);
    }
  }, []);

  useEffect(() => {
    if (!initialLoadComplete || !state || automaticCatalogRequested.current)
      return;
    const last = checkedAt ? Date.parse(checkedAt) : 0;
    if (!last || Date.now() - last >= cooldownMs) {
      automaticCatalogRequested.current = true;
      void requestCatalog();
    }
  }, [checkedAt, initialLoadComplete, requestCatalog, state]);

  const localSearch = intervals.local.entry;
  const mbSearch = intervals.musicbrainz.entry;
  const persistedSettingsDraftSnapshot = useMemo<SettingsDraftSnapshot>(() => {
    const output = persistedTextDraft(
      outputDirectory.value,
      outputDirectory.baseline,
      outputDirectory.revision,
    );
    const work = persistedTextDraft(
      workDirectory.value,
      workDirectory.baseline,
      workDirectory.revision,
    );
    const template = persistedTextDraft(
      publicationPathTemplate.value,
      publicationPathTemplate.baseline,
      publicationPathTemplate.revision,
    );
    const concurrency = persistedTextDraft(
      sourceFileConcurrency.value,
      sourceFileConcurrency.baseline,
      sourceFileConcurrency.revision,
    );
    const threshold = persistedTextDraft(
      matchingThreshold.value,
      matchingThreshold.baseline,
      matchingThreshold.revision,
    );
    const backgroundValue = backgroundLoadDraft.value;
    const backgroundBaseline = backgroundLoadDraft.baseline;
    const musicValue = musicBrainz.value;
    const musicBaseline = musicBrainz.baseline;
    return {
      ...intervalDrafts(localSearch, mbSearch),
      ...(output ? { outputDirectory: output } : {}),
      ...(work ? { workDirectory: work } : {}),
      ...(template ? { publicationPathTemplate: template } : {}),
      ...(concurrency ? { sourceFileConcurrency: concurrency } : {}),
      ...(threshold ? { matchingPairThreshold: threshold } : {}),
      ...backgroundLoadDraftSnapshot(
        backgroundValue,
        backgroundBaseline,
        backgroundLoadDraft.revision,
      ),
      toolsDirectoryCandidate: {
        value: moveDirectory,
        baseline:
          moveDirectoryBaselineValue ?? state?.settings.tools_directory ?? "",
        revision: moveInputRevision.current,
      },
      ...(musicValue && musicBaseline
        ? {
            musicBrainzMode: {
              value: musicValue.mode,
              baseline: musicBaseline.mode,
              revision: musicBrainz.revision,
            },
            musicBrainzURL: {
              value: musicValue.baseURL,
              baseline: musicBaseline.baseURL,
              revision: musicBrainz.revision,
              ...((musicValue.baseURL !== musicBaseline.baseURL ||
                musicValue.mode !== musicBaseline.mode) &&
              typeof addressIdentity.current === "string"
                ? { configurationIdentity: addressIdentity.current }
                : {}),
            },
            musicBrainzDelay: {
              value: musicValue.selfHostedDelaySeconds,
              baseline: musicBaseline.selfHostedDelaySeconds,
              revision: musicBrainz.revision,
            },
            musicBrainzMetadataInterval: {
              value: musicValue.metadataInterval,
              baseline: musicBaseline.metadataInterval,
              revision: musicBrainz.revision,
            },
          }
        : {}),
    };
  }, [
    state,
    localSearch,
    mbSearch,
    outputDirectory.value,
    outputDirectory.baseline,
    outputDirectory.revision,
    workDirectory.value,
    workDirectory.baseline,
    workDirectory.revision,
    publicationPathTemplate.value,
    publicationPathTemplate.baseline,
    publicationPathTemplate.revision,
    sourceFileConcurrency.value,
    sourceFileConcurrency.baseline,
    sourceFileConcurrency.revision,
    matchingThreshold.value,
    matchingThreshold.baseline,
    matchingThreshold.revision,
    backgroundLoadDraft.value,
    backgroundLoadDraft.baseline,
    backgroundLoadDraft.revision,
    musicBrainz.value,
    musicBrainz.baseline,
    musicBrainz.revision,
    moveDirectory,
    moveDirectoryBaselineValue,
  ]);

  useEffect(() => {
    if (!initialLoadComplete || !state) return;
    const dirty = settingsDraftIsDirty(persistedSettingsDraftSnapshot);
    const stored = writeSettingsDraft(
      getSettingsDraftStorage(),
      dirty ? persistedSettingsDraftSnapshot : null,
    );
    setDraftStorageWarning(!stored && dirty);
  }, [initialLoadComplete, persistedSettingsDraftSnapshot, state]);

  async function mutate<
    T extends { status: number },
    C extends { revision: number },
  >(
    action: (saved: C) => Promise<T>,
    status: T["status"],
    successText: SettingsNotice,
    capture: () => C,
    acknowledge: (fresh: SetupStateBody, revision: number) => void,
    beginDraftSave: (revision: number) => void,
    endDraftSave: (revision: number) => void,
    capturedDraft?: C,
    saveAlreadyStarted = false,
    manageBusy = true,
    onFailure?: (
      savedDraft: C,
      phase: GeneralFailurePhase,
      reason: unknown,
    ) => boolean,
    shouldAnnounce?: (savedDraft: C) => boolean,
    originatingGeneration = mountGeneration.current,
  ): Promise<SettingsSaveOutcome> {
    const savedDraft = capturedDraft ?? capture();
    const generation = originatingGeneration;
    const isCurrent = () =>
      mountedRef.current && mountGeneration.current === generation;
    if (!saveAlreadyStarted) beginDraftSave(savedDraft.revision);
    if (manageBusy && isCurrent()) setBusy(true);
    if (isCurrent()) {
      setError("");
      setNotice(null);
    }
    let phase: GeneralFailurePhase = "write";
    try {
      const response = await action(savedDraft);
      await acceptSettingsWrite(response, status);
      phase = "confirm";
      try {
        await refreshState((fresh) => acknowledge(fresh, savedDraft.revision));
      } catch (reason) {
        throw new SettingsLocalizedError(
          settingsNotice("settingsAcceptedRefreshFailed", {
            detail: message(reason),
          }),
        );
      }
      if (isCurrent() && (shouldAnnounce?.(savedDraft) ?? true))
        setNotice(successText);
      return { status: "saved", group: "all" };
    } catch (reason) {
      const conflict = reason instanceof SettingsConflictError;
      if (conflict) refreshConflictNotices((generation) => generation + 1);
      const report = isCurrent()
        ? conflict
          ? true
          : (onFailure?.(savedDraft, phase, reason) ?? true)
        : false;
      if (isCurrent() && report) setError(message(reason));
      const status = conflict
        ? "conflict"
        : reason instanceof SettingsValidationError
          ? "invalid"
          : phase === "confirm"
            ? "uncertain"
            : "failed";
      return { status, group: "all", message: message(reason) };
    } finally {
      endDraftSave(savedDraft.revision);
      if (manageBusy && isCurrent()) setBusy(false);
    }
  }

  function mutateGeneral<
    T extends { status: number },
    C extends { revision: number },
  >(
    action: (saved: C) => Promise<T>,
    status: T["status"],
    successText: SettingsNotice,
    capture: () => C,
    acknowledge: (fresh: SetupStateBody, revision: number) => void,
    beginDraftSave: (revision: number) => void,
    endDraftSave: (revision: number) => void,
    onFailure: (
      savedDraft: C,
      phase: GeneralFailurePhase,
      reason: unknown,
    ) => boolean,
    shouldAnnounce: (savedDraft: C) => boolean,
  ) {
    const generation = mountGeneration.current;
    const savedDraft = capture();
    beginDraftSave(savedDraft.revision);
    generalPending.current += 1;
    if (mountedRef.current) setGeneralPendingCount(generalPending.current);
    const request = generalSettingsQueue.then(() =>
      mutate(
        action,
        status,
        successText,
        capture,
        acknowledge,
        beginDraftSave,
        endDraftSave,
        savedDraft,
        true,
        false,
        onFailure,
        shouldAnnounce,
        generation,
      ),
    );
    const settled = request.finally(() => {
      generalPending.current -= 1;
      if (mountedRef.current && mountGeneration.current === generation)
        setGeneralPendingCount(generalPending.current);
    });
    generalSettingsQueue = settled.then(
      () => undefined,
      () => undefined,
    );
    return settled;
  }

  function savePublicationFormat(value: UpdateSettingsBodyPublicationFormat) {
    publicationFormat.update(value);
    clearGeneralFailure("publicationFormat");
    void mutateGeneral(
      (savedDraft) =>
        updateSettings({
          publication_format: savedDraft.value ?? value,
          expected: {
            publication_format:
              confirmedPublicationFormat.current ??
              (savedDraft.baseline as UpdateSettingsBodyPublicationFormat) ??
              state?.settings.publication_format ??
              value,
          } satisfies UpdateSettingsExpectedBody,
        }),
      204,
      settingsNotice("publicationFormatSaved"),
      publicationFormat.capture,
      (fresh, revision) => {
        const confirmed =
          fresh.settings.publication_format === "source"
            ? "source"
            : fresh.settings.publication_format === "m4a"
              ? "m4a"
              : "mka";
        if (confirmed !== value)
          throw new SettingsLocalizedError(
            settingsNotice("serverDidNotConfirmFormat", { value, confirmed }),
          );
        confirmedPublicationFormat.current = confirmed;
        publicationFormat.acknowledge(confirmed, revision);
      },
      publicationFormat.beginSave,
      publicationFormat.endSave,
      (savedDraft, phase) =>
        recordGeneralFailure(
          "publicationFormat",
          savedDraft.revision,
          savedDraft.value ?? value,
          phase,
          publicationFormat.capture().revision,
        ),
      (savedDraft) =>
        publicationFormat.capture().revision === savedDraft.revision,
    );
  }

  async function saveConcurrency(): Promise<SettingsSaveOutcome> {
    if (isEffectivelyBusy()) return { status: "failed", group: "concurrency" };
    const draft = sourceFileConcurrency.capture();
    const current = state?.settings.source_file_concurrency;
    if (draft.value === undefined || current === undefined)
      return { status: "failed", group: "concurrency" };
    if (!sourceFileConcurrency.dirty)
      return { status: "saved", group: "concurrency" };
    if (!validConcurrency(draft.value))
      return {
        status: "invalid",
        group: "concurrency",
        message: settingsNotice("concurrencyMustBePositive"),
      };
    let attempt: Promise<SettingsSaveOutcome> | undefined;
    const confirmationPending = confirmConflictingSave(
      "concurrency",
      current,
      () => {
        attempt = mutate(
          (savedDraft) =>
            updateSettings({
              source_file_concurrency: Number(savedDraft.value),
              expected: {
                source_file_concurrency: Number(
                  expectedForSave(
                    "concurrency",
                    savedDraft.baseline ?? String(current),
                  ),
                ),
              } satisfies UpdateSettingsExpectedBody,
            }),
          204,
          settingsNotice("concurrencySaved"),
          sourceFileConcurrency.capture,
          (fresh, revision) =>
            sourceFileConcurrency.acknowledge(
              String(fresh.settings.source_file_concurrency),
              revision,
            ),
          sourceFileConcurrency.beginSave,
          sourceFileConcurrency.endSave,
          draft,
        ).then((result) => ({ ...result, group: "concurrency" }));
      },
    );
    if (confirmationPending)
      return { status: "confirmation_pending", group: "concurrency" };
    return (await attempt) ?? { status: "failed", group: "concurrency" };
  }

  async function saveBackgroundLoad(
    attemptId?: number,
  ): Promise<SettingsSaveOutcome> {
    if (isEffectivelyBusy())
      return { status: "failed", group: "backgroundLoad" };
    const draft = backgroundLoadDraft.capture();
    const current = backgroundLoadRef.current;
    if (!draft.value || !draft.baseline || !current)
      return { status: "failed", group: "backgroundLoad" };
    if (!backgroundLoadDraft.dirty)
      return { status: "saved", group: "backgroundLoad" };
    const submitted = backgroundLoadNumbers(draft.value);
    const expectedBase = backgroundLoadNumbers(draft.baseline);
    if (!submitted || !expectedBase) {
      const invalid = backgroundLoadInvalidFields(draft.value);
      const first = backgroundLoadFieldIDs.find((field) => invalid[field]);
      const field = first && backgroundFocusFields[first];
      if (field && attemptId === undefined)
        publishReviewEvent({ type: "invalid", field });
      return {
        status: "invalid",
        group: "backgroundLoad",
        message: settingsNotice("backgroundLoadMustBeInRange"),
        field,
      };
    }
    let attempt: Promise<SettingsSaveOutcome> | undefined;
    const finalize = (result: SettingsSaveOutcome): SettingsSaveOutcome => {
      if (result.status === "saved" && backgroundLoadErrorRef.current) {
        setNotice(null);
        result = {
          status: "uncertain",
          group: "backgroundLoad",
          message: settingsNotice("settingsAcceptedRefreshFailed", {
            detail: message(backgroundLoadErrorRef.current),
          }),
        };
      }
      return result;
    };
    const confirmationPending = confirmConflictingSave(
      "backgroundLoad",
      current,
      () => {
        attempt = mutate(
          (savedDraft) => {
            const values = savedDraft.value
              ? backgroundLoadNumbers(savedDraft.value)
              : undefined;
            if (!values)
              throw new SettingsMessageError(
                settingsNotice("backgroundLoadMustBeInRange"),
              );
            return updateBackgroundLoadSettings({
              values,
              expected: expectedForSave<BackgroundLoadNumbers>(
                "backgroundLoad",
                expectedBase,
              ),
            });
          },
          200,
          settingsNotice("backgroundLoadSaved"),
          backgroundLoadDraft.capture,
          (_fresh, revision) => {
            const saved = backgroundLoadRef.current;
            if (saved)
              backgroundLoadDraft.acknowledge(
                backgroundLoadValues(saved as BackgroundLoadNumbers),
                revision,
              );
          },
          backgroundLoadDraft.beginSave,
          backgroundLoadDraft.endSave,
          draft,
        ).then((result) => {
          const outcome = finalize({ ...result, group: "backgroundLoad" });
          // A replacement may be approved after the original save returned.
          if (confirmationPending && attemptId !== undefined)
            publishGuardedSave(attemptId, outcome);
          return outcome;
        });
      },
    );
    if (confirmationPending)
      return { status: "confirmation_pending", group: "backgroundLoad" };
    return (await attempt) ?? { status: "failed", group: "backgroundLoad" };
  }

  async function saveSearchInterval(
    code: SearchCatalog,
    attemptId?: number,
  ): Promise<SettingsSaveOutcome> {
    const group = "searchIntervals";
    const field = searchFields[code];
    const draft = intervals[code];
    const { value, baseline, revision } = draft.capture();
    if (isEffectivelyBusy() || !intervals.saved || baseline === undefined)
      return { status: "failed", group };
    const hours = searchIntervalHours(value ?? "");
    if (hours === undefined) return { status: "invalid", group, field };
    const current = intervals.saved[code];
    if (value === current) return { status: "saved", group };
    const expected = expectedForSave(field, draft.expected ?? baseline);
    if (expected !== current) {
      requestConflictApproval({
        group: field,
        currentValue: current,
        onConfirm: () => {
          if (draft.capture().revision !== revision) {
            delete authorizedConflictExpected.current[field];
            setError(settingsNotice("newChangesWhileSaving"));
            return;
          }
          void saveSearchInterval(code).then((outcome) => {
            if (attemptId !== undefined) publishGuardedSave(attemptId, outcome);
          });
        },
      });
      return { status: "confirmation_pending", group };
    }

    setBusy(true);
    setError("");
    setNotice(null);
    draft.beginSave(revision);
    try {
      const response = await updateCatalogSearchInterval(code, {
        expected_search_interval_hours: Number(expected),
        search_interval_hours: hours,
      });
      if (response.status === 409) {
        intervals.retry();
        refreshConflictNotices((generation) => generation + 1);
        return {
          status: "conflict",
          group,
          message: settingsNotice("settingsConflictDraftKept"),
        };
      }
      settingsSuccessful(response, 204);
      draft.acknowledge(String(hours), revision);
      intervals.setSaved(
        (previous) => previous && { ...previous, [code]: String(hours) },
      );
      if (draft.capture().revision !== revision) {
        return {
          status: "failed",
          group,
          message: settingsNotice("newChangesWhileSaving"),
        };
      }
      setNotice(settingsNotice("settingConfirmed"));
      return { status: "saved", group };
    } catch (reason) {
      setError(message(reason));
      return { status: "failed", group, message: message(reason) };
    } finally {
      draft.endSave(revision);
      setBusy(false);
    }
  }

  async function saveMatchingThreshold(): Promise<SettingsSaveOutcome> {
    if (isEffectivelyBusy())
      return { status: "failed", group: "matchingThreshold" };
    const draft = matchingThreshold.capture();
    const current = state?.settings.matching_pair_threshold;
    if (draft.value === undefined || current === undefined)
      return { status: "failed", group: "matchingThreshold" };
    if (!matchingThreshold.dirty)
      return { status: "saved", group: "matchingThreshold" };
    const submitted = matchingThresholdNumber(draft.value);
    if (submitted === undefined)
      return {
        status: "invalid",
        group: "matchingThreshold",
        message: settingsNotice("matchingThresholdMustBeInRange"),
      };
    let attempt: Promise<SettingsSaveOutcome> | undefined;
    const confirmationPending = confirmConflictingSave(
      "matchingThreshold",
      current,
      () => {
        attempt = mutate(
          (savedDraft) => {
            const expectedSource = expectedForSave<unknown>(
              "matchingThreshold",
              savedDraft.baseline ?? formatMatchingThreshold(current),
            );
            const expected =
              typeof expectedSource === "number"
                ? expectedSource
                : (matchingThresholdNumber(String(expectedSource)) ?? current);
            return updateSettings({
              matching_pair_threshold:
                matchingThresholdNumber(savedDraft.value ?? "") ?? submitted,
              expected: {
                matching_pair_threshold: expected,
              } satisfies UpdateSettingsExpectedBody,
            });
          },
          204,
          settingsNotice("matchingThresholdSaved"),
          matchingThreshold.capture,
          (fresh, revision) =>
            matchingThreshold.acknowledge(
              formatMatchingThreshold(fresh.settings.matching_pair_threshold),
              revision,
            ),
          matchingThreshold.beginSave,
          matchingThreshold.endSave,
          draft,
        ).then((result) => ({ ...result, group: "matchingThreshold" }));
      },
    );
    if (confirmationPending)
      return { status: "confirmation_pending", group: "matchingThreshold" };
    return (await attempt) ?? { status: "failed", group: "matchingThreshold" };
  }

  async function savePublicationTemplate(): Promise<SettingsSaveOutcome> {
    if (isEffectivelyBusy())
      return { status: "failed", group: "publicationTemplate" };
    const draft = publicationPathTemplate.capture();
    const current = state?.settings.publication_path_template;
    if (current === undefined)
      return { status: "failed", group: "publicationTemplate" };
    if (!publicationPathTemplate.dirty)
      return { status: "saved", group: "publicationTemplate" };
    if (!draft.value)
      return {
        status: "invalid",
        group: "publicationTemplate",
        message: settingsNotice("templateRequired"),
      };
    let attempt: Promise<SettingsSaveOutcome> | undefined;
    const confirmationPending = confirmConflictingSave(
      "publicationTemplate",
      current,
      () => {
        attempt = mutate(
          (savedDraft) =>
            updateSettings({
              publication_path_template: savedDraft.value,
              expected: {
                publication_path_template: expectedForSave(
                  "publicationTemplate",
                  savedDraft.baseline ?? current,
                ),
              } satisfies UpdateSettingsExpectedBody,
            }),
          204,
          settingsNotice("templateSaved"),
          publicationPathTemplate.capture,
          (fresh, revision) =>
            publicationPathTemplate.acknowledge(
              fresh.settings.publication_path_template,
              revision,
            ),
          publicationPathTemplate.beginSave,
          publicationPathTemplate.endSave,
          draft,
        ).then((result) => ({ ...result, group: "publicationTemplate" }));
      },
    );
    if (confirmationPending)
      return { status: "confirmation_pending", group: "publicationTemplate" };
    return (
      (await attempt) ?? {
        status: "failed",
        group: "publicationTemplate",
      }
    );
  }

  async function saveWorkDirectory(): Promise<SettingsSaveOutcome> {
    if (isEffectivelyBusy())
      return { status: "failed", group: "workDirectory" };
    const draft = workDirectory.capture();
    const current = state?.settings.work_directory;
    if (draft.value === undefined || current === undefined)
      return { status: "failed", group: "workDirectory" };
    if (!workDirectory.dirty)
      return { status: "saved", group: "workDirectory" };
    let attempt: Promise<SettingsSaveOutcome> | undefined;
    const confirmationPending = confirmConflictingSave(
      "workDirectory",
      current,
      () => {
        attempt = mutate(
          (savedDraft) =>
            updateSettings({
              work_directory: savedDraft.value,
              expected: {
                work_directory: expectedForSave(
                  "workDirectory",
                  savedDraft.baseline ?? current,
                ),
              } satisfies UpdateSettingsExpectedBody,
            }),
          204,
          settingsNotice("workDirectoryChanged"),
          workDirectory.capture,
          (fresh, revision) =>
            workDirectory.acknowledge(fresh.settings.work_directory, revision),
          workDirectory.beginSave,
          workDirectory.endSave,
          draft,
        ).then((result) => ({ ...result, group: "workDirectory" }));
      },
    );
    if (confirmationPending)
      return { status: "confirmation_pending", group: "workDirectory" };
    return (await attempt) ?? { status: "failed", group: "workDirectory" };
  }

  function savePublicationRemoveSources(enabled: boolean) {
    publicationRemoveSources.update(enabled);
    const savedDraft = publicationRemoveSources.capture();
    void mutate(
      (draft) =>
        updateSettings({
          publication_remove_sources: draft.value ?? enabled,
          expected: {
            publication_remove_sources:
              draft.baseline ??
              state?.settings.publication_remove_sources ??
              false,
          } satisfies UpdateSettingsExpectedBody,
        }),
      204,
      settingsNotice("sourceDeletionSaved"),
      publicationRemoveSources.capture,
      (fresh, revision) =>
        publicationRemoveSources.acknowledge(
          fresh.settings.publication_remove_sources,
          revision,
        ),
      publicationRemoveSources.beginSave,
      publicationRemoveSources.endSave,
      savedDraft,
    );
  }

  function savePublicationAutoCompleteAlbums(enabled: boolean) {
    publicationAutoCompleteAlbums.update(enabled);
    const savedDraft = publicationAutoCompleteAlbums.capture();
    void mutate(
      (draft) =>
        updateSettings({
          publication_auto_complete_albums: draft.value ?? enabled,
          expected: {
            publication_auto_complete_albums:
              draft.baseline ??
              state?.settings.publication_auto_complete_albums ??
              false,
          } satisfies UpdateSettingsExpectedBody,
        }),
      204,
      settingsNotice("albumCompletionSaved"),
      publicationAutoCompleteAlbums.capture,
      (fresh, revision) =>
        publicationAutoCompleteAlbums.acknowledge(
          fresh.settings.publication_auto_complete_albums,
          revision,
        ),
      publicationAutoCompleteAlbums.beginSave,
      publicationAutoCompleteAlbums.endSave,
      savedDraft,
    );
  }

  function saveLrclib(enabled: boolean) {
    if (
      order.busy ||
      isEffectivelyBusy() ||
      lrclib.capture().revision !== lrclib.revision
    )
      return;
    lrclib.update(enabled);
    const savedDraft = lrclib.capture();
    void mutate(
      (draft) =>
        updateLrclibSetting({
          enabled: draft.value ?? enabled,
        }),
      204,
      settingsNotice("lrclibSaved"),
      lrclib.capture,
      (fresh, revision) =>
        lrclib.acknowledge(fresh.settings.lrclib_enabled, revision),
      lrclib.beginSave,
      lrclib.endSave,
      savedDraft,
    );
  }

  function saveLogLevel(value: UpdateLogLevelBodyLevel) {
    logLevel.update(value);
    clearGeneralFailure("logLevel");
    void mutateGeneral(
      (savedDraft) =>
        updateLogLevel({
          level:
            savedDraft.value ??
            (state?.settings.log_level as UpdateLogLevelBodyLevel) ??
            "info",
        }),
      204,
      settingsNotice("logLevelApplied"),
      logLevel.capture,
      (fresh, revision) =>
        logLevel.acknowledge(
          fresh.settings.log_level as UpdateLogLevelBodyLevel,
          revision,
        ),
      logLevel.beginSave,
      logLevel.endSave,
      (savedDraft, phase) =>
        recordGeneralFailure(
          "logLevel",
          savedDraft.revision,
          savedDraft.value ?? value,
          phase,
          logLevel.capture().revision,
        ),
      (savedDraft) => logLevel.capture().revision === savedDraft.revision,
    );
  }

  function recordGeneralFailure(
    setting: GeneralSettingKey,
    revision: number,
    value: GeneralSettingFailure["value"],
    phase: GeneralFailurePhase,
    currentRevision: number,
  ) {
    if (revision !== currentRevision) return false;
    setGeneralFailures((previous) => ({
      ...previous,
      [setting]: { revision, value, phase },
    }));
    return true;
  }

  function clearGeneralFailure(setting: GeneralSettingKey) {
    setGeneralFailures((previous) => {
      if (!previous[setting]) return previous;
      const next = { ...previous };
      delete next[setting];
      return next;
    });
  }

  function generalFailurePresentations(): SettingsGeneralFailureModel[] {
    return (["publicationFormat", "logLevel"] as const).flatMap((setting) => {
      const failure = generalFailures[setting];
      if (!failure) return [];
      const attempt: SettingsGeneralFailureModel["attempt"] =
        setting === "publicationFormat"
          ? {
              setting,
              value: failure.value as UpdateSettingsBodyPublicationFormat,
            }
          : { setting, value: failure.value };
      return [
        {
          phase: failure.phase,
          attempt,
          disabled: effectiveBusy,
          onAction: () => retryGeneralFailure(setting),
        },
      ];
    });
  }

  function retryGeneralFailure(setting: GeneralSettingKey) {
    const failure = generalFailures[setting];
    if (!failure) return;
    const currentRevision = () => {
      switch (setting) {
        case "publicationFormat":
          return publicationFormat.capture().revision;
        case "logLevel":
          return logLevel.capture().revision;
      }
    };
    if (currentRevision() !== failure.revision) {
      clearGeneralFailure(setting);
      return;
    }
    if (failure.phase === "write") {
      switch (setting) {
        case "publicationFormat":
          savePublicationFormat(
            failure.value as UpdateSettingsBodyPublicationFormat,
          );
          return;
        case "logLevel":
          saveLogLevel(failure.value as UpdateLogLevelBodyLevel);
          return;
      }
    }

    const generation = mountGeneration.current;
    generalPending.current += 1;
    if (mountedRef.current) setGeneralPendingCount(generalPending.current);
    const request = generalSettingsQueue.then(async () => {
      if (
        !mountedRef.current ||
        mountGeneration.current !== generation ||
        currentRevision() !== failure.revision
      )
        return;
      setError("");
      setNotice(null);
      try {
        const fresh = await refreshState();
        if (!mountedRef.current || mountGeneration.current !== generation)
          return;
        switch (setting) {
          case "publicationFormat": {
            const confirmed =
              fresh.settings.publication_format === "source"
                ? "source"
                : fresh.settings.publication_format === "m4a"
                  ? "m4a"
                  : "mka";
            if (confirmed !== failure.value)
              throw new SettingsLocalizedError(
                settingsNotice("serverDidNotConfirmFormat", {
                  value: String(failure.value),
                  confirmed,
                }),
              );
            confirmedPublicationFormat.current = confirmed;
            publicationFormat.acknowledge(confirmed, failure.revision);
            break;
          }
          case "logLevel":
            logLevel.acknowledge(
              fresh.settings.log_level as UpdateLogLevelBodyLevel,
              failure.revision,
            );
            break;
        }
        if (
          mountedRef.current &&
          mountGeneration.current === generation &&
          currentRevision() === failure.revision
        ) {
          setGeneralFailures((previous) => {
            if (previous[setting]?.revision !== failure.revision)
              return previous;
            const next = { ...previous };
            delete next[setting];
            return next;
          });
          setNotice(settingsNotice("settingConfirmed"));
        }
      } catch (reason) {
        if (
          mountedRef.current &&
          mountGeneration.current === generation &&
          currentRevision() === failure.revision
        )
          setError(
            settingsNotice("settingsAcceptedRefreshFailed", {
              detail: message(reason),
            }),
          );
      }
    });
    const settled = request.finally(() => {
      generalPending.current -= 1;
      if (mountedRef.current && mountGeneration.current === generation)
        setGeneralPendingCount(generalPending.current);
    });
    generalSettingsQueue = settled.then(
      () => undefined,
      () => undefined,
    );
  }

  function requestOutputApproval() {
    const draft = outputDirectory.capture();
    if (draft.value === undefined) return;
    setError("");
    issueReview(
      { kind: "outputReset", revision: draft.revision, value: draft.value },
      (receipt) => ({ kind: "outputReset", receipt }),
    );
  }

  async function confirmOutputDirectory(
    approval: Extract<ReviewApproval, { kind: "outputReset" }>,
    receipt: object,
  ) {
    if (isEffectivelyBusy() || !reviewApprovals.has(receipt)) return;
    const savedDraft = outputDirectory.capture();
    if (
      savedDraft.revision !== approval.revision ||
      savedDraft.value !== approval.value
    ) {
      reviewApprovals.delete(receipt);
      publishReviewEvent({ type: "invalidate", kind: "outputReset" });
      return;
    }
    if (
      "outputDirectory" in conflictValues &&
      !Object.hasOwn(authorizedConflictExpected.current, "outputDirectory")
    ) {
      const current = state?.settings.output_directory;
      if (current !== undefined)
        confirmConflictingSave("outputDirectory", current, () => {
          void confirmOutputDirectory(approval, receipt);
        });
      return;
    }
    const output = approval.value;
    // This approval belongs to this attempt, even if the running-work check blocks it.
    const expectedOutput = expectedForSave(
      "outputDirectory",
      savedDraft.baseline ?? state?.settings.output_directory ?? "",
    );
    outputDirectory.beginSave(savedDraft.revision);
    setBusy(true);
    publishReviewEvent({ type: "feedback", receipt });
    setNotice(null);
    try {
      if (await readRunningOperations()) {
        publishReviewEvent({
          type: "feedback",
          receipt,
          feedback: { kind: "running" },
        });
        return;
      }
      await acceptSettingsWrite(
        await updateSettings({
          output_directory: output,
          expected: {
            output_directory: expectedOutput,
          } satisfies UpdateSettingsExpectedBody,
        }),
        204,
      );
      try {
        await refreshState((fresh) =>
          outputDirectory.acknowledge(
            fresh.settings.output_directory,
            savedDraft.revision,
          ),
        );
      } catch (reason) {
        throw new SettingsLocalizedError(
          settingsNotice("outputDirectoryAcceptedRefreshFailed", {
            detail: message(reason),
          }),
        );
      }
      setNotice(settingsNotice("outputDirectoryChanged"));
      reviewApprovals.delete(receipt);
      publishReviewEvent({ type: "invalidate", kind: "outputReset" });
    } catch (reason) {
      publishReviewEvent({
        type: "feedback",
        receipt,
        feedback: message(reason),
      });
    } finally {
      outputDirectory.endSave(savedDraft.revision);
      setBusy(false);
    }
  }

  async function writeAcoustIDApplicationKey(
    write: () => Promise<void>,
    success: "acoustIdSaved" | "acoustIdDeleted",
  ) {
    if (isEffectivelyBusy()) return false;
    setBusy(true);
    setError("");
    setNotice(null);
    try {
      await write();
    } catch (reason) {
      setError(message(reason));
      setBusy(false);
      return false;
    }
    // The key has been accepted even if refreshing the saved status fails.
    // Keep controls busy through that refresh, but let the UI clear the draft.
    void refreshState()
      .then(() => setNotice(settingsNotice(success)))
      .catch((reason) => setError(message(reason)))
      .finally(() => setBusy(false));
    return true;
  }

  function saveAcoustIDApplicationKey(key: string) {
    if (key.length === 0) return false;
    return writeAcoustIDApplicationKey(async () => {
      settingsSuccessful(await setAcoustidApplicationKey({ key }), 204);
    }, "acoustIdSaved");
  }

  function deleteAcoustIDApplicationKey() {
    return writeAcoustIDApplicationKey(async () => {
      settingsSuccessful(await deleteAcoustidApplicationKey(), 204);
    }, "acoustIdDeleted");
  }

  function validConcurrency(value: string) {
    const trimmed = value.trim();
    return (
      /^[1-9]\d*$/.test(trimmed) && Number(trimmed) <= backgroundLoadMaxWorkers
    );
  }

  function saveMusicBrainzMode(mode: UpdateMusicBrainzBodyMode) {
    setAuthEnabledDraft(undefined);
    setAuthUsername("");
    setAuthPassword("");
    authIdentity.current = undefined;
    const before = musicBrainz.snapshot();
    const beforeValue = before.value;
    const beforeBaseline = before.baseline;
    if (!beforeValue || !beforeBaseline) return;
    if (
      mode === beforeBaseline.mode &&
      beforeValue.baseURL === beforeBaseline.baseURL
    )
      addressIdentity.current = undefined;
    else if (addressIdentity.current === undefined)
      addressIdentity.current =
        state?.settings.musicbrainz_config_identity ?? null;
    if (mode === beforeBaseline.mode) {
      musicBrainz.update({ ...beforeValue, mode });
      return;
    }
    musicBrainz.update({ ...beforeValue, mode });
    if (
      mode === "self-hosted" &&
      !normalizeMusicBrainzBaseURL(beforeBaseline.baseURL)
    )
      return;
    const currentSettings = state?.settings;
    if (!currentSettings) return;
    const currentValue: MusicBrainzSavedSnapshot =
      musicBrainzSavedSnapshot(currentSettings);
    if (
      "musicBrainz" in conflictValues &&
      !Object.hasOwn(authorizedConflictExpected.current, "musicBrainz")
    ) {
      confirmConflictingSave("musicBrainz", currentValue, () => {
        saveMusicBrainzMode(mode);
      });
      return;
    }
    const savedDraft = musicBrainz.capture();
    const submittedBaseURL = mode === "public" ? "" : beforeBaseline.baseURL;
    const replacingConflict = Object.hasOwn(
      authorizedConflictExpected.current,
      "musicBrainz",
    );
    const replacement = expectedForSave("musicBrainz", currentValue);
    const expected: UpdateMusicBrainzExpectedBody = {
      mode: replacingConflict ? replacement.mode : beforeBaseline.mode,
      base_url: replacingConflict
        ? replacement.baseURL
        : beforeBaseline.baseURL,
    };
    const identity = (
      currentSettings as typeof currentSettings & {
        musicbrainz_config_identity?: string;
      }
    ).musicbrainz_config_identity;
    if (identity !== undefined)
      Object.assign(expected, { configuration_identity: identity });
    void mutate(
      () =>
        updateMusicbrainzSettings({
          mode,
          base_url: submittedBaseURL,
          expected,
        }),
      204,
      settingsNotice("musicBrainzSaved"),
      musicBrainz.capture,
      (fresh) => {
        musicBrainz.acknowledgeField(
          "mode",
          mode,
          fresh.settings.musicbrainz_mode === "self-hosted"
            ? "self-hosted"
            : "public",
        );
        musicBrainz.acknowledgeField(
          "baseURL",
          beforeValue.baseURL,
          fresh.settings.musicbrainz_base_url,
          beforeValue.baseURL !== beforeBaseline.baseURL,
        );
      },
      musicBrainz.beginSave,
      musicBrainz.endSave,
      savedDraft,
    );
  }

  function saveMusicBrainzThrottle(enabled: boolean) {
    const before = musicBrainz.snapshot();
    if (!before.value || !before.baseline) return;
    if (
      enabled === before.baseline.selfHostedThrottle ||
      before.baseline.mode !== "self-hosted"
    ) {
      musicBrainz.update({ ...before.value, selfHostedThrottle: enabled });
      return;
    }
    musicBrainz.update({ ...before.value, selfHostedThrottle: enabled });
    const saved = state?.settings;
    if (!saved) return;
    if (
      "musicBrainz" in conflictValues &&
      !Object.hasOwn(authorizedConflictExpected.current, "musicBrainz")
    ) {
      confirmConflictingSave(
        "musicBrainz",
        musicBrainzSavedSnapshot(saved),
        () => saveMusicBrainzThrottle(enabled),
      );
      return;
    }
    const savedDraft = musicBrainz.capture();
    const replacingConflict = Object.hasOwn(
      authorizedConflictExpected.current,
      "musicBrainz",
    );
    const replacement = expectedForSave(
      "musicBrainz",
      musicBrainzSavedSnapshot(saved),
    );
    const expected: UpdateMusicBrainzExpectedBody = {
      self_hosted_throttle: replacingConflict
        ? replacement.throttle
        : before.baseline.selfHostedThrottle,
    };
    void mutate(
      () =>
        updateMusicbrainzSettings({ self_hosted_throttle: enabled, expected }),
      204,
      settingsNotice("musicBrainzThrottleSaved"),
      musicBrainz.capture,
      (fresh) =>
        musicBrainz.acknowledgeField(
          "selfHostedThrottle",
          enabled,
          fresh.settings.musicbrainz_self_hosted_throttle,
        ),
      musicBrainz.beginSave,
      musicBrainz.endSave,
      savedDraft,
    );
  }

  async function checkMusicBrainz(): Promise<SettingsSaveOutcome> {
    const savedDraft = musicBrainz.capture();
    const payload = savedDraft.value;
    const baseline = savedDraft.baseline;
    if (!payload || !baseline)
      return { status: "failed", group: "musicBrainz" };
    const authSettings = state?.settings as
      | {
          musicbrainz_basic_auth_configured?: boolean;
          musicbrainz_config_identity?: string;
        }
      | undefined;
    const delay = Number(payload.selfHostedDelaySeconds);
    const delayIsValid =
      payload.selfHostedDelaySeconds.trim() !== "" &&
      Number.isFinite(delay) &&
      delay >= 0 &&
      delay <= 60;
    const targetChanged =
      payload.mode !== baseline.mode ||
      (payload.mode === "self-hosted" && payload.baseURL !== baseline.baseURL);
    const savedAuth =
      !targetChanged &&
      Boolean(authSettings?.musicbrainz_basic_auth_configured);
    const enabled = authEnabledDraft ?? savedAuth;
    const authChanged =
      payload.mode === "self-hosted" &&
      (authEnabledDraft !== undefined ||
        authUsername.length > 0 ||
        authPassword.length > 0);
    const discardConflictingAuth = () => {
      setAuthUsername("");
      setAuthPassword("");
      setAuthEnabledDraft(undefined);
      authIdentity.current = undefined;
      setAuthConflict(true);
    };
    if (
      authChanged &&
      authIdentity.current !== undefined &&
      authIdentity.current !== authSettings?.musicbrainz_config_identity
    ) {
      discardConflictingAuth();
      return { status: "conflict", group: "musicBrainz" };
    }
    if (authChanged && enabled && (!authUsername.trim() || !authPassword)) {
      return { status: "invalid", group: "musicBrainz" };
    }
    const delayChanged =
      payload.mode === "self-hosted" &&
      payload.selfHostedDelaySeconds !== baseline.selfHostedDelaySeconds;
    const intervalChanged =
      payload.metadataInterval !== baseline.metadataInterval;
    const interval = Number(payload.metadataInterval);
    if (
      intervalChanged &&
      (!/^\d+$/.test(payload.metadataInterval) ||
        !Number.isSafeInteger(interval) ||
        interval < 24 ||
        interval > 2562047)
    ) {
      return { status: "invalid", group: "musicBrainz" };
    }
    const throttleChanged =
      payload.mode === "self-hosted" &&
      payload.selfHostedThrottle !== baseline.selfHostedThrottle;
    if (
      payload.mode === "self-hosted" &&
      targetChanged &&
      !normalizeMusicBrainzBaseURL(payload.baseURL)
    ) {
      setError(settingsNotice("invalidMusicBrainzUrl"));
      return {
        status: "invalid",
        group: "musicBrainz",
        validSavedTarget: false,
        confirmationRead: false,
        message: settingsNotice("invalidMusicBrainzUrl"),
      };
    }
    if (payload.mode === "self-hosted" && delayChanged && !delayIsValid) {
      setError(settingsNotice("invalidMusicBrainzDelay"));
      return {
        status: "invalid",
        group: "musicBrainz",
        validSavedTarget: false,
        confirmationRead: false,
        message: settingsNotice("invalidMusicBrainzDelay"),
      };
    }
    const identityConflict =
      targetChanged &&
      addressIdentity.current !== undefined &&
      addressIdentity.current !== authSettings?.musicbrainz_config_identity;
    if (
      (targetChanged ||
        delayChanged ||
        throttleChanged ||
        authChanged ||
        intervalChanged) &&
      ("musicBrainz" in conflictValues || identityConflict) &&
      !Object.hasOwn(authorizedConflictExpected.current, "musicBrainz")
    ) {
      const saved = state?.settings;
      if (saved) {
        const currentValue = musicBrainzSavedSnapshot(saved);
        const onConfirm = () => {
          if (!authChanged)
            addressIdentity.current = saved.musicbrainz_config_identity;
          void checkMusicBrainz();
        };
        if (identityConflict)
          requestConflictApproval({
            group: "musicBrainz",
            currentValue,
            onConfirm,
          });
        else confirmConflictingSave("musicBrainz", currentValue, onConfirm);
      }
      return {
        status: "confirmation_pending",
        group: "musicBrainz",
        validSavedTarget: false,
        confirmationRead: false,
      };
    }
    setError("");
    setNotice(null);
    const shouldSaveDraft =
      targetChanged ||
      delayChanged ||
      throttleChanged ||
      authChanged ||
      intervalChanged;
    let targetAccepted = false;
    let targetConfirmed = !shouldSaveDraft;
    let checkIdentity: string | undefined;
    if (shouldSaveDraft) {
      musicBrainz.beginSave(savedDraft.revision);
      setBusy(true);
    }
    try {
      if (shouldSaveDraft) {
        const expected: UpdateMusicBrainzExpectedBody = {};
        const replacingConflict = Object.hasOwn(
          authorizedConflictExpected.current,
          "musicBrainz",
        );
        const currentSettings = state?.settings;
        const fallbackSnapshot: MusicBrainzSavedSnapshot = currentSettings
          ? musicBrainzSavedSnapshot(currentSettings)
          : {
              mode: baseline.mode,
              baseURL: baseline.baseURL,
              delay: Number(baseline.selfHostedDelaySeconds),
              throttle: baseline.selfHostedThrottle,
              metadataInterval: Number(baseline.metadataInterval),
            };
        const replacement = expectedForSave("musicBrainz", fallbackSnapshot);
        const body: {
          mode?: UpdateMusicBrainzBodyMode;
          base_url?: string;
          self_hosted_delay_seconds?: number;
          self_hosted_throttle?: boolean;
          metadata_ttl_hours?: number;
          expected: UpdateMusicBrainzExpectedBody;
          basic_auth?:
            | { username: string; password: string }
            | { clear: boolean };
        } = { expected };
        const submittedBaseURL =
          payload.mode === "public" ? "" : payload.baseURL;
        if (targetChanged) {
          body.mode = payload.mode;
          body.base_url = submittedBaseURL;
          expected.mode = replacingConflict ? replacement.mode : baseline.mode;
          expected.base_url = replacingConflict
            ? replacement.baseURL
            : baseline.baseURL;
        }
        if (authChanged) {
          body.basic_auth = enabled
            ? { username: authUsername, password: authPassword }
            : { clear: true };
        }
        if (authChanged || targetChanged) {
          const identity =
            (targetChanged ? addressIdentity.current : authIdentity.current) ??
            authSettings?.musicbrainz_config_identity;
          if (identity !== undefined)
            Object.assign(expected, { configuration_identity: identity });
        }
        if (delayChanged) {
          body.self_hosted_delay_seconds = delay;
          expected.self_hosted_delay_seconds = replacingConflict
            ? replacement.delay
            : Number(baseline.selfHostedDelaySeconds);
        }
        if (throttleChanged) {
          body.self_hosted_throttle = payload.selfHostedThrottle;
          expected.self_hosted_throttle = replacingConflict
            ? replacement.throttle
            : baseline.selfHostedThrottle;
        }
        if (intervalChanged) {
          body.metadata_ttl_hours = interval;
          Object.assign(expected, {
            metadata_ttl_hours: replacingConflict
              ? replacement.metadataInterval
              : Number(baseline.metadataInterval),
          });
        }
        const saved = await updateMusicbrainzSettings(body);
        await acceptSettingsWrite(saved, 204);
        checkIdentity =
          saved.headers.get("X-MusicBrainz-Configuration-Identity") ||
          undefined;
        if (authChanged) {
          setAuthUsername("");
          setAuthPassword("");
          setAuthEnabledDraft(undefined);
          authIdentity.current = undefined;
        }
        targetAccepted = true;
        try {
          await refreshState((fresh) => {
            const freshMode =
              fresh.settings.musicbrainz_mode === "self-hosted"
                ? "self-hosted"
                : "public";
            if (
              (targetChanged &&
                (freshMode !== payload.mode ||
                  fresh.settings.musicbrainz_base_url !== submittedBaseURL)) ||
              (delayChanged &&
                fresh.settings.musicbrainz_self_hosted_delay_seconds !==
                  delay) ||
              (throttleChanged &&
                fresh.settings.musicbrainz_self_hosted_throttle !==
                  payload.selfHostedThrottle) ||
              (intervalChanged &&
                fresh.settings.musicbrainz_metadata_ttl_hours !== interval)
            )
              throw new SettingsLocalizedError(
                settingsNotice("serverDidNotConfirmMusicBrainz"),
              );
            if (targetChanged) {
              musicBrainz.acknowledgeField(
                "mode",
                payload.mode,
                fresh.settings.musicbrainz_mode === "self-hosted"
                  ? "self-hosted"
                  : "public",
              );
              musicBrainz.acknowledgeField(
                "baseURL",
                payload.baseURL,
                fresh.settings.musicbrainz_base_url,
                payload.mode === "public" &&
                  payload.baseURL !== baseline.baseURL,
              );
            }
            if (delayChanged)
              musicBrainz.acknowledgeField(
                "selfHostedDelaySeconds",
                payload.selfHostedDelaySeconds,
                String(fresh.settings.musicbrainz_self_hosted_delay_seconds),
              );
            if (throttleChanged)
              musicBrainz.acknowledgeField(
                "selfHostedThrottle",
                payload.selfHostedThrottle,
                fresh.settings.musicbrainz_self_hosted_throttle,
              );
            if (intervalChanged)
              musicBrainz.acknowledgeField(
                "metadataInterval",
                payload.metadataInterval,
                String(fresh.settings.musicbrainz_metadata_ttl_hours),
              );
          });
          targetConfirmed = true;
          if (targetChanged) addressIdentity.current = undefined;
        } catch (reason) {
          throw new SettingsLocalizedError(
            settingsNotice("musicBrainzAcceptedRefreshFailed", {
              detail: message(reason),
            }),
          );
        }
        if (!checkIdentity)
          throw new SettingsLocalizedError(
            settingsNotice("musicBrainzIdentityMissing"),
          );
      }
      const checked = settingsSuccessful(
        await checkSettingsMusicbrainz(
          checkIdentity ? { configuration_identity: checkIdentity } : undefined,
        ),
        200,
      );
      try {
        const fresh = await refreshState();
        if (
          checked.data.success &&
          checkIdentity &&
          (fresh.settings.musicbrainz_config_identity !== checkIdentity ||
            !fresh.settings.musicbrainz_verified_at)
        )
          throw new SettingsLocalizedError(
            settingsNotice("serverDidNotConfirmMusicBrainz"),
          );
      } catch (reason) {
        throw new SettingsLocalizedError(
          settingsNotice("musicBrainzSavedRefreshFailed", {
            detail: message(reason),
          }),
        );
      }
      if (!checked.data.success) {
        const failure: SettingsFeedback =
          checked.data.error || settingsNotice("musicBrainzUnavailable");
        setError(failure);
        return {
          status: "invalid",
          group: "musicBrainz",
          validSavedTarget: false,
          confirmationRead: targetConfirmed,
          message: failure,
        };
      }
      const currentMusicDraft = musicBrainz.capture();
      if (
        currentMusicDraft.value &&
        currentMusicDraft.baseline &&
        !sameMusicBrainz(currentMusicDraft.value, currentMusicDraft.baseline)
      ) {
        const failure = settingsNotice("unsavedMusicBrainzMode");
        setError(failure);
        return {
          status: "invalid",
          group: "musicBrainz",
          validSavedTarget: true,
          confirmationRead: targetConfirmed,
          message: failure,
        };
      }
      setNotice(settingsNotice("musicBrainzChecked"));
      return {
        status: "saved",
        group: "musicBrainz",
        validSavedTarget: true,
        confirmationRead: targetConfirmed,
      };
    } catch (reason) {
      const authConflictDetected =
        reason instanceof SettingsConflictError && authChanged;
      if (authConflictDetected) discardConflictingAuth();
      setError(authConflictDetected ? "" : message(reason));
      return {
        status:
          reason instanceof SettingsConflictError
            ? "conflict"
            : reason instanceof SettingsValidationError
              ? "invalid"
              : targetAccepted && !targetConfirmed
                ? "uncertain"
                : "failed",
        group: "musicBrainz",
        validSavedTarget: false,
        confirmationRead: targetConfirmed,
        message: message(reason),
      };
    } finally {
      if (shouldSaveDraft) {
        musicBrainz.endSave(savedDraft.revision);
        setBusy(false);
      }
    }
  }

  async function saveEligibleTextDrafts(
    attemptId: number,
  ): Promise<SettingsSaveOutcome> {
    if (isEffectivelyBusy())
      return {
        status: "failed",
        group: "all",
        message: settingsNotice("waitForRequest"),
      };
    if (outputDirectory.dirty) {
      requestOutputApproval();
      return { status: "confirmation_pending", group: "outputDirectory" };
    }
    if (
      moveDirectoryBaseline.current !== undefined &&
      moveDirectoryRef.current !== moveDirectoryBaseline.current
    ) {
      return preflightMove(attemptId);
    }

    const textSaves: Array<[boolean, () => Promise<SettingsSaveOutcome>]> = [
      [sourceFileConcurrency.dirty, saveConcurrency],
      [backgroundLoadDraft.dirty, () => saveBackgroundLoad(attemptId)],
      [matchingThreshold.dirty, saveMatchingThreshold],
      [publicationPathTemplate.dirty, savePublicationTemplate],
      [workDirectory.dirty, saveWorkDirectory],
    ];
    for (const [dirty, save] of textSaves) {
      if (!dirty) continue;
      const outcome = await save();
      if (outcome.status !== "saved") return outcome;
      const currentDraft =
        outcome.group === "concurrency"
          ? sourceFileConcurrency.capture()
          : outcome.group === "matchingThreshold"
            ? matchingThreshold.capture()
            : outcome.group === "publicationTemplate"
              ? publicationPathTemplate.capture()
              : workDirectory.capture();
      const currentLoad = backgroundLoadDraft.capture();
      const draftStillDirty =
        outcome.group === "backgroundLoad"
          ? currentLoad.value !== undefined &&
            currentLoad.baseline !== undefined &&
            !backgroundLoadValuesEqual(currentLoad.value, currentLoad.baseline)
          : currentDraft.value !== undefined &&
            currentDraft.baseline !== undefined &&
            currentDraft.value !== currentDraft.baseline;
      if (draftStillDirty)
        return {
          status: "failed",
          group: outcome.group,
          message: settingsNotice("newChangesWhileSaving"),
        };
    }

    for (const code of searchCatalogs) {
      if (!intervals[code].dirty) continue;
      const outcome = await saveSearchInterval(code, attemptId);
      if (outcome.status !== "saved") return outcome;
    }
    if (authEnabledDraft !== undefined || authUsername || authPassword)
      return { status: "invalid", group: "musicBrainz" };
    if (musicBrainz.dirty) return checkMusicBrainz();
    return { status: "saved", group: "all" };
  }

  function keepNavigationDraft() {
    const storage = getSettingsDraftStorage();
    const persisted = writeSettingsDraft(
      storage,
      currentSettingsDraftSnapshot(),
    );
    if (!persisted) setDraftStorageWarning(true);
    return persisted;
  }

  function discardNavigationDraft() {
    const storage = getSettingsDraftStorage();
    if (writeSettingsDraft(storage, null)) return true;
    writeSettingsDraft(storage, currentSettingsDraftSnapshot());
    setDraftStorageWarning(true);
    return false;
  }

  function endInstallReview() {
    installSessionRevision.current += 1;
    installRequestRevision.current += 1;
    installPendingRequest.current = 0;
    installStartRevision.current += 1;
    setBusy(false);
    publishReviewEvent({ type: "invalidate", kind: "install" });
  }
  function endMoveReview() {
    moveSessionRevision.current += 1;
    invalidateMovePlan();
    moveStartRevision.current += 1;
    setMoveFailure("");
    setBusy(false);
  }
  const loadCatalogNow = () => {
    void requestCatalog();
  };
  async function preflightInstall(kind: Kind) {
    const release = selectedRelease[kind];
    if (!release) {
      setError(settingsNotice("installVersionRequired"));
      return;
    }
    const sessionRevision = ++installSessionRevision.current;
    const requestRevision = ++installRequestRevision.current;
    installPendingRequest.current = requestRevision;
    setError("");
    setBusy(true);
    try {
      const plan = await preflightManagedToolInstall(
        kind,
        release,
        settingsHttpError,
      );
      if (
        sessionRevision !== installSessionRevision.current ||
        requestRevision !== installRequestRevision.current
      )
        return;
      if (plan.conflicts?.length)
        issueReview(
          {
            kind: "install",
            preflight: { plan, sessionRevision, requestRevision },
          },
          (receipt) => ({
            kind: "install",
            receipt,
            preflight: {
              release,
              targets: [...(plan.targets || [])],
              conflicts: [...(plan.conflicts || [])],
            },
          }),
        );
      else await startInstall(plan, [], sessionRevision);
    } catch (reason) {
      if (
        sessionRevision === installSessionRevision.current &&
        requestRevision === installRequestRevision.current
      )
        setError(message(reason));
    } finally {
      if (installPendingRequest.current === requestRevision) {
        installPendingRequest.current = 0;
        setBusy(false);
      }
    }
  }
  async function startInstall(
    plan: InstallPreflightBody,
    confirmed: string[],
    sessionRevision?: number,
  ) {
    const startRevision = ++installStartRevision.current;
    const started = await startManagedToolInstall(
      plan,
      confirmed,
      settingsHttpError,
    );
    setOperations((previous) => [
      ...previous.filter((item) => item.id !== started.id),
      started,
    ]);
    if (
      sessionRevision !== undefined &&
      (sessionRevision !== installSessionRevision.current ||
        startRevision !== installStartRevision.current)
    )
      return;
    endInstallReview();
  }
  async function confirmInstall(approval: InstallPlan, receipt: object) {
    const { plan, sessionRevision, requestRevision } = approval;
    if (
      isEffectivelyBusy() ||
      sessionRevision !== installSessionRevision.current ||
      requestRevision !== installRequestRevision.current
    )
      return;
    const startRevision = ++installStartRevision.current;
    setBusy(true);
    publishReviewEvent({ type: "feedback", receipt });
    try {
      const started = await startManagedToolInstall(
        plan,
        [...(plan.conflicts || [])],
        settingsHttpError,
      );
      setOperations((previous) => [
        ...previous.filter((item) => item.id !== started.id),
        started,
      ]);
      if (
        sessionRevision !== installSessionRevision.current ||
        startRevision !== installStartRevision.current
      )
        return;
      reviewApprovals.delete(receipt);
      endInstallReview();
    } catch (reason) {
      if (
        sessionRevision === installSessionRevision.current &&
        startRevision === installStartRevision.current
      )
        publishReviewEvent({
          type: "feedback",
          receipt,
          feedback: message(reason),
        });
    } finally {
      if (
        sessionRevision === installSessionRevision.current &&
        startRevision === installStartRevision.current
      )
        setBusy(false);
    }
  }
  async function activate(item: InstallationResponse, kind: Kind) {
    setBusy(true);
    setError("");
    setNotice(null);
    try {
      settingsSuccessful(
        await activateToolInstallation(item.id, { package_kind: kind }),
        204,
      );
      await Promise.all([refreshState(), refreshInstallations()]);
      setNotice(
        settingsNotice("activatedVersion", { kind, version: item.version }),
      );
    } catch (reason) {
      setError(message(reason));
    } finally {
      setBusy(false);
    }
  }
  async function remove(item: InstallationResponse, kind: Kind) {
    if (
      item.active ||
      operations.some(
        (operation) =>
          operation.target_installation_id === item.id &&
          activeOperation(operation),
      )
    ) {
      setError(settingsNotice("cannotRemoveActive"));
      return;
    }
    setBusy(true);
    setError("");
    setNotice(null);
    try {
      settingsSuccessful(
        await deleteToolInstallation(item.id, { package_kind: kind }),
        204,
      );
      await Promise.all([refreshState(), refreshInstallations()]);
      setNotice(
        settingsNotice("removedVersion", { kind, version: item.version }),
      );
    } catch (reason) {
      setError(message(reason));
    } finally {
      setBusy(false);
    }
  }
  async function preflightMove(
    attemptId?: number,
  ): Promise<SettingsSaveOutcome> {
    const group = "toolsDirectory";
    if (!platformReady || isEffectivelyBusy()) {
      return {
        status: "failed",
        group,
        message: settingsNotice("waitForRequest"),
      };
    }
    if (
      "toolsDirectory" in conflictValues &&
      !Object.hasOwn(authorizedConflictExpected.current, "toolsDirectory")
    ) {
      const current = state?.settings.tools_directory;
      if (current !== undefined)
        confirmConflictingSave("toolsDirectory", current, () => {
          void preflightMove(attemptId).then((outcome) => {
            if (attemptId !== undefined) publishGuardedSave(attemptId, outcome);
          });
        });
      return { status: "confirmation_pending", group };
    }
    const directory = moveDirectoryRef.current;
    const removeOldFiles = removeOldRef.current;
    const inputRevision = moveInputRevision.current;
    const sessionRevision = moveSessionRevision.current;
    const requestRevision = ++moveRequestRevision.current;
    const originHash = window.location.hash;
    const ownsReview = () =>
      mountedRef.current &&
      requestRevision === moveRequestRevision.current &&
      inputRevision === moveInputRevision.current &&
      sessionRevision === moveSessionRevision.current &&
      (attemptId !== undefined
        ? latestNavigationAttempt.current === attemptId
        : latestNavigationAttempt.current === undefined &&
          window.location.hash === originHash);
    movePendingRequest.current = requestRevision;
    const sourceDirectory = state?.settings.tools_directory || "";
    setBusy(true);
    setError("");
    setMoveFailure("");
    try {
      const preflight = await preflightToolsRootMove({
        expected_tools_directory: expectedForSave(
          "toolsDirectory",
          moveDirectoryBaseline.current ?? sourceDirectory,
        ),
        new_tools_directory: directory,
        remove_old_files: removeOldFiles,
      });
      if (!ownsReview()) return { status: "failed", group };
      const response = await acceptSettingsWrite(preflight, 200);
      if (!ownsReview()) return { status: "failed", group };
      const plan: MovePlan = {
        attemptId,
        directory,
        removeOld: removeOldFiles,
        sourceDirectory,
        inputRevision,
        sessionRevision,
        requestRevision,
        plan: {
          ...response.data,
          conflicts: [...(response.data.conflicts || [])],
        },
      };
      issueReview({ kind: "move", preflight: plan }, (receipt) => ({
        kind: "move",
        receipt,
        preflight: {
          sourceDirectory: plan.sourceDirectory,
          destinationDirectory: plan.directory,
          removeOld: plan.removeOld,
          managedCount: plan.plan.managed_file_count,
          conflicts: [...(plan.plan.conflicts || [])],
        },
      }));
      return { status: "confirmation_pending", group };
    } catch (reason) {
      if (!ownsReview()) return { status: "failed", group };
      const detail = message(reason);
      if (reason instanceof SettingsConflictError) invalidateMovePlan();
      if (attemptId === undefined) setMoveFailure(detail);
      return {
        status: reason instanceof SettingsConflictError ? "conflict" : "failed",
        group,
        message: detail,
      };
    } finally {
      if (movePendingRequest.current === requestRevision) {
        movePendingRequest.current = 0;
        setBusy(false);
      }
    }
  }
  async function confirmMove(movePlan: MovePlan, receipt: object) {
    if (!platformReady || isEffectivelyBusy()) return;
    reviewApprovals.delete(receipt);
    if (
      movePlan.sourceDirectory !== state?.settings.tools_directory ||
      movePlan.inputRevision !== moveInputRevision.current ||
      movePlan.sessionRevision !== moveSessionRevision.current ||
      movePlan.requestRevision !== moveRequestRevision.current ||
      movePlan.directory !== moveDirectoryRef.current ||
      movePlan.removeOld !== removeOldRef.current
    ) {
      invalidateMovePlan();
      return;
    }
    const confirmedPlan = movePlan;
    const sessionRevision = moveSessionRevision.current;
    const startRevision = ++moveStartRevision.current;
    setBusy(true);
    setMoveFailure("");
    try {
      const response = settingsSuccessful(
        await startToolsRootMove({
          preflight_token: confirmedPlan.plan.preflight_token,
          confirmed_conflicts: [...(confirmedPlan.plan.conflicts || [])],
        }),
        200,
      );
      admittedMoves.current.set(response.data.id, {
        directory: confirmedPlan.directory,
        inputRevision: confirmedPlan.inputRevision,
      });
      setOperations((previous) => [
        ...previous.filter((item) => item.id !== response.data.id),
        response.data,
      ]);
      if (response.data.state === "succeeded") void onOperation(response.data);
      if (
        sessionRevision !== moveSessionRevision.current ||
        startRevision !== moveStartRevision.current
      )
        return;
      endMoveReview();
    } catch (reason) {
      if (
        sessionRevision === moveSessionRevision.current &&
        startRevision === moveStartRevision.current
      ) {
        invalidateMovePlan();
        const detail = message(reason);
        if (confirmedPlan.attemptId !== undefined) {
          publishGuardedSave(confirmedPlan.attemptId, {
            status: "failed",
            message: detail,
          });
        } else {
          setMoveFailure(detail);
        }
      }
    } finally {
      if (
        sessionRevision === moveSessionRevision.current &&
        startRevision === moveStartRevision.current
      )
        setBusy(false);
    }
  }
  const onOperation = useCallback(
    async (snapshot: OperationResponse) => {
      setOperations((previous) =>
        previous.map((item) => (item.id === snapshot.id ? snapshot : item)),
      );
      if (snapshot.state === "succeeded") {
        try {
          const move = admittedMoves.current.get(snapshot.id);
          await Promise.all([
            refreshState((fresh) => {
              const savedDirectory = fresh.settings.tools_directory;
              if (
                move &&
                move.inputRevision === moveInputRevision.current &&
                move.directory === moveDirectoryRef.current &&
                move.directory === savedDirectory
              ) {
                setMoveDirectoryBaseline(savedDirectory);
              }
            }),
            refreshInstallations(),
          ]);
          admittedMoves.current.delete(snapshot.id);
          await refreshOperations();
        } catch (reason) {
          setError(message(reason));
        }
      } else if (snapshot.state === "failed") {
        admittedMoves.current.delete(snapshot.id);
      }
    },
    [
      refreshInstallations,
      refreshOperations,
      refreshState,
      setMoveDirectoryBaseline,
    ],
  );

  const platformReady = Boolean(
    state?.platform.supported && !state.platform.diagnostic,
  );
  const concurrencyDraft = sourceFileConcurrency.snapshot();
  const thresholdDraft = matchingThreshold.snapshot();
  const templateDraft = publicationPathTemplate.snapshot();
  const workDraft = workDirectory.snapshot();
  const outputDraft = outputDirectory.snapshot();
  const musicDraft = musicBrainz.snapshot();
  const backgroundDraft = backgroundLoadDraft.snapshot();
  const conflictValues = useMemo(() => {
    const values: Partial<Record<ConflictGroup, unknown>> = {};
    if (intervals.saved && localSearch?.expectedHours !== undefined)
      values.localSearchInterval = intervals.saved.local;
    if (intervals.saved && mbSearch?.expectedHours !== undefined)
      values.musicBrainzSearchInterval = intervals.saved.musicbrainz;
    if (
      state &&
      concurrencyDraft.value !== undefined &&
      concurrencyDraft.baseline !== undefined &&
      concurrencyDraft.value !== concurrencyDraft.baseline &&
      String(state.settings.source_file_concurrency) !==
        concurrencyDraft.baseline
    )
      values.concurrency = state.settings.source_file_concurrency;
    if (
      state &&
      thresholdDraft.value !== undefined &&
      thresholdDraft.baseline !== undefined &&
      thresholdDraft.value !== thresholdDraft.baseline &&
      formatMatchingThreshold(state.settings.matching_pair_threshold) !==
        thresholdDraft.baseline
    )
      values.matchingThreshold = state.settings.matching_pair_threshold;
    if (
      state &&
      templateDraft.value !== undefined &&
      templateDraft.baseline !== undefined &&
      templateDraft.value !== templateDraft.baseline &&
      state.settings.publication_path_template !== templateDraft.baseline
    )
      values.publicationTemplate = state.settings.publication_path_template;
    if (
      state &&
      workDraft.value !== undefined &&
      workDraft.baseline !== undefined &&
      workDraft.value !== workDraft.baseline &&
      state.settings.work_directory !== workDraft.baseline
    )
      values.workDirectory = state.settings.work_directory;
    if (
      state &&
      outputDraft.value !== undefined &&
      outputDraft.baseline !== undefined &&
      outputDraft.value !== outputDraft.baseline &&
      state.settings.output_directory !== outputDraft.baseline
    )
      values.outputDirectory = state.settings.output_directory;
    if (
      state &&
      musicDraft.value &&
      musicDraft.baseline &&
      (musicDraft.value.mode !== musicDraft.baseline.mode ||
        musicDraft.value.baseURL !== musicDraft.baseline.baseURL ||
        musicDraft.value.selfHostedDelaySeconds !==
          musicDraft.baseline.selfHostedDelaySeconds ||
        musicDraft.value.selfHostedThrottle !==
          musicDraft.baseline.selfHostedThrottle ||
        musicDraft.value.metadataInterval !==
          musicDraft.baseline.metadataInterval) &&
      ((state.settings.musicbrainz_mode === "self-hosted"
        ? "self-hosted"
        : "public") !== musicDraft.baseline.mode ||
        state.settings.musicbrainz_base_url !== musicDraft.baseline.baseURL ||
        String(state.settings.musicbrainz_self_hosted_delay_seconds) !==
          musicDraft.baseline.selfHostedDelaySeconds ||
        state.settings.musicbrainz_self_hosted_throttle !==
          musicDraft.baseline.selfHostedThrottle ||
        String(state.settings.musicbrainz_metadata_ttl_hours) !==
          musicDraft.baseline.metadataInterval)
    ) {
      values.musicBrainz = {
        mode: state.settings.musicbrainz_mode,
        baseURL: state.settings.musicbrainz_base_url,
        delay: state.settings.musicbrainz_self_hosted_delay_seconds,
        throttle: state.settings.musicbrainz_self_hosted_throttle,
        metadataInterval: state.settings.musicbrainz_metadata_ttl_hours,
      };
    }
    if (
      backgroundLoad &&
      backgroundDraft.value &&
      backgroundDraft.baseline &&
      !backgroundLoadValuesEqual(
        backgroundDraft.value,
        backgroundDraft.baseline,
      ) &&
      !backgroundLoadValuesEqual(
        backgroundLoadValues(backgroundLoad as BackgroundLoadNumbers),
        backgroundDraft.baseline,
      )
    )
      values.backgroundLoad = backgroundLoad;
    const toolsCurrent = state?.settings.tools_directory;
    if (
      state &&
      moveDirectory !== moveDirectoryBaselineValue &&
      moveDirectoryBaselineValue !== undefined &&
      toolsCurrent !== moveDirectoryBaselineValue
    )
      values.toolsDirectory = toolsCurrent;
    return values;
  }, [
    state,
    intervals.saved,
    localSearch,
    mbSearch,
    concurrencyDraft.value,
    concurrencyDraft.baseline,
    thresholdDraft.value,
    thresholdDraft.baseline,
    templateDraft.value,
    templateDraft.baseline,
    workDraft.value,
    workDraft.baseline,
    outputDraft.value,
    outputDraft.baseline,
    musicDraft.value,
    musicDraft.baseline,
    backgroundLoad,
    backgroundDraft.value,
    backgroundDraft.baseline,
    moveDirectory,
    moveDirectoryBaselineValue,
  ]);
  function takeSavedConflict(group: ConflictGroup) {
    const current = state?.settings;
    if (!current) return;
    switch (group) {
      case "localSearchInterval":
      case "musicBrainzSearchInterval": {
        const code = group === "localSearchInterval" ? "local" : "musicbrainz";
        if (!intervals.saved) return;
        const draft = intervals[code];
        draft.update(intervals.saved[code]);
        break;
      }
      case "concurrency": {
        const value = String(current.source_file_concurrency);
        sourceFileConcurrency.update(value);
        sourceFileConcurrency.acknowledge(
          value,
          sourceFileConcurrency.capture().revision,
        );
        break;
      }
      case "matchingThreshold": {
        const value = formatMatchingThreshold(current.matching_pair_threshold);
        matchingThreshold.update(value);
        matchingThreshold.acknowledge(
          value,
          matchingThreshold.capture().revision,
        );
        break;
      }
      case "publicationTemplate":
        publicationPathTemplate.update(current.publication_path_template);
        publicationPathTemplate.acknowledge(
          current.publication_path_template,
          publicationPathTemplate.capture().revision,
        );
        break;
      case "workDirectory":
        workDirectory.update(current.work_directory);
        workDirectory.acknowledge(
          current.work_directory,
          workDirectory.capture().revision,
        );
        break;
      case "outputDirectory":
        outputDirectory.update(current.output_directory);
        outputDirectory.acknowledge(
          current.output_directory,
          outputDirectory.capture().revision,
        );
        break;
      case "musicBrainz": {
        const value = musicBrainz.snapshot().value;
        if (value)
          musicBrainz.acknowledge(
            {
              ...value,
              mode:
                current.musicbrainz_mode === "self-hosted"
                  ? "self-hosted"
                  : "public",
              baseURL: current.musicbrainz_base_url,
              selfHostedThrottle: current.musicbrainz_self_hosted_throttle,
              selfHostedDelaySeconds: String(
                current.musicbrainz_self_hosted_delay_seconds,
              ),
              metadataInterval: String(current.musicbrainz_metadata_ttl_hours),
            },
            musicBrainz.capture().revision,
          );
        break;
      }
      case "backgroundLoad": {
        const saved = backgroundLoadRef.current;
        if (saved) {
          const value = backgroundLoadValues(saved as BackgroundLoadNumbers);
          backgroundLoadDraft.update(value);
          backgroundLoadDraft.acknowledge(
            value,
            backgroundLoadDraft.capture().revision,
          );
        }
        break;
      }
      case "toolsDirectory":
        setMoveDirectoryBaseline(current.tools_directory);
        setMoveDirectoryValue(current.tools_directory);
        break;
    }
  }
  const backgroundValues =
    backgroundLoadDraft.value ??
    (backgroundLoad
      ? backgroundLoadValues(backgroundLoad as BackgroundLoadNumbers)
      : emptyBackgroundLoadValues());
  const backgroundInvalid = backgroundLoadInvalidFields(backgroundValues);
  const musicAuthSettings = state?.settings as
    | {
        musicbrainz_basic_auth_configured?: boolean;
        musicbrainz_config_identity?: string;
      }
    | undefined;
  const musicTargetUnchanged =
    musicBrainz.value?.mode === musicBrainz.baseline?.mode &&
    musicBrainz.value?.baseURL === musicBrainz.baseline?.baseURL;
  const musicAuthConfigured = Boolean(
    musicTargetUnchanged &&
      musicAuthSettings?.musicbrainz_basic_auth_configured,
  );
  const musicAuthEnabled = authEnabledDraft ?? musicAuthConfigured;
  const musicAuthIncomplete =
    musicAuthEnabled &&
    (!musicAuthConfigured ||
      authUsername.length > 0 ||
      authPassword.length > 0) &&
    (!authUsername.trim() || !authPassword);
  function rememberAuthIdentity() {
    if (authIdentity.current === undefined)
      authIdentity.current = musicAuthSettings?.musicbrainz_config_identity;
  }
  const view: SettingsScreenViewProps = {
    locale,
    reviewBusy: effectiveBusy,
    activity: [
      ...(effectiveBusy
        ? [
            {
              key: "request-in-progress",
              message: settingsNotice("requestInProgress"),
            },
          ]
        : []),
      ...(draftStorageWarning
        ? [
            {
              key: "draft-storage",
              message: settingsNotice("draftMemoryWarning"),
            },
          ]
        : []),
      ...(!initialLoadComplete && !loadError
        ? [{ key: "loading", message: settingsNotice("loadingSettings") }]
        : []),
    ],
    loadError: loadError
      ? {
          message: `${t("loadSettingsError")} ${feedbackText(loadError, locale)}`,
          retryLabel: t("retryLoading"),
          retryDisabled: effectiveBusy,
          onRetry: () => void loadScreen(),
        }
      : undefined,
    draftConflicts: Object.entries(conflictValues).map(
      ([rawGroup, currentValue]): SettingsDraftConflict => {
        const group = rawGroup as ConflictGroup;
        return {
          group,
          savedRevision: JSON.stringify(currentValue),
          savedValue:
            group === "backgroundLoad" && isBackgroundLoadSettings(currentValue)
              ? backgroundLoadConflictText(currentValue)
              : displaySettingValue(currentValue),
          generation: conflictGeneration,
          disabled: effectiveBusy,
          takeSaved: () => takeSavedConflict(group),
        };
      },
    ),
    ready:
      initialLoadComplete && state
        ? {
            health: {
              title: t("configurationHealth"),
              healthy: state.configuration_health.healthy,
              healthyText: t("healthyConfiguration"),
              unhealthyText: t("unhealthyConfiguration"),
              problems: state.configuration_health.problems ?? [],
              unavailableText: platformReady
                ? undefined
                : t("platformUnavailable"),
            },
            tabs: {
              general: {
                locale,
                format: {
                  value: publicationFormat.value ?? "mka",
                  choices: ["source", "mka", "m4a"],
                  onChange: savePublicationFormat,
                },
                concurrency: {
                  value:
                    sourceFileConcurrency.value ??
                    String(state.settings.source_file_concurrency),
                  invalid:
                    sourceFileConcurrency.value !== undefined &&
                    !validConcurrency(sourceFileConcurrency.value),
                  dirty: sourceFileConcurrency.dirty,
                  saveDisabled:
                    effectiveBusy ||
                    (sourceFileConcurrency.value !== undefined &&
                      !validConcurrency(sourceFileConcurrency.value)) ||
                    !sourceFileConcurrency.value,
                  onChange: sourceFileConcurrency.update,
                  onSave: saveConcurrency,
                },
                matchingThreshold: {
                  value:
                    matchingThreshold.value ??
                    formatMatchingThreshold(
                      state.settings.matching_pair_threshold,
                    ),
                  invalid:
                    matchingThreshold.value !== undefined &&
                    matchingThresholdNumber(matchingThreshold.value) ===
                      undefined,
                  dirty: matchingThreshold.dirty,
                  saveDisabled:
                    effectiveBusy ||
                    (matchingThreshold.value !== undefined &&
                      matchingThresholdNumber(matchingThreshold.value) ===
                        undefined) ||
                    !matchingThreshold.value,
                  onChange: matchingThreshold.update,
                  onSave: saveMatchingThreshold,
                },
                logLevel: {
                  value: logLevel.value ?? "info",
                  onChange: (value) =>
                    saveLogLevel(value as UpdateLogLevelBodyLevel),
                },
                cleanup: {
                  enabled:
                    publicationRemoveSources.value ??
                    state.settings.publication_remove_sources,
                  dirty: publicationRemoveSources.dirty,
                  onChange: savePublicationRemoveSources,
                },
                albumCompletion: {
                  enabled:
                    publicationAutoCompleteAlbums.value ??
                    state.settings.publication_auto_complete_albums,
                  dirty: publicationAutoCompleteAlbums.dirty,
                  onChange: savePublicationAutoCompleteAlbums,
                },
                failures: generalFailurePresentations(),
              },
              backgroundLoad: {
                locale,
                values: backgroundValues,
                invalid: backgroundInvalid,
                dirty: backgroundLoadDraft.dirty,
                saveDisabled: effectiveBusy || !backgroundLoad,
                loadError: backgroundLoadError
                  ? {
                      message: `${t("loadBackgroundLoadError")} ${feedbackText(backgroundLoadError, locale)}`,
                      retryLabel: t("retryLoading"),
                      retryDisabled: effectiveBusy || backgroundLoadLoading,
                      onRetry: () => void retryBackgroundLoad(),
                    }
                  : undefined,
                onChange: (field: BackgroundLoadFieldID, value: string) =>
                  backgroundLoadDraft.update(
                    withBackgroundLoadField(backgroundValues, field, value),
                  ),
                onSave: saveBackgroundLoad,
              },
              folders: {
                locale,
                browse: browseServerDirectory,
                busy: effectiveBusy,
                output: {
                  value: outputDirectory.value ?? "",
                  dirty: outputDirectory.dirty,
                  matchesSaved:
                    outputDirectory.value === state.settings.output_directory,
                  onChange: outputDirectory.update,
                  onReset: requestOutputApproval,
                },
                template: {
                  value:
                    publicationPathTemplate.value ??
                    state.settings.publication_path_template,
                  dirty: publicationPathTemplate.dirty,
                  onChange: publicationPathTemplate.update,
                  onSave: savePublicationTemplate,
                },
                work: {
                  value: workDirectory.value ?? "",
                  dirty: workDirectory.dirty,
                  onChange: workDirectory.update,
                  onSave: saveWorkDirectory,
                },
              },
              tools: {
                root: {
                  locale,
                  savedDirectory: state.settings.tools_directory,
                  operationsHref: operations.length
                    ? "#/operations"
                    : undefined,
                },
                token: tokenSource(
                  state.settings.has_github_token,
                  async () => {
                    await refreshState();
                  },
                ),
                catalog: {
                  locale,
                  refresh: {
                    checkedAt,
                    busy: catalogBusy,
                    onRefresh: loadCatalogNow,
                    failure: catalogError || undefined,
                  },
                },
                packages: {
                  locale,
                  packages: (["ffmpeg", "fpcalc"] as const).map(
                    (kind): SettingsPackage => {
                      const installed = installations.filter(
                        (item) => item.package_kind === kind,
                      );
                      const occupied = (item: InstallationResponse) =>
                        operations.some(
                          (op) =>
                            op.target_installation_id === item.id &&
                            activeOperation(op),
                        );
                      const body = catalog[kind];
                      const releases = body?.releases || [];
                      const catalogState: ManagedPackageCatalog =
                        body === undefined
                          ? catalogBusy
                            ? { state: "loading" }
                            : { state: "notLoaded" }
                          : releases.length === 0
                            ? { state: "empty", notice: body.notice }
                            : {
                                state: "loaded",
                                releases: releases.map((release) => ({
                                  identity: release.identity,
                                  source: release.source,
                                })),
                                notice: body.notice,
                              };
                      return {
                        kind,
                        installations: installed.map((item) => {
                          const lifeState: ManagedPackageLifeState =
                            item.state === "ready" ||
                            item.state === "preparing" ||
                            item.state === "failed"
                              ? item.state
                              : "unknown";
                          return {
                            id: item.id,
                            release: {
                              identity: item.version,
                              source: item.source_name,
                            },
                            active: item.active,
                            lifeState,
                            occupied: occupied(item),
                            activate: {
                              disabled:
                                !platformReady ||
                                effectiveBusy ||
                                item.active ||
                                occupied(item) ||
                                item.state !== "ready",
                              onPress: () => void activate(item, kind),
                            },
                            remove: {
                              disabled:
                                !platformReady ||
                                effectiveBusy ||
                                item.active ||
                                occupied(item),
                              onPress: () => void remove(item, kind),
                            },
                          };
                        }),
                        catalog: catalogState,
                        selectedRelease: selectedRelease[kind],
                        onReleaseChange: (identity) =>
                          setSelectedRelease((previous) => ({
                            ...previous,
                            [kind]: identity,
                          })),
                        downloadAndVerify: {
                          disabled:
                            !platformReady ||
                            effectiveBusy ||
                            !selectedRelease[kind],
                          onPress: () => {
                            setError("");
                            void preflightInstall(kind);
                          },
                        },
                      };
                    },
                  ),
                },
                move: {
                  locale,
                  destination: {
                    value: moveDirectory,
                    onChange: (directory) => {
                      setMoveFailure("");
                      setMoveDirectoryValue(directory);
                    },
                    browse: browseServerDirectory,
                  },
                  removeOld: {
                    checked: removeOld,
                    onChange: setRemoveOldValue,
                  },
                  failure: moveFailure || undefined,
                  preflight: {
                    disabled: !platformReady || effectiveBusy,
                    onPress: () => void preflightMove(),
                  },
                },
              },
              providers: {
                locale,
                snapshot: {
                  busy: effectiveBusy,
                  searchIntervals:
                    intervals.saved === undefined
                      ? undefined
                      : {
                          retry:
                            intervals.saved === null
                              ? intervals.retry
                              : undefined,
                          rows: intervals.saved
                            ? searchCatalogs.map((code) => {
                                const draft = intervals[code];
                                const saved = intervals.saved?.[code] ?? "";
                                return {
                                  code,
                                  saved,
                                  value: draft.value ?? saved,
                                  onChange: draft.update,
                                  onSave: () => void saveSearchInterval(code),
                                };
                              })
                            : [],
                        },
                  order: {
                    ...order,
                    groups: [
                      ...order.groups,
                      {
                        category: "lyrics",
                        providers: [
                          {
                            name: "LRCLIB",
                            enabled:
                              lrclib.value ?? state.settings.lrclib_enabled,
                            dirty: lrclib.dirty,
                            toggle: saveLrclib,
                            move: () => {},
                          },
                        ],
                      },
                    ],
                  },
                  acoustID: {
                    hasKey: state.settings.has_acoustid_application_key,
                  },
                  musicBrainz: {
                    mode: musicBrainz.value?.mode ?? "public",
                    baseURL: musicBrainz.value?.baseURL ?? "",
                    throttle: musicBrainz.value?.selfHostedThrottle ?? false,
                    delaySeconds:
                      musicBrainz.value?.selfHostedDelaySeconds ?? "0.5",
                    metadataInterval:
                      musicBrainz.value?.metadataInterval ?? "336",
                    verifiedAt: state.settings.musicbrainz_verified_at ?? null,
                    dirty:
                      musicBrainz.dirty ||
                      authEnabledDraft !== undefined ||
                      Boolean(authUsername || authPassword),
                    checkDisabled: musicAuthIncomplete,
                    basicAuth: {
                      enabled: musicAuthEnabled,
                      configured: musicAuthConfigured,
                      username: authUsername,
                      password: authPassword,
                      disabled: effectiveBusy,
                      error: authConflict
                        ? t("musicBrainzAuthConflict")
                        : undefined,
                      onEnabledChange: (enabled) => {
                        setAuthConflict(false);
                        rememberAuthIdentity();
                        setAuthEnabledDraft(
                          enabled === musicAuthConfigured ? undefined : enabled,
                        );
                        setAuthUsername("");
                        setAuthPassword("");
                      },
                      onUsernameChange: (value) => {
                        setAuthConflict(false);
                        rememberAuthIdentity();
                        setAuthUsername(value);
                      },
                      onPasswordChange: (value) => {
                        setAuthConflict(false);
                        rememberAuthIdentity();
                        setAuthPassword(value);
                      },
                    },
                  },
                  errors: {
                    musicBrainzMetadataInterval:
                      musicBrainz.value !== undefined &&
                      (!/^\d+$/.test(musicBrainz.value.metadataInterval) ||
                        Number(musicBrainz.value.metadataInterval) < 24 ||
                        Number(musicBrainz.value.metadataInterval) > 2562047),
                  },
                },
                actions: {
                  onSaveAcoustIDApplicationKey: saveAcoustIDApplicationKey,
                  onDeleteAcoustIDApplicationKey: deleteAcoustIDApplicationKey,
                  onMusicBrainzModeChange: saveMusicBrainzMode,
                  onMusicBrainzBaseURLChange: (baseURL) => {
                    setAuthEnabledDraft(undefined);
                    setAuthUsername("");
                    setAuthPassword("");
                    if (
                      baseURL === musicBrainz.baseline?.baseURL &&
                      musicBrainz.value?.mode === musicBrainz.baseline?.mode
                    )
                      addressIdentity.current = undefined;
                    else if (addressIdentity.current === undefined)
                      addressIdentity.current =
                        musicAuthSettings?.musicbrainz_config_identity ?? null;
                    const currentValue = musicBrainz.value;
                    if (currentValue)
                      musicBrainz.update({ ...currentValue, baseURL });
                  },
                  onMusicBrainzThrottleChange: saveMusicBrainzThrottle,
                  onMusicBrainzDelaySecondsChange: (selfHostedDelaySeconds) => {
                    const currentValue = musicBrainz.value;
                    if (currentValue)
                      musicBrainz.update({
                        ...currentValue,
                        selfHostedDelaySeconds,
                      });
                  },
                  onMusicBrainzMetadataIntervalChange: (metadataInterval) => {
                    const currentValue = musicBrainz.value;
                    if (currentValue)
                      musicBrainz.update({ ...currentValue, metadataInterval });
                  },
                  onSaveAndCheckMusicBrainz: () => void checkMusicBrainz(),
                },
              },
              genres: {
                useModel: useGenreCatalogModel,
              },
            },
          }
        : undefined,
    actionError: error || undefined,
    actionNotice: notice ?? undefined,
    refresh: state
      ? {
          label: t("refreshState"),
          disabled: effectiveBusy,
          onPress: () => {
            intervals.retry();
            void loadScreen();
          },
        }
      : undefined,
    guardedNavigation: {
      dirty: hasUnsavedSettingsTextDrafts,
      fallbackField: publicationPathTemplate.dirty
        ? "publicationTemplate"
        : undefined,
      onAttemptChange: (attemptId) => {
        latestNavigationAttempt.current = attemptId;
      },
      keepDraft: keepNavigationDraft,
      discardDraft: discardNavigationDraft,
      save: saveEligibleTextDrafts,
      subscribe: subscribeGuardedSaves,
    },
    toolReviewDisabled: !platformReady,
    reviewSource: {
      subscribe: subscribeReviews,
      confirm: (receipt) => {
        const approval = reviewApprovals.get(receipt);
        if (!approval) return;
        switch (approval.kind) {
          case "conflict": {
            const { group, currentValue, onConfirm } = approval.confirmation;
            reviewApprovals.delete(receipt);
            authorizedConflictExpected.current[group] = currentValue;
            publishReviewEvent({ type: "invalidate", kind: "conflict" });
            onConfirm();
            break;
          }
          case "outputReset":
            void confirmOutputDirectory(approval, receipt);
            break;
          case "move":
            void confirmMove(approval.preflight, receipt);
            break;
          case "install":
            void confirmInstall(approval.preflight, receipt);
            break;
        }
      },
      abandon: (receipt) => {
        const approval = reviewApprovals.get(receipt);
        if (!approval) return;
        reviewApprovals.delete(receipt);
        if (approval.kind === "install") endInstallReview();
        if (approval.kind === "move") endMoveReview();
      },
    },
  };
  useSettingsToolOperations(Boolean(view.ready), operations, onOperation);
  return view;
}
