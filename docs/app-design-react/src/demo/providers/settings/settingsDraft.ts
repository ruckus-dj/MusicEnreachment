import {
  type BackgroundLoadFieldID,
  type BackgroundLoadQueueID,
  type BackgroundLoadValues,
  backgroundLoadMaxWorkers,
  backgroundLoadQueueIDs,
} from "../../../ui/features/settings/backgroundLoadSettings";

const settingsDraftStorageKey = "melotrove.settings-text-draft.v1";
const discardedDraftMarker = JSON.stringify({ version: 1, discarded: true });
let memoryDraft: SettingsDraftSnapshot | null | undefined;

function cloneSnapshot(snapshot: SettingsDraftSnapshot): SettingsDraftSnapshot {
  return {
    value: { ...snapshot.value },
    baseline: { ...snapshot.baseline },
  };
}

export function getSettingsDraftStorage(): Storage | undefined {
  try {
    return typeof window === "undefined" ? undefined : window.sessionStorage;
  } catch {
    return undefined;
  }
}

export type SettingsTextDraft<Interval = string> = {
  concurrency: string;
  matchingPairThreshold: string;
  toolsPath: string;
  toolsPathCandidate: string;
  publicationTemplate: string;
  workDirectory: string;
  outputDirectory: string;
  musicBrainzMode: "" | "public" | "self-hosted";
  musicBrainzURL: string;
  musicBrainzDelay: string;
  musicBrainzMetadataInterval: string;
  musicBrainzSearchInterval: Interval;
  localSearchInterval: Interval;
  backgroundQueueSourceScan: string;
  backgroundQueueMatchingLocal: string;
  backgroundQueuePublicationPreparation: string;
  backgroundSubprocessLimit: string;
  backgroundSelfHostedConcurrency: string;
};

// An explicit edit back to a superseded interval has no accepted baseline.
type SettingsDraftBaseline = SettingsTextDraft<string | null>;

type SettingsDraftSnapshot = {
  value: SettingsTextDraft;
  baseline: SettingsDraftBaseline;
};

export type SettingsDraftField = Exclude<
  keyof SettingsTextDraft,
  "toolsPathCandidate"
>;

export const backgroundLoadDraftFields: {
  queueWorkers: Record<BackgroundLoadQueueID, keyof SettingsTextDraft>;
  subprocessLimit: keyof SettingsTextDraft;
  selfHostedConcurrency: keyof SettingsTextDraft;
} = {
  queueWorkers: {
    "source-scan": "backgroundQueueSourceScan",
    "matching-local": "backgroundQueueMatchingLocal",
    "publication-preparation": "backgroundQueuePublicationPreparation",
  },
  subprocessLimit: "backgroundSubprocessLimit",
  selfHostedConcurrency: "backgroundSelfHostedConcurrency",
};

export const backgroundLoadTextFields: (keyof SettingsTextDraft)[] = [
  ...backgroundLoadQueueIDs.map(
    (queue) => backgroundLoadDraftFields.queueWorkers[queue],
  ),
  backgroundLoadDraftFields.subprocessLimit,
  backgroundLoadDraftFields.selfHostedConcurrency,
];

export const searchIntervalFields = [
  "musicBrainzSearchInterval",
  "localSearchInterval",
] as const;

export function editSearchInterval(
  snapshot: SettingsDraftSnapshot,
  field: (typeof searchIntervalFields)[number],
  value: string,
  saved: string,
): SettingsDraftSnapshot {
  const baseline = { ...snapshot.baseline };
  if (value === saved) baseline[field] = saved;
  else if (value === baseline[field]) baseline[field] = null;
  return { value: { ...snapshot.value, [field]: value }, baseline };
}

const settingsTextDraftFields: SettingsDraftField[] = [
  "concurrency",
  "matchingPairThreshold",
  "toolsPath",
  "publicationTemplate",
  "workDirectory",
  "outputDirectory",
  "musicBrainzMode",
  "musicBrainzURL",
  "musicBrainzDelay",
  "musicBrainzMetadataInterval",
  ...searchIntervalFields,
  ...backgroundLoadTextFields,
] as SettingsDraftField[];

const defaultBackgroundLoadTextDraft = {
  backgroundQueueSourceScan: "4",
  backgroundQueueMatchingLocal: "4",
  backgroundQueuePublicationPreparation: "4",
  backgroundSubprocessLimit: "4",
  backgroundSelfHostedConcurrency: "4",
} as const;

export function backgroundLoadDraftField(
  field: BackgroundLoadFieldID,
): keyof SettingsTextDraft {
  if (field === "subprocess_limit")
    return backgroundLoadDraftFields.subprocessLimit;
  if (field === "musicbrainz_self_hosted_concurrency")
    return backgroundLoadDraftFields.selfHostedConcurrency;
  return backgroundLoadDraftFields.queueWorkers[
    field.slice("queue:".length) as BackgroundLoadQueueID
  ];
}

export function backgroundLoadValuesFromDraft(
  draft: SettingsTextDraft,
): BackgroundLoadValues {
  return {
    queueWorkers: Object.fromEntries(
      backgroundLoadQueueIDs.map((queue) => [
        queue,
        draft[backgroundLoadDraftFields.queueWorkers[queue]],
      ]),
    ) as Record<BackgroundLoadQueueID, string>,
    subprocessLimit: draft[backgroundLoadDraftFields.subprocessLimit],
    musicBrainzSelfHostedConcurrency:
      draft[backgroundLoadDraftFields.selfHostedConcurrency],
  };
}

export function backgroundLoadDraftPatch(
  values: BackgroundLoadValues,
): Pick<
  SettingsTextDraft,
  | "backgroundQueueSourceScan"
  | "backgroundQueueMatchingLocal"
  | "backgroundQueuePublicationPreparation"
  | "backgroundSubprocessLimit"
  | "backgroundSelfHostedConcurrency"
> {
  return {
    backgroundQueueSourceScan: values.queueWorkers["source-scan"],
    backgroundQueueMatchingLocal: values.queueWorkers["matching-local"],
    backgroundQueuePublicationPreparation:
      values.queueWorkers["publication-preparation"],
    backgroundSubprocessLimit: values.subprocessLimit,
    backgroundSelfHostedConcurrency: values.musicBrainzSelfHostedConcurrency,
  };
}

export function rebaseSettingsDraft(
  snapshot: SettingsDraftSnapshot,
  current: SettingsTextDraft,
): SettingsDraftSnapshot {
  let changed = false;
  const value = { ...snapshot.value };
  const baseline = { ...snapshot.baseline };
  const fields = settingsTextDraftFields;
  for (const field of fields) {
    if (field === "toolsPath") {
      const candidateDirty =
        value.toolsPathCandidate !== baseline.toolsPathCandidate;
      if (
        candidateDirty &&
        value.toolsPathCandidate !== current.toolsPathCandidate
      )
        continue;
      if (
        baseline.toolsPath !== current.toolsPath ||
        baseline.toolsPathCandidate !== current.toolsPathCandidate
      ) {
        value.toolsPath = baseline.toolsPath = current.toolsPath;
        value.toolsPathCandidate = baseline.toolsPathCandidate =
          current.toolsPathCandidate;
        changed = true;
      }
      continue;
    }
    const matchesSavedInterval =
      (field === "localSearchInterval" ||
        field === "musicBrainzSearchInterval") &&
      value[field] === current[field];
    if (
      baseline[field] !== current[field] &&
      (value[field] === baseline[field] || matchesSavedInterval)
    ) {
      Object.assign(value, { [field]: current[field] });
      Object.assign(baseline, { [field]: current[field] });
      changed = true;
    }
  }
  return changed ? { value, baseline } : snapshot;
}

export function mergeSettingsDraft(
  snapshot: SettingsDraftSnapshot,
  current: SettingsTextDraft,
  fields: SettingsDraftField[] = settingsTextDraftFields,
): SettingsTextDraft {
  const merged = {
    ...current,
    toolsPathCandidate:
      snapshot.value.toolsPathCandidate !== snapshot.baseline.toolsPathCandidate
        ? snapshot.value.toolsPathCandidate
        : current.toolsPathCandidate,
  };
  for (const field of fields) {
    Object.assign(merged, {
      [field]:
        snapshot.value[field] !== snapshot.baseline[field]
          ? snapshot.value[field]
          : current[field],
    });
  }
  return merged;
}

export function readSettingsDraft(
  storage: Storage | undefined,
): SettingsDraftSnapshot | null {
  if (memoryDraft !== undefined)
    return memoryDraft === null ? null : cloneSnapshot(memoryDraft);
  try {
    const value = storage?.getItem(settingsDraftStorageKey);
    if (!value) return null;
    if (value === discardedDraftMarker) {
      memoryDraft = null;
      return null;
    }
    const parsed = JSON.parse(value) as Partial<SettingsDraftSnapshot>;
    if (
      typeof parsed === "object" &&
      parsed !== null &&
      "discarded" in parsed &&
      parsed.discarded === true
    ) {
      memoryDraft = null;
      return null;
    }
    if (!parsed.value || !parsed.baseline) return null;
    const valid = (draft: Partial<SettingsDraftBaseline>) =>
      typeof draft.concurrency === "string" &&
      typeof draft.matchingPairThreshold === "string" &&
      typeof draft.toolsPath === "string" &&
      typeof draft.toolsPathCandidate === "string" &&
      typeof draft.publicationTemplate === "string" &&
      typeof draft.workDirectory === "string" &&
      typeof draft.outputDirectory === "string" &&
      typeof draft.musicBrainzURL === "string" &&
      typeof draft.musicBrainzDelay === "string" &&
      (draft.musicBrainzMode === "" ||
        draft.musicBrainzMode === "public" ||
        draft.musicBrainzMode === "self-hosted");
    if (!valid(parsed.value) || !valid(parsed.baseline)) return null;
    const complete = (
      draft: Partial<SettingsDraftBaseline>,
    ): SettingsTextDraft => {
      const next = { ...draft } as SettingsTextDraft;
      if (typeof next.musicBrainzMetadataInterval !== "string")
        next.musicBrainzMetadataInterval = "336";
      for (const field of searchIntervalFields) {
        if (typeof next[field] !== "string") next[field] = "720";
      }
      for (const field of backgroundLoadTextFields) {
        if (typeof next[field] !== "string")
          Object.assign(next, {
            [field]:
              (defaultBackgroundLoadTextDraft as Partial<SettingsTextDraft>)[
                field
              ] ?? "",
          });
      }
      return next;
    };
    const baseline: SettingsDraftBaseline = complete(parsed.baseline);
    for (const field of searchIntervalFields) {
      if (
        parsed.baseline[field] === null &&
        typeof parsed.value[field] === "string"
      )
        baseline[field] = null;
    }
    return { value: complete(parsed.value), baseline };
  } catch {
    return null;
  }
}

export function writeSettingsDraft(
  storage: Storage | undefined,
  snapshot: SettingsDraftSnapshot | null,
): boolean {
  memoryDraft = snapshot === null ? null : cloneSnapshot(snapshot);
  try {
    if (!storage) return false;
    if (snapshot) {
      storage?.setItem(settingsDraftStorageKey, JSON.stringify(snapshot));
      return true;
    }
    try {
      storage.removeItem(settingsDraftStorageKey);
      return true;
    } catch {
      // Persist a tombstone when deletion is unavailable so stale drafts cannot return.
      storage.setItem(settingsDraftStorageKey, discardedDraftMarker);
      return true;
    }
  } catch {
    // The in-memory value remains authoritative for this page lifetime.
    return false;
  }
}

export function settingsDraftIsDirty(
  value: SettingsTextDraft,
  baseline: SettingsDraftBaseline,
) {
  return Object.keys(value).some(
    (key) =>
      value[key as keyof SettingsTextDraft] !==
      baseline[key as keyof SettingsTextDraft],
  );
}

export function settingsDraftConflicts(
  baseline: SettingsDraftBaseline,
  current: SettingsTextDraft,
  value?: SettingsTextDraft,
) {
  return Object.keys(baseline).filter(
    (key) =>
      key !== "toolsPathCandidate" &&
      baseline[key as keyof SettingsTextDraft] !==
        current[key as keyof SettingsTextDraft] &&
      (!value ||
        value[key as keyof SettingsTextDraft] !==
          baseline[key as keyof SettingsTextDraft] ||
        (key === "toolsPath" &&
          value.toolsPathCandidate !== baseline.toolsPathCandidate)),
  ) as (keyof SettingsTextDraft)[];
}

export function validConcurrency(value: string) {
  const trimmed = value.trim();
  return (
    /^[1-9]\d*$/.test(trimmed) &&
    Number(trimmed) >= 1 &&
    Number(trimmed) <= backgroundLoadMaxWorkers
  );
}
