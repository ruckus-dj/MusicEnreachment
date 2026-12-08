import { useState } from "react";
import { navigateHash } from "../../app/hashLocation";
import { meloTrovePaths } from "../../app/MeloTroveRoute";
import type { Locale } from "../../i18n/types";
import { catalogueMessage } from "./catalogueMessages";
import {
  LibraryDeletionControlView,
  type LibraryDeletionControlViewProps,
  type LibraryDeletionKind,
  type LibraryDeletionPreviewModel,
} from "./LibraryDeletionControlView";

export type LibraryDeletionControlModel = Omit<
  LibraryDeletionControlViewProps,
  "locale" | "kind"
>;

type DeletionTrigger = Omit<
  NonNullable<LibraryDeletionControlModel["trigger"]>,
  "onPress"
>;

/** Mounted deletion data and actions, independent of the dialog's visibility. */
export type LibraryMountedDeletionModel = {
  /** Exact target tuple; a change resets the portable dialog session. */
  targetKey: string;
  trigger?: DeletionTrigger;
  operation?: LibraryDeletionControlModel["operation"];
  dialog: Omit<
    LibraryDeletionControlModel["dialog"],
    "open" | "onOpenChange"
  > & {
    cancelLabel: string;
  };
};

/** Mount the host controller only where the fixed deletion control is shown. */
export type LibraryDeletionControlSource = {
  key: string;
  useModel: () => LibraryDeletionControlModel | LibraryMountedDeletionModel;
};

type PreparedDeletion = {
  targetLabel: string;
  scope: string;
  preview: LibraryDeletionPreviewModel;
  confirm: () => "queued";
};

/** A prepared request freezes its domain inputs; the view owns the dialog. */
export type LibraryPreparedDeletionSource = {
  key: string;
  trigger: DeletionTrigger;
  prepare: () => PreparedDeletion;
};

export type LibraryReleaseDeletionSource =
  | LibraryDeletionControlSource
  | LibraryPreparedDeletionSource;

function PreparedDeletionControl({
  locale,
  kind,
  source,
}: {
  locale: Locale;
  kind: LibraryDeletionKind;
  source: LibraryPreparedDeletionSource;
}) {
  const [prepared, setPrepared] = useState<PreparedDeletion>();
  const close = () => setPrepared(undefined);
  return (
    <LibraryDeletionControlView
      locale={locale}
      kind={kind}
      trigger={{
        ...source.trigger,
        onPress: () => setPrepared(source.prepare()),
      }}
      dialog={{
        targetLabel: prepared?.targetLabel ?? "",
        scope: prepared?.scope ?? "",
        preview: prepared?.preview,
        open: prepared !== undefined,
        dismissable: true,
        onOpenChange: (open) => {
          if (!open) close();
        },
        actions: [
          {
            id: "cancel",
            label: catalogueMessage(locale, "cancel"),
            onPress: close,
          },
          {
            id: "confirm",
            label: catalogueMessage(locale, "confirm"),
            danger: true,
            onPress: () => {
              if (!prepared) return;
              const result = prepared.confirm();
              close();
              if (result === "queued") navigateHash(meloTrovePaths.operations);
            },
          },
        ],
      }}
    />
  );
}

function DeletionControl({
  locale,
  kind,
  useModel,
}: {
  locale: Locale;
  kind: LibraryDeletionKind;
  useModel: LibraryDeletionControlSource["useModel"];
}) {
  const model = useModel();
  if ("targetKey" in model)
    return (
      <MountedDeletionControl
        key={model.targetKey}
        model={model}
        locale={locale}
        kind={kind}
      />
    );
  return <LibraryDeletionControlView {...model} locale={locale} kind={kind} />;
}

function MountedDeletionControl({
  model,
  locale,
  kind,
}: {
  model: LibraryMountedDeletionModel;
  locale: Locale;
  kind: LibraryDeletionKind;
}) {
  const [open, setOpen] = useState(false);
  const { operation, trigger, dialog } = model;
  const { cancelLabel, dismissable, actions, ...details } = dialog;
  // Admission consumes the dialog session. Keep the mounted data reader
  // following the operation while closed, including failed-operation retry.
  if (operation && open) setOpen(false);
  const close = () => {
    if (dismissable) setOpen(false);
  };
  return (
    <LibraryDeletionControlView
      locale={locale}
      kind={kind}
      trigger={trigger && { ...trigger, onPress: () => setOpen(true) }}
      operation={operation}
      dialog={{
        ...details,
        open: open && !operation,
        dismissable,
        onOpenChange: (nextOpen) => {
          if (!nextOpen) close();
        },
        actions: [
          {
            id: "cancel",
            label: cancelLabel,
            isDisabled: !dismissable,
            onPress: close,
          },
          ...actions,
        ],
      }}
    />
  );
}

export function LibraryDeletionControlOutlet({
  locale,
  kind,
  source,
}: {
  locale: Locale;
  kind: LibraryDeletionKind;
  source: LibraryReleaseDeletionSource;
}) {
  if ("prepare" in source)
    return (
      <PreparedDeletionControl
        key={source.key}
        locale={locale}
        kind={kind}
        source={source}
      />
    );
  return (
    <DeletionControl
      key={source.key}
      locale={locale}
      kind={kind}
      useModel={source.useModel}
    />
  );
}
