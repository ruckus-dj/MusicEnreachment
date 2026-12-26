import { type ComponentProps, useLayoutEffect, useRef } from "react";
import { navigateHash } from "../../app/hashLocation";
import {
  LocalReleaseEditor,
  type LocalReleaseEditorProps,
} from "../local-release/LocalReleaseEditor";
import type { LocalReleaseDraft } from "../local-release/localReleaseFormModel";
import { matchingMessage } from "../matching/matchingWorkspaceMessages";
import type { MountedIncomingModel } from "./IncomingModelSource";
import {
  type IncomingMatchingRoute,
  incomingGroupMatchingHref,
  incomingGroupsListHref,
} from "./incomingGroupsRoute";

function IncomingCreationFallbackView({
  backHref,
  backLabel,
  feedback,
}: {
  backHref: string;
  backLabel: string;
  feedback: { kind: "loading" | "error"; message: string };
}) {
  return (
    <section className="space-y-2">
      <a href={backHref} className="underline">
        {backLabel}
      </a>
      <p role={feedback.kind === "loading" ? "status" : "alert"}>
        {feedback.message}
      </p>
    </section>
  );
}

/** Canonical Local release editor data, as the creation slot expects it. */
type IncomingCreationEditorModel = LocalReleaseEditorProps;

/**
 * A typed creation fallback: the selected group or its files are not ready, so
 * the slot shows back navigation and loading/error feedback instead of an editor.
 */
type IncomingCreationFallbackModel = ComponentProps<
  typeof IncomingCreationFallbackView
>;

/**
 * Pure creation data owned by a host. `key` is the incoming group identity, so a
 * different group remounts the editor; the same group keeps its drafts mounted.
 */
type IncomingCreationModel =
  | {
      kind: "editor";
      key: string;
      editor: IncomingCreationEditorModel;
    }
  | {
      kind: "fallback";
      fallback: IncomingCreationFallbackModel;
    };

/**
 * The portable tree calls this host data hook only while the creation editor
 * is mounted. Keep the hook implementation stable for the same key.
 */
type IncomingCreationModelHook =
  MountedIncomingModel<IncomingCreationEditorModel> & {
    kind: "editor";
    /** Incoming group identity; a different group remounts the controller. */
    key: string;
  };

/** Pure creation model, or a mounted host controller that supplies one. */
export type IncomingCreationSource =
  | IncomingCreationModel
  | IncomingCreationModelHook;

export type IncomingCreationSelection = {
  kind: "local" | "prepare";
  id: string;
};

type CommandResult<T> = T | undefined | Promise<T | undefined>;

export type IncomingCreationEditorData = {
  editor: Omit<
    LocalReleaseEditorProps,
    "locale" | "onUseRelease" | "onSave" | "onCancel"
  >;
  useRelease: (id: string) => CommandResult<IncomingCreationSelection>;
  saveRelease: (draft: LocalReleaseDraft) => CommandResult<string>;
};

export type IncomingCreationResult =
  | { kind: "missing" }
  | { kind: "loading" | "error"; message: string; backLabel?: string }
  | ({ kind: "editor" } & IncomingCreationEditorData)
  | { kind: "mountedEditor"; useEditorData: () => IncomingCreationEditorData };

export type IncomingCreationData = {
  locale: LocalReleaseEditorProps["locale"];
  useCreationData: (request: { groupId: string }) => IncomingCreationResult;
};

/** Route decisions belong to the creation slot, not to the catalog commands. */
export function IncomingCreationRouteOutlet({
  route,
  data: { locale, useCreationData },
}: {
  route: IncomingMatchingRoute;
  data: IncomingCreationData;
}) {
  const result = useCreationData({ groupId: route.groupId });
  if (result.kind === "mountedEditor")
    return (
      <MountedCreationRouteEditor
        useEditorData={result.useEditorData}
        locale={locale}
        route={route}
      />
    );
  if (result.kind === "editor")
    return (
      <CreationRouteEditor editorData={result} locale={locale} route={route} />
    );
  const feedback =
    result.kind === "missing"
      ? {
          kind: "error" as const,
          message: matchingMessage(locale, "groupNotFound"),
        }
      : result;
  return (
    <IncomingCreationFallbackView
      backHref={
        result.kind === "missing"
          ? incomingGroupMatchingHref(route.groupId)
          : returnHref(route)
      }
      backLabel={
        (result.kind !== "missing" && result.backLabel) ||
        matchingMessage(locale, "backToIncoming")
      }
      feedback={feedback}
    />
  );
}

function returnHref({
  groupId,
  releaseId,
  localReleaseId,
  prepareReleaseId,
}: IncomingMatchingRoute) {
  return incomingGroupMatchingHref(groupId, releaseId, {
    localReleaseId,
    prepareReleaseId,
  });
}

type CreationRouteEditorProps = {
  route: IncomingMatchingRoute;
  locale: IncomingCreationData["locale"];
  editorData: IncomingCreationEditorData;
};

function MountedCreationRouteEditor({
  useEditorData,
  ...props
}: Omit<CreationRouteEditorProps, "editorData"> & {
  useEditorData: () => IncomingCreationEditorData;
}) {
  const editorData = useEditorData();
  return <CreationRouteEditor {...props} editorData={editorData} />;
}

function CreationRouteEditor({
  route,
  locale,
  editorData,
}: CreationRouteEditorProps) {
  const { groupId, releaseId, localReleaseId, prepareReleaseId } = route;
  const active = useRef<object | undefined>(undefined);
  useLayoutEffect(() => {
    active.current = { groupId, releaseId, localReleaseId, prepareReleaseId };
    return () => {
      active.current = undefined;
    };
  }, [groupId, releaseId, localReleaseId, prepareReleaseId]);

  const { editor, useRelease: selectRelease, saveRelease } = editorData;

  function navigateWhenCurrent<T>(
    run: () => CommandResult<T>,
    href: (accepted: T) => string,
  ) {
    const origin = active.current;
    const hash = window.location.hash;
    const complete = (accepted: T | undefined) => {
      if (
        accepted !== undefined &&
        origin === active.current &&
        hash === window.location.hash
      )
        navigateHash(href(accepted), true);
    };
    const result = run();
    if (result instanceof Promise) return result.then(complete);
    complete(result);
  }

  return (
    <LocalReleaseEditor
      {...editor}
      locale={locale}
      onUseRelease={(id) =>
        void navigateWhenCurrent(
          () => selectRelease(id),
          (accepted) =>
            accepted.kind === "local"
              ? incomingGroupMatchingHref(groupId, undefined, {
                  localReleaseId: accepted.id,
                })
              : incomingGroupMatchingHref(groupId, releaseId, {
                  prepareReleaseId: accepted.id,
                }),
        )
      }
      onSave={(draft) =>
        navigateWhenCurrent(
          () => saveRelease(draft),
          (id) =>
            editor.groupDraft
              ? incomingGroupsListHref()
              : incomingGroupMatchingHref(groupId, undefined, {
                  localReleaseId: id,
                }),
        )
      }
      onCancel={() => navigateHash(returnHref(route), true)}
    />
  );
}

function MountedCreationEditor({
  useModel,
}: MountedIncomingModel<IncomingCreationEditorModel>) {
  const model = useModel();
  return <LocalReleaseEditor {...model} />;
}

/** The creation slot: pure editor data, a live controller, or a typed fallback. */
export function IncomingCreationOutlet({
  source,
}: {
  source: IncomingCreationSource;
}) {
  if (source.kind === "fallback") {
    return <IncomingCreationFallbackView {...source.fallback} />;
  }
  if ("useModel" in source) {
    return (
      <MountedCreationEditor key={source.key} useModel={source.useModel} />
    );
  }
  return <LocalReleaseEditor key={source.key} {...source.editor} />;
}
