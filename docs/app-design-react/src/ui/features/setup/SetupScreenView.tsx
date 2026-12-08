import {
  type ComponentProps,
  type ComponentType,
  useRef,
  useState,
} from "react";
import { AppButton } from "../../components/AppButton";
import { GitHubTokenFormView } from "../tools/GitHubTokenFormView";
import {
  completedInstallText,
  OperationProgressView,
  type OperationProgressViewProps,
} from "./OperationProgressView";
import { SetupDirectoryStepBody } from "./SetupDirectoryFields";
import { SetupFeedbackView } from "./SetupFeedbackView";
import { SetupGenreCatalogView } from "./SetupGenreCatalogView";
import { SetupAcoustIDView, SetupProvidersView } from "./SetupProvidersView";
import { SetupPublicationOptions } from "./SetupPublicationOptions";
import { SetupSummaryView } from "./SetupSummaryView";
import {
  type SetupToolCard,
  SetupToolCardsView,
  type SetupToolCardsViewProps,
  type SetupToolKind,
} from "./SetupToolCardsView";
import { SetupToolConfirmationView } from "./SetupToolConfirmationView";
import {
  SetupPlatformStep,
  type SetupPlatformStepProps,
  SetupWizard,
} from "./SetupWizard";
import {
  type SetupFeedback,
  setupFeedbackText,
  setupMessages,
} from "./setupMessages";
import type {
  SetupConfirmInstallOutcome,
  SetupDownload,
  SetupInstallOutcome,
  SetupInstallPlan,
  SetupLiveWorkflow,
  SetupWorkflow,
} from "./setupWorkflow";
import {
  type SetupAlertFocusKey,
  useSetupAlertFocus,
} from "./useSetupAlertFocus";
import { useSetupLiveWorkflow } from "./useSetupLiveWorkflow";
import { useSetupTriggerFocus } from "./useSetupTriggerFocus";
import { useSetupWorkflow } from "./useSetupWorkflow";

export type SetupScreenWizardView = {
  step: number;
  help?: string;
  error?: string;
  notice?: string;
  pending?: boolean;
  nextDisabled: boolean;
  backDisabled?: boolean;
  onBack: () => void;
  onNext: () => void;
};

type SetupScreenCompletedOperationView = Pick<
  NonNullable<OperationProgressViewProps["snapshot"]>,
  "kind" | "tool"
> & { id: string };

type SetupStepError = {
  text: string;
  focusKey?: SetupAlertFocusKey;
};

export type SetupManagedToolCard =
  | Extract<SetupToolCard, { state: "ready" }>
  | Omit<Extract<SetupToolCard, { state: "install" }>, "action">;

export type SetupScreenToolsStepView = {
  locale: "en" | "ru";
  description?: string;
  refresh?: {
    onPress: () => void;
  };
  completed?: readonly SetupScreenCompletedOperationView[];
  operations?: readonly {
    id: string;
    source: SetupStepSource<OperationProgressViewProps>;
  }[];
  error?: SetupFeedback;
  /** A newly discovered conflicting installation also needs attention. */
  installationConflict?: boolean;
  operationError?: {
    feedback: SetupFeedback;
    onRetry: () => void;
  };
  loadingOperations?: boolean;
  pending?: boolean;
  token?: ComponentProps<typeof GitHubTokenFormView>;
  managed?: {
    cards: {
      tools: readonly SetupManagedToolCard[];
      nextTool?: SetupToolKind;
      installDisabled?: boolean;
    };
    /** A change invalidates both visible and in-flight approval evidence. */
    revision?: string;
    requestInstall: (
      kind: SetupToolKind,
    ) => SetupInstallOutcome | Promise<SetupInstallOutcome>;
    confirmInstall: (
      plan: SetupInstallPlan,
    ) => SetupConfirmInstallOutcome | Promise<SetupConfirmInstallOutcome>;
    downloads?: readonly SetupDownload[];
    token?: {
      simulatedCopy?: ComponentProps<
        typeof GitHubTokenFormView
      >["simulatedCopy"];
      hasToken: boolean;
      save: (draft: string) => boolean;
      remove: () => void;
    };
  };
};

export type SetupScreenMetadataStepView = {
  providers: Omit<ComponentProps<typeof SetupProvidersView>, "acoustID">;
  acoustID?: SetupStepSource<ComponentProps<typeof SetupAcoustIDView>>;
  acoustIDCommands?: {
    hasKey: boolean;
    verified: boolean;
    save: (draft: string) => boolean;
    remove: () => void;
  };
  invalidConfiguration?: boolean;
  error?: SetupStepError;
};

export type SetupScreenPublicationStepView = {
  directory: ComponentProps<typeof SetupDirectoryStepBody>;
  options: ComponentProps<typeof SetupPublicationOptions>;
  genres: ComponentProps<typeof SetupGenreCatalogView>;
  metadata?: SetupStepSource<SetupScreenMetadataStepView>;
};

type SetupPublicationStepLayoutProps = Omit<
  SetupScreenPublicationStepView,
  "genres"
> & {
  genres: SetupStepSource<SetupScreenPublicationStepView["genres"]>;
};

export type SetupScreenSummaryStepView = ComponentProps<
  typeof SetupSummaryView
>;

type SetupStepHookSource<Model> = {
  /** Called only while this outlet is mounted. Keep the hook layout stable for a given key. */
  useModel: () => Model;
  /** Change to reset the mounted step's hook state and effects. */
  key?: string | number;
};

export type SetupStepSource<Model> = Model | SetupStepHookSource<Model>;

type SetupScreenContent = {
  locale: "en" | "ru";
  platform?: SetupPlatformStepProps;
  directories: ComponentProps<typeof SetupDirectoryStepBody>;
  tools?: SetupStepSource<SetupScreenToolsStepView>;
  publication: SetupPublicationStepLayoutProps;
  summary?: SetupStepSource<SetupScreenSummaryStepView>;
  summaryRecheck?: {
    label: string;
    disabled?: boolean;
    onPress: () => void;
  };
};

export type SetupScreenLayoutProps = SetupScreenContent & {
  wizard: SetupScreenWizardView;
};

export type SetupWorkflowViewProps = Omit<
  SetupScreenContent,
  "publication" | "summary" | "summaryRecheck"
> & {
  workflow: SetupWorkflow;
  publication: Omit<SetupScreenPublicationStepView, "directory"> & {
    directory: Omit<SetupScreenPublicationStepView["directory"], "fields"> & {
      fields: readonly (Omit<
        SetupScreenPublicationStepView["directory"]["fields"][number],
        "onSelect"
      > & {
        onSelect: (path: string) => boolean;
      })[];
    };
  };
  summaryValues: SetupScreenSummaryStepView["values"];
};

export type SetupScreenViewProps =
  | SetupScreenLayoutProps
  | SetupWorkflowViewProps
  | SetupLiveViewProps;

export type SetupLiveViewProps = Omit<
  SetupScreenLayoutProps,
  "wizard" | "summaryRecheck"
> & {
  liveWorkflow: SetupLiveWorkflow;
};

type SetupInstallReview = {
  revision: string | undefined;
  generation: number;
  plan?: SetupInstallPlan;
  confirmError?: SetupFeedback;
  requestError?: SetupFeedback;
  installIssue?: SetupFeedback;
};

/** Tools step content and focus management shared by both hosts. */
function SetupToolsStepBody({
  locale,
  description,
  refresh,
  completed,
  operations,
  error,
  installationConflict,
  operationError,
  loadingOperations,
  pending,
  token,
  managed,
}: SetupScreenToolsStepView) {
  const triggerFocus = useSetupTriggerFocus();
  const alert = useRef<HTMLParagraphElement>(null);
  const operationAlert = useRef<HTMLParagraphElement>(null);
  const [review, setReview] = useState<SetupInstallReview>({
    revision: managed?.revision,
    generation: 0,
  });
  if (review.revision !== managed?.revision) {
    setReview({
      ...review,
      revision: managed?.revision,
      generation: review.generation + 1,
      plan: undefined,
      confirmError: undefined,
    });
  }
  const installPlan =
    review.revision === managed?.revision ? review.plan : undefined;
  const invalidateReview = () => {
    setReview((current) => ({
      ...current,
      generation: current.generation + 1,
      plan: undefined,
      confirmError: undefined,
    }));
  };
  const updateReview = (
    update: Partial<Omit<SetupInstallReview, "revision" | "generation">>,
  ) => {
    setReview((current) =>
      current.generation === review.generation
        ? { ...current, ...update }
        : current,
    );
  };
  const copy = setupMessages[locale];
  const managedCards: SetupToolCardsViewProps | undefined = managed
    ? {
        locale,
        nextTool: managed.cards.nextTool,
        tools: managed.cards.tools.map((tool) =>
          tool.state !== "install"
            ? tool
            : {
                ...tool,
                pending: tool.pending || pending,
                onSelect: (identity) => {
                  if (managed.revision !== undefined) invalidateReview();
                  tool.onSelect(identity);
                },
                action: {
                  disabled:
                    !!managed.cards.installDisabled ||
                    !tool.selected ||
                    !!tool.pending ||
                    !!pending ||
                    !!installPlan,
                  onPress: async () => {
                    updateReview({ requestError: undefined });
                    const outcome = await managed.requestInstall(tool.kind);
                    updateReview({
                      installIssue:
                        outcome.kind === "missingPath"
                          ? { kind: "message", key: "missingPath" }
                          : undefined,
                      plan:
                        outcome.kind === "conflicts" ? outcome.plan : undefined,
                      requestError:
                        outcome.kind === "rejected"
                          ? outcome.feedback
                          : undefined,
                    });
                  },
                },
              },
        ),
      }
    : undefined;
  const feedback = error ?? review.requestError;
  useSetupAlertFocus(alert, feedback);
  useSetupAlertFocus(alert, installationConflict);
  useSetupAlertFocus(operationAlert, operationError?.feedback);
  return (
    <div>
      {description && <p>{description}</p>}
      {refresh && (
        <AppButton
          isDisabled={pending}
          onPress={() => {
            updateReview({ requestError: undefined });
            refresh.onPress();
          }}
        >
          {copy.toolCatalogRefresh}
        </AppButton>
      )}
      {managedCards && (
        <SetupToolCardsView
          {...managedCards}
          onInstallTrigger={triggerFocus.capture}
        />
      )}
      {managed && installPlan && (
        <SetupToolConfirmationView
          {...installPlan}
          title={copy.confirmOverwrite}
          packageName={copy[installPlan.kind]}
          confirmLabel={copy.confirmOverwriteButton}
          cancelLabel={copy.cancel}
          busy={pending}
          busyLabel={copy.startingToolDownload}
          error={
            review.confirmError &&
            setupFeedbackText(review.confirmError, locale)
          }
          onConfirm={async () => {
            updateReview({ confirmError: undefined, requestError: undefined });
            const outcome = await managed.confirmInstall(installPlan);
            if (outcome.kind === "started") updateReview({ plan: undefined });
            if (outcome.kind === "rejected")
              updateReview({ confirmError: outcome.feedback });
          }}
          onCancel={() => {
            invalidateReview();
            triggerFocus.restore();
          }}
        />
      )}
      {managed?.downloads
        ?.filter((download) => download.status === "succeeded")
        .map((download) => (
          <SetupDownloadFeedback
            key={download.id}
            locale={locale}
            download={download}
          />
        ))}
      {managed?.downloads
        ?.filter((download) => download.status !== "succeeded")
        .map((download) => (
          <SetupDownloadFeedback
            key={download.id}
            locale={locale}
            download={download}
          />
        ))}
      {completed?.map((item) => (
        <p
          key={item.id}
          role="status"
          className="wrap-anywhere bg-[var(--accent-soft)] p-2 my-2"
        >
          {completedInstallText(item, locale)}
        </p>
      ))}
      {operations?.map(({ id, source }) => (
        <SetupOperationOutlet key={id} source={source} />
      ))}
      {(feedback || installationConflict) && (
        <SetupFeedbackView
          error={
            feedback
              ? setupFeedbackText(feedback, locale)
              : copy.multipleReadyTools
          }
          errorRef={alert}
        />
      )}
      {operationError && (
        <div>
          <SetupFeedbackView
            error={setupFeedbackText(operationError.feedback, locale)}
            errorRef={operationAlert}
          />
          <AppButton
            isDisabled={loadingOperations}
            onPress={operationError.onRetry}
          >
            {copy.retryOperations}
          </AppButton>
        </div>
      )}
      <SetupFeedbackView
        pending={loadingOperations ? copy.loadingOperations : null}
      />
      <SetupFeedbackView pending={pending ? copy.requestInProgress : null} />
      {token && <GitHubTokenFormView {...token} />}
      {managed?.token && <SetupTokenForm {...managed.token} locale={locale} />}
      {managed && review.installIssue && (
        <SetupFeedbackView
          notice={setupFeedbackText(review.installIssue, locale)}
        />
      )}
    </div>
  );
}

function SetupDownloadFeedback({
  locale,
  download,
}: {
  locale: SetupScreenViewProps["locale"];
  download: SetupDownload;
}) {
  const copy = setupMessages[locale];
  const target = `${copy[download.kind]} ${download.release}`;
  if (download.status === "succeeded")
    return (
      <p
        role="status"
        className="wrap-anywhere bg-[var(--accent-soft)] p-2 my-2"
      >
        {target} — {copy.downloadInstalled}
      </p>
    );
  const stage =
    download.status === "queued"
      ? copy.downloadWaiting
      : download.status === "failed"
        ? copy.downloadFailed
        : download.phase === "download"
          ? copy.downloadDownloading
          : copy.downloadExtracting;
  const label = `${target} — ${stage}`;
  const progress =
    download.status !== "running"
      ? undefined
      : download.percent === undefined
        ? { kind: "indeterminate" as const, label }
        : {
            kind: "determinate" as const,
            label,
            value: download.percent,
            max: 100,
            text: new Intl.NumberFormat(locale, {
              style: "percent",
              maximumFractionDigits: 0,
            }).format(download.percent / 100),
          };
  return (
    <OperationProgressView
      locale={locale}
      status={{ text: target, stage, progress }}
      failure={download.status === "failed" ? copy.staleInstall : undefined}
    />
  );
}

function SetupTokenForm({
  locale,
  hasToken,
  simulatedCopy,
  save,
  remove,
}: NonNullable<NonNullable<SetupScreenToolsStepView["managed"]>["token"]> & {
  locale: SetupScreenViewProps["locale"];
}) {
  const [draft, setDraft] = useState("");
  const [saved, setSaved] = useState(false);
  return (
    <GitHubTokenFormView
      locale={locale}
      hasToken={hasToken}
      {...(simulatedCopy
        ? { simulated: true as const, simulatedCopy }
        : { simulated: false as const })}
      draft={draft}
      saved={saved}
      busy={false}
      error={null}
      onDraftChange={(value) => {
        setDraft(value);
        setSaved(false);
      }}
      onSave={() => {
        if (!save(draft)) return;
        setDraft("");
        setSaved(true);
      }}
      onRemove={() => {
        remove();
        setDraft("");
        setSaved(false);
      }}
    />
  );
}

/** Provider forms and feedback focus shared by both hosts. */
function SetupMetadataStepBody({
  providers,
  acoustID,
  acoustIDCommands,
  invalidConfiguration,
  error,
}: SetupScreenMetadataStepView) {
  const alert = useRef<HTMLParagraphElement>(null);
  useSetupAlertFocus(alert, error?.focusKey);
  return (
    <>
      <SetupProvidersView
        {...providers}
        verificationError={
          invalidConfiguration
            ? setupMessages[providers.locale].invalidProvider
            : providers.verificationError
        }
        acoustID={
          acoustIDCommands ? (
            <SetupAcoustIDDraft
              locale={providers.locale}
              {...acoustIDCommands}
            />
          ) : acoustID ? (
            <SetupAcoustIDOutlet source={acoustID} />
          ) : undefined
        }
      />
      {error && (
        <p role="alert" ref={alert} tabIndex={-1}>
          {error.text}
        </p>
      )}
    </>
  );
}

function SetupAcoustIDDraft({
  locale,
  hasKey,
  verified,
  save,
  remove,
}: NonNullable<SetupScreenMetadataStepView["acoustIDCommands"]> & {
  locale: SetupScreenViewProps["locale"];
}) {
  const [draft, setDraft] = useState("");
  const [notice, setNotice] = useState<"saved" | "deleted">();
  return (
    <SetupAcoustIDView
      locale={locale}
      draft={draft}
      hasKey={hasKey}
      verified={verified}
      notice={notice}
      onDraftChange={setDraft}
      onSave={() => {
        if (!save(draft)) return;
        setDraft("");
        setNotice("saved");
      }}
      onDelete={() => {
        remove();
        setDraft("");
        setNotice("deleted");
      }}
    />
  );
}

/** Pure publication step content shared by both trees. */
function SetupPublicationStepBody({
  directory,
  options,
  genres,
  metadata,
}: SetupPublicationStepLayoutProps) {
  return (
    <div className="grid gap-3">
      <SetupDirectoryStepBody {...directory} />
      <SetupPublicationOptions {...options} />
      {metadata && <SetupMetadataOutlet source={metadata} />}
      <SetupGenreCatalogOutlet source={genres} />
    </div>
  );
}

function createStepOutlet<Model extends object>(View: ComponentType<Model>) {
  function HookView({ useModel }: SetupStepHookSource<Model>) {
    const model = useModel();
    return <View {...model} />;
  }

  return function StepOutlet({ source }: { source: SetupStepSource<Model> }) {
    return "useModel" in source ? (
      <HookView key={source.key} useModel={source.useModel} />
    ) : (
      <View {...source} />
    );
  };
}

const SetupToolsOutlet = createStepOutlet(SetupToolsStepBody);
const SetupSummaryOutlet = createStepOutlet(SetupSummaryView);
const SetupMetadataOutlet = createStepOutlet(SetupMetadataStepBody);
const SetupGenreCatalogOutlet = createStepOutlet(SetupGenreCatalogView);
const SetupAcoustIDOutlet = createStepOutlet(SetupAcoustIDView);
const SetupOperationOutlet = createStepOutlet(OperationProgressView);

/**
 * Setup screen composition. The view renders supplied data and commands,
 * mounts lazy reads in the established order and owns DOM focus.
 */
export function SetupScreenView(props: SetupScreenViewProps) {
  if ("liveWorkflow" in props) return <SetupLiveView {...props} />;
  return "workflow" in props ? (
    <SetupWorkflowView {...props} />
  ) : (
    <SetupScreenLayout {...props} />
  );
}

function SetupLiveView(props: SetupLiveViewProps) {
  return <SetupScreenLayout {...useSetupLiveWorkflow(props)} />;
}

function SetupWorkflowView(props: SetupWorkflowViewProps) {
  return <SetupScreenLayout {...useSetupWorkflow(props)} />;
}

function SetupScreenLayout({
  locale,
  wizard,
  platform,
  directories,
  tools,
  publication,
  summary,
  summaryRecheck,
}: SetupScreenLayoutProps) {
  const copy = setupMessages[locale];
  const help = [
    copy.toolsDirectoryHelp,
    copy.toolsHelp,
    `${copy.publicationHelp} ${copy.metadataHelp}`,
    copy.summaryHelp,
  ][wizard.step];
  return (
    <SetupWizard
      locale={locale}
      step={wizard.step}
      help={wizard.help ?? help}
      error={wizard.error}
      notice={wizard.notice}
      pending={wizard.pending}
      onBack={wizard.onBack}
      onNext={wizard.onNext}
      nextDisabled={wizard.nextDisabled}
      backDisabled={wizard.backDisabled}
    >
      {wizard.step === 0 && (
        <>
          {platform && <SetupPlatformStep {...platform} />}
          <SetupDirectoryStepBody {...directories} />
        </>
      )}
      {wizard.step === 1 && tools && <SetupToolsOutlet source={tools} />}
      {wizard.step === 2 && <SetupPublicationStepBody {...publication} />}
      {wizard.step === 3 && (
        <div>
          {summary && <SetupSummaryOutlet source={summary} />}
          {summaryRecheck && (
            <AppButton
              isDisabled={summaryRecheck.disabled}
              onPress={summaryRecheck.onPress}
            >
              {summaryRecheck.label}
            </AppButton>
          )}
        </div>
      )}
    </SetupWizard>
  );
}
