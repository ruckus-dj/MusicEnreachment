import type { ComponentProps } from "react";
import { useLayoutEffect, useState } from "react";
import { AppButton } from "../../components/AppButton";
import {
  type SettingsBackgroundLoadModel,
  SettingsBackgroundLoadSection,
} from "./SettingsBackgroundLoadSection";
import { SettingsConflictDialog } from "./SettingsConflictDialog";
import { SettingsDraftConflictItem } from "./SettingsDraftConflictNotice";
import { SettingsFoldersSection } from "./SettingsFoldersSection";
import {
  type SettingsGeneralModel,
  SettingsGeneralSection,
} from "./SettingsGeneralSection";
import {
  SettingsGenreOutlet,
  type SettingsGenreSource,
} from "./SettingsGenreOutlet";
import { SettingsLeaveDialog } from "./SettingsLeaveDialog";
import { SettingsManagedPackageCards } from "./SettingsManagedPackageCards";
import { SettingsOutputResetDialog } from "./SettingsOutputResetDialog";
import { SettingsPageFrame } from "./SettingsPageFrame";
import {
  SettingsProvidersSection,
  type SettingsProvidersSectionProps,
} from "./SettingsProvidersSection";
import { SettingsTabPanel, SettingsTabs } from "./SettingsTabs";
import {
  SettingsTokenOutlet,
  type SettingsTokenSource,
} from "./SettingsTokenOutlet";
import { SettingsToolInstallDialog } from "./SettingsToolInstallDialog";
import { SettingsToolsMoveEditor } from "./SettingsToolsMoveEditor";
import { SettingsToolsMoveReviewDialog } from "./SettingsToolsMoveReviewDialog";
import {
  SettingsToolsCatalogSummary,
  SettingsToolsRootHeader,
} from "./SettingsToolsOverview";
import { settingsNavigationSaveControl } from "./settingsFocus";
import { settingsMessages } from "./settingsFormMessages";
import {
  localizeSettingsFeedback,
  outputBlockedFeedback,
  type SettingsActionResult,
  type SettingsConflictGroup,
  type SettingsDraftConflict,
  type SettingsDraftNavigation,
  type SettingsGuardedNavigation,
  type SettingsLocalizedFeedback,
  type SettingsNoticeCode,
  type SettingsReview,
  type SettingsReviewEvent,
  type SettingsReviewSource,
  settingsConflictLabel,
  settingsNoticeText,
} from "./settingsInteractions";
import { settingsMessage } from "./settingsMessages";
import { useGuardedSettingsNavigation } from "./useGuardedSettingsNavigation";
import { useSettingsDraftNavigation } from "./useSettingsDraftNavigation";
import {
  type SettingsFieldFocusRequest,
  useSettingsUIController,
} from "./useSettingsUIController";

type SettingsNoticeView = {
  key: string;
  text: string;
};

type SettingsHealthView = {
  title: string;
  healthy: boolean;
  healthyText: string;
  unhealthyText: string;
  problems: readonly string[];
  unavailableText?: string;
};

/** Retryable load failure; the view focuses the alert when it appears. */
export type SettingsLoadErrorView = {
  message: string;
  retryLabel: string;
  retryDisabled?: boolean;
  onRetry: () => void;
};

/** State refresh shown once a settings snapshot exists. */
export type SettingsRefreshView = {
  label: string;
  disabled?: boolean;
  onPress: () => void;
};

type ToolsCatalog = ComponentProps<typeof SettingsToolsCatalogSummary>;
type ToolsPackages = ComponentProps<typeof SettingsManagedPackageCards>;
type ToolsPackage = ToolsPackages["packages"][number];
type ToolsMove = ComponentProps<typeof SettingsToolsMoveEditor>;
type SettingsFolders = ComponentProps<typeof SettingsFoldersSection>;
// Legacy adapters may expose fire-and-forget commands (including async writes).
type SettingsCommand = (() => SettingsActionResult) | (() => void);
type SaveCommandField<Field> = Omit<Field, "onSave"> & {
  onSave: SettingsCommand;
};

export type SettingsToolsTabViewProps = {
  root: ComponentProps<typeof SettingsToolsRootHeader>;
  /** Token model or a reader mounted with the Tools panel. */
  token?: SettingsTokenSource;
  catalog: Omit<ToolsCatalog, "refresh"> & {
    refresh?: Omit<
      NonNullable<ToolsCatalog["refresh"]>,
      "errorRef" | "error"
    > & {
      failure?: SettingsLocalizedFeedback;
    };
  };
  packages: Omit<ToolsPackages, "packages"> & {
    packages: readonly (Omit<ToolsPackage, "downloadAndVerify"> & {
      downloadAndVerify: Omit<ToolsPackage["downloadAndVerify"], "onPress"> & {
        onPress: SettingsCommand;
      };
    })[];
  };
  move: Omit<ToolsMove, "errorRef" | "error" | "preflight"> & {
    failureCode?: "invalidPath" | "pathOverlap";
    failure?: SettingsLocalizedFeedback;
    preflight: { disabled: boolean; onPress: SettingsCommand };
  };
};

export type SettingsScreenTabsViewProps = {
  general: Omit<SettingsGeneralModel, "concurrency" | "matchingThreshold"> & {
    concurrency: SaveCommandField<SettingsGeneralModel["concurrency"]>;
    matchingThreshold: SaveCommandField<
      SettingsGeneralModel["matchingThreshold"]
    >;
  };
  backgroundLoad: SaveCommandField<SettingsBackgroundLoadModel>;
  folders: Omit<SettingsFolders, "output" | "template" | "work"> & {
    output: Omit<SettingsFolders["output"], "onReset"> & {
      onReset: SettingsCommand;
    };
    template: SaveCommandField<SettingsFolders["template"]>;
    work: SaveCommandField<SettingsFolders["work"]>;
  };
  tools: SettingsToolsTabViewProps;
  providers: Omit<SettingsProvidersSectionProps, "actions"> & {
    actions: Omit<
      SettingsProvidersSectionProps["actions"],
      "onSaveAndCheckMusicBrainz"
    > & {
      onSaveAndCheckMusicBrainz: SettingsCommand;
    };
  };
  /** Genre model or a reader mounted with the Genres panel. */
  genres?: SettingsGenreSource;
};

export type SettingsScreenReadyViewProps = {
  health?: SettingsHealthView;
  tabs: SettingsScreenTabsViewProps;
};

type SettingsScreenDialogsViewProps = {
  leave?: Omit<ComponentProps<typeof SettingsLeaveDialog>, "dialogRef">;
  conflict?: ComponentProps<typeof SettingsConflictDialog>;
  outputReset?: ComponentProps<typeof SettingsOutputResetDialog>;
  install?: Omit<
    ComponentProps<typeof SettingsToolInstallDialog>,
    "returnFocusTo"
  >;
  move?: Omit<
    ComponentProps<typeof SettingsToolsMoveReviewDialog>,
    "returnFocusTo"
  >;
};

export type SettingsScreenViewProps = {
  locale: "en" | "ru";
  status?: { code?: SettingsNoticeCode; storageUnavailable?: boolean };
  loadError?: SettingsLoadErrorView;
  draftConflicts?: readonly SettingsDraftConflict[];
  /** Ready screen body; omitted while the first snapshot is loading. */
  ready?: SettingsScreenReadyViewProps;
  actionError?: SettingsLocalizedFeedback;
  actionNotice?: SettingsLocalizedFeedback;
  activity?: readonly { key: string; message: SettingsLocalizedFeedback }[];
  providerCheckFailed?: boolean;
  refresh?: SettingsRefreshView;
  /** While a review command is settling, its opener may still be disabled. */
  reviewBusy?: boolean;
  draftNavigation?: SettingsDraftNavigation;
  guardedNavigation?: SettingsGuardedNavigation;
  confirmReview?: (review: SettingsReview["receipt"]) => SettingsActionResult;
  reviewSource?: SettingsReviewSource;
  toolReviewDisabled?: boolean;
};

const healthPanelClass =
  "grid min-w-0 gap-3 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-5";
const healthHeadingClass = "m-0 text-base font-semibold";
const unhealthyTextClass =
  "m-0 rounded-lg bg-[var(--error-soft)] px-3.5 py-2.5 text-sm text-[var(--error)]";

/**
 * Settings screen composition. Providers own lifecycle, validation, drafts,
 * preflights and transport; this view renders their typed models in the
 * established order and keeps every panel mounted while hidden. Token and
 * genre readers run inside their respective panels.
 */
export function SettingsScreenView({
  locale,
  status,
  loadError,
  draftConflicts = [],
  ready,
  actionError,
  actionNotice,
  activity = [],
  providerCheckFailed,
  refresh,
  reviewBusy = false,
  draftNavigation,
  guardedNavigation,
  confirmReview,
  reviewSource,
  toolReviewDisabled,
}: SettingsScreenViewProps) {
  const [review, setReview] = useState<SettingsReview>();
  const [publishedReviews, setPublishedReviews] = useState<
    Partial<
      Record<
        SettingsReview["kind"],
        {
          review: SettingsReview;
          feedback?: Extract<
            SettingsReviewEvent,
            { type: "feedback" }
          >["feedback"];
        }
      >
    >
  >({});
  const subscribeReviews = reviewSource?.subscribe;
  const [validation, setValidation] = useState<SettingsFieldFocusRequest>();
  useLayoutEffect(
    () =>
      subscribeReviews?.((event) => {
        if (event.type === "invalid") {
          setValidation({ field: event.field });
          return;
        }
        setPublishedReviews((current) => {
          if (event.type === "review")
            return {
              ...current,
              [event.review.kind]: { review: event.review },
            };
          if (event.type === "invalidate") {
            if (!current[event.kind]) return current;
            const next = { ...current };
            delete next[event.kind];
            return next;
          }
          const matching = Object.values(current).find(
            (entry) => entry?.review.receipt === event.receipt,
          );
          if (!matching) return current;
          return {
            ...current,
            [matching.review.kind]: { ...matching, feedback: event.feedback },
          };
        });
      }),
    [subscribeReviews],
  );
  const [conflictGenerations, setConflictGenerations] = useState<
    Partial<Record<SettingsConflictGroup, number>>
  >({});
  const [outputBlocked, setOutputBlocked] =
    useState<
      Extract<SettingsActionResult, { kind: "outputBlocked" }>["reason"]
    >();
  const navigation = useSettingsDraftNavigation(draftNavigation);
  const guarded = useGuardedSettingsNavigation(guardedNavigation);
  const copy = settingsMessages[locale];
  const feedback = providerCheckFailed
    ? settingsMessage(locale, "musicBrainzUnavailable")
    : actionError
      ? localizeSettingsFeedback(locale, actionError)
      : undefined;
  const apply = (outcome: SettingsActionResult) => {
    if (outcome?.kind === "review") {
      setOutputBlocked(undefined);
      setReview(outcome.review);
    } else if (outcome?.kind === "invalid") {
      setValidation({ field: outcome.field });
    } else if (outcome?.kind === "staleConflict") {
      setConflictGenerations((current) => ({
        ...current,
        [outcome.group]: (current[outcome.group] ?? 0) + 1,
      }));
    }
  };
  const dismissReview = () => {
    setReview(undefined);
    setOutputBlocked(undefined);
  };
  const confirm = () => {
    if (!review || !confirmReview) return;
    const outcome = confirmReview(review.receipt);
    if (outcome?.kind === "pending") return;
    if (outcome?.kind === "outputBlocked") {
      setOutputBlocked(outcome.reason);
      return;
    }
    dismissReview();
    apply(outcome);
  };
  const dialogs: SettingsScreenDialogsViewProps = {};
  for (const entry of Object.values(publishedReviews)) {
    if (!entry || !reviewSource) continue;
    const active = entry.review;
    const reviewFeedback = entry.feedback;
    const running =
      typeof reviewFeedback === "object" && "kind" in reviewFeedback;
    const detail =
      !running && reviewFeedback
        ? localizeSettingsFeedback(locale, reviewFeedback)
        : undefined;
    const onConfirm = () => reviewSource.confirm(active.receipt);
    const onDismiss = () => {
      setPublishedReviews((current) => {
        if (current[active.kind]?.review.receipt !== active.receipt)
          return current;
        const next = { ...current };
        delete next[active.kind];
        return next;
      });
      reviewSource.abandon(active.receipt);
    };
    const actions = { locale, busy: reviewBusy, onConfirm, onDismiss };
    switch (active.kind) {
      case "install":
        dialogs.install = { ...active.preflight, ...actions, error: detail };
        break;
      case "move":
        dialogs.move = {
          ...active.preflight,
          ...actions,
          confirmDisabled: toolReviewDisabled,
        };
        break;
      case "outputReset":
        dialogs.outputReset = {
          ...actions,
          feedback: running
            ? { kind: "running" }
            : detail
              ? { kind: "error", detail }
              : undefined,
        };
        break;
      case "conflict":
        dialogs.conflict = {
          title: settingsMessage(locale, "replaceSavedTitle"),
          message: active.replacement
            ? settingsMessage(locale, "replaceSavedDescription", {
                label: settingsConflictLabel(locale, active.replacement.group),
                value: active.replacement.value,
              })
            : copy.replaceSettingsText,
          onDismiss,
          actions: {
            confirm: {
              label: settingsMessage(locale, "replaceSaved"),
              onPress: onConfirm,
            },
            cancel: {
              label: settingsMessage(locale, "cancel"),
              onPress: onDismiss,
            },
          },
        };
        break;
    }
  }
  if (review?.kind === "conflict") {
    dialogs.conflict = {
      title: copy.replaceSettingsTitle,
      message: copy.replaceSettingsText,
      details: review.values,
      dismissOnBackdrop: true,
      onDismiss: dismissReview,
      actions: {
        confirm: { label: copy.confirmReplace, onPress: confirm },
        cancel: { label: copy.cancel, onPress: dismissReview },
      },
    };
  } else if (review?.kind === "install" || review?.kind === "move") {
    const actions = {
      locale,
      busy: false,
      confirmDisabled: toolReviewDisabled,
      onConfirm: confirm,
      onDismiss: dismissReview,
    };
    if (review.kind === "install")
      dialogs.install = { ...review.preflight, ...actions };
    else dialogs.move = { ...review.preflight, ...actions };
  } else if (review?.kind === "outputReset") {
    dialogs.outputReset = {
      locale,
      busy: false,
      feedback: outputBlocked && outputBlockedFeedback(locale, outputBlocked),
      onConfirm: confirm,
      onDismiss: dismissReview,
    };
  }
  if (draftNavigation && navigation.open) {
    const reason = status?.code;
    const draftWarning =
      reason === "invalidTemplate" ||
      reason === "invalidPath" ||
      reason === "busy" ||
      reason === "pathOverlap"
        ? settingsNoticeText(locale, reason)
        : undefined;
    dialogs.leave = {
      locale,
      error: navigation.error ?? draftWarning,
      status: draftNavigation.storageUnavailable
        ? copy.draftStorageWarning
        : undefined,
      actions: {
        stay: { onPress: navigation.stay },
        keepDraft: { onPress: navigation.leave },
        discardDraft: {
          onPress: () => {
            draftNavigation.discard();
            navigation.leave();
          },
        },
        save: {
          isHidden: draftNavigation.hasConflicts,
          onPress: () => {
            navigation.setError(undefined);
            const result = draftNavigation.save();
            if (result.kind === "saved") navigation.leave();
            else if (result.kind === "blocked") {
              if (result.reason)
                navigation.setError(settingsNoticeText(locale, result.reason));
            } else {
              if (result.kind === "invalid" && result.reason)
                navigation.setError(settingsMessage(locale, result.reason));
              apply(result);
            }
          },
        },
      },
    };
  }
  if (guarded.attempt) {
    dialogs.leave = {
      locale,
      error:
        guarded.feedback && localizeSettingsFeedback(locale, guarded.feedback),
      actions: {
        stay: { onPress: guarded.stay },
        keepDraft: { onPress: guarded.keepDraft },
        discardDraft: { onPress: guarded.discardDraft },
        save: { onPress: guarded.save },
      },
    };
  }
  const tools = ready?.tabs.tools;
  const moveError = tools?.move.failureCode
    ? settingsNoticeText(locale, tools.move.failureCode)
    : tools?.move.failure
      ? localizeSettingsFeedback(locale, tools.move.failure)
      : undefined;
  const catalogError = tools?.catalog.refresh?.failure
    ? localizeSettingsFeedback(locale, tools.catalog.refresh.failure)
    : undefined;
  const ui = useSettingsUIController({
    fieldFocus: validation,
    loadError: loadError?.message,
    feedback,
    catalogError,
    moveError,
    leave: Boolean(dialogs.leave),
    conflict: Boolean(dialogs.conflict),
    install: Boolean(dialogs.install),
    move: Boolean(dialogs.move),
    outputReset: Boolean(dialogs.outputReset),
    reviewBusy,
  });
  const codeNotices: SettingsNoticeView[] = activity.map(
    ({ key, message }) => ({
      key,
      text: localizeSettingsFeedback(locale, message),
    }),
  );
  const lowerNotice = actionNotice
    ? localizeSettingsFeedback(locale, actionNotice)
    : undefined;
  if (status?.code)
    codeNotices.push({
      key: "notice",
      text: settingsNoticeText(locale, status.code),
    });
  if (status?.storageUnavailable)
    codeNotices.push({ key: "draft-storage", text: copy.draftStorageWarning });
  return (
    <SettingsPageFrame locale={locale} headingRef={ui.heading}>
      {codeNotices.map((item) => (
        <p
          key={item.key}
          className="m-0 rounded-lg border border-[color-mix(in_srgb,var(--accent)_25%,transparent)] bg-[var(--accent-soft)] px-3.5 py-2.5 text-sm text-[var(--ink)]"
          role="status"
          aria-live="polite"
        >
          {item.text}
        </p>
      ))}
      {loadError && (
        <>
          <p
            className="m-0 text-sm font-medium text-[var(--error)]"
            ref={ui.loadAlert}
            tabIndex={-1}
            role="alert"
          >
            {loadError.message}
          </p>
          <AppButton
            isDisabled={loadError.retryDisabled}
            onPress={loadError.onRetry}
          >
            {loadError.retryLabel}
          </AppButton>
        </>
      )}
      {draftConflicts.map((conflict) => (
        <SettingsDraftConflictItem
          key={JSON.stringify([conflict.group, conflict.savedRevision])}
          locale={locale}
          conflict={conflict}
          generation={
            (conflictGenerations[conflict.group] ?? 0) +
            (conflict.generation ?? 0)
          }
        />
      ))}
      {ready && tools && (
        <>
          {ready.health && (
            <section
              aria-labelledby="health-title"
              className={healthPanelClass}
            >
              <h2 id="health-title" className={healthHeadingClass}>
                {ready.health.title}
              </h2>
              <p
                className={ready.health.healthy ? "m-0" : unhealthyTextClass}
                role={ready.health.healthy ? "status" : "alert"}
              >
                {ready.health.healthy
                  ? ready.health.healthyText
                  : ready.health.unhealthyText}
              </p>
              {!!ready.health.problems.length && (
                <ul className="m-0 grid list-disc gap-1 pl-5 text-sm wrap-anywhere">
                  {ready.health.problems.map((problem) => (
                    <li key={problem}>{problem}</li>
                  ))}
                </ul>
              )}
              {ready.health.unavailableText && (
                <p role="alert" className={unhealthyTextClass}>
                  {ready.health.unavailableText}
                </p>
              )}
            </section>
          )}
          <SettingsTabs
            locale={locale}
            selectedKey={ui.selectedKey}
            onSelectionChange={ui.selectTab}
          >
            <SettingsTabPanel id="general" className="grid gap-4" forceMount>
              <SettingsGeneralSection
                model={{
                  ...ready.tabs.general,
                  concurrency: {
                    ...ready.tabs.general.concurrency,
                    onSave: () =>
                      apply(ready.tabs.general.concurrency.onSave()),
                  },
                  matchingThreshold: {
                    ...ready.tabs.general.matchingThreshold,
                    onSave: () =>
                      apply(ready.tabs.general.matchingThreshold.onSave()),
                  },
                }}
              />
              <SettingsBackgroundLoadSection
                model={{
                  ...ready.tabs.backgroundLoad,
                  onSave: () => apply(ready.tabs.backgroundLoad.onSave()),
                }}
              />
            </SettingsTabPanel>
            <SettingsTabPanel id="folders" forceMount>
              <SettingsFoldersSection
                {...ready.tabs.folders}
                output={{
                  ...ready.tabs.folders.output,
                  onReset: (trigger) => {
                    ui.captureOpener("outputReset", trigger);
                    apply(ready.tabs.folders.output.onReset());
                  },
                }}
                template={{
                  ...ready.tabs.folders.template,
                  onSave: () => apply(ready.tabs.folders.template.onSave()),
                }}
                work={{
                  ...ready.tabs.folders.work,
                  onSave: () => apply(ready.tabs.folders.work.onSave()),
                }}
              />
            </SettingsTabPanel>
            <SettingsTabPanel id="tools" className="grid gap-4" forceMount>
              <SettingsToolsRootHeader {...tools.root} />
              <section aria-labelledby="managed-title" className="grid gap-3">
                {tools.token && <SettingsTokenOutlet source={tools.token} />}
                <SettingsToolsCatalogSummary
                  {...tools.catalog}
                  refresh={
                    tools.catalog.refresh && {
                      ...tools.catalog.refresh,
                      error: catalogError,
                      errorRef: ui.catalogAlert,
                    }
                  }
                />
                <SettingsManagedPackageCards
                  {...tools.packages}
                  packages={tools.packages.packages.map((item) => ({
                    ...item,
                    downloadAndVerify: {
                      ...item.downloadAndVerify,
                      onPress: (trigger) => {
                        ui.captureOpener("install", trigger);
                        apply(item.downloadAndVerify.onPress());
                      },
                    },
                  }))}
                />
                <SettingsToolsMoveEditor
                  {...tools.move}
                  error={moveError}
                  errorRef={ui.moveAlert}
                  destination={{
                    ...tools.move.destination,
                    onChange: (value) => {
                      if (review?.kind === "move") dismissReview();
                      tools.move.destination.onChange(value);
                    },
                  }}
                  removeOld={
                    tools.move.removeOld && {
                      checked: tools.move.removeOld.checked,
                      onChange: (value) => {
                        if (review?.kind === "move") dismissReview();
                        tools.move.removeOld?.onChange(value);
                      },
                    }
                  }
                  preflight={{
                    ...tools.move.preflight,
                    onPress: (trigger) => {
                      ui.captureOpener("move", trigger);
                      apply(tools.move.preflight.onPress());
                    },
                  }}
                />
              </section>
            </SettingsTabPanel>
            <SettingsTabPanel id="providers" forceMount>
              <SettingsProvidersSection
                {...ready.tabs.providers}
                actions={{
                  ...ready.tabs.providers.actions,
                  onSaveAndCheckMusicBrainz: () =>
                    apply(
                      ready.tabs.providers.actions.onSaveAndCheckMusicBrainz(),
                    ),
                }}
              />
            </SettingsTabPanel>
            <SettingsTabPanel id="genres" forceMount>
              {ready.tabs.genres && (
                <SettingsGenreOutlet source={ready.tabs.genres} />
              )}
            </SettingsTabPanel>
          </SettingsTabs>
        </>
      )}
      {feedback && (
        <p
          className="m-0 text-sm font-medium text-[var(--error)]"
          ref={ui.feedbackAlert}
          tabIndex={-1}
          role="alert"
        >
          {feedback}
        </p>
      )}
      {lowerNotice && (
        <p className="m-0 text-sm text-[var(--muted)]" role="status">
          {lowerNotice}
        </p>
      )}
      {refresh && (
        <AppButton isDisabled={refresh.disabled} onPress={refresh.onPress}>
          {refresh.label}
        </AppButton>
      )}
      {dialogs.leave && (
        <SettingsLeaveDialog
          {...dialogs.leave}
          dialogRef={ui.leaveDialog}
          actions={{
            ...dialogs.leave.actions,
            save: {
              ...dialogs.leave.actions.save,
              onPress: () => {
                const trigger =
                  settingsNavigationSaveControl(ui.leaveDialog.current) ??
                  ui.heading.current;
                ui.captureOpener("move", trigger);
                ui.captureOpener("outputReset", trigger);
                dialogs.leave?.actions.save.onPress();
              },
            },
          }}
        />
      )}
      {dialogs.conflict && <SettingsConflictDialog {...dialogs.conflict} />}
      {dialogs.outputReset && (
        <SettingsOutputResetDialog {...dialogs.outputReset} />
      )}
      {dialogs.install && <SettingsToolInstallDialog {...dialogs.install} />}
      {dialogs.move && <SettingsToolsMoveReviewDialog {...dialogs.move} />}
    </SettingsPageFrame>
  );
}
