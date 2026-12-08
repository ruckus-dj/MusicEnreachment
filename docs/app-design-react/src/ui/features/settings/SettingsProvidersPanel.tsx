import { useRef, useState } from "react";
import {
  type SettingsProvidersActions,
  SettingsProvidersSection,
  type SettingsProvidersSnapshot,
} from "./SettingsProvidersSection";

/** Whether the write was accepted, independently of any follow-up refresh. */
type KeyWriteOutcome = boolean | Promise<boolean>;

export type SettingsProvidersPanelModel = {
  locale: "en" | "ru";
  snapshot: Omit<SettingsProvidersSnapshot, "acoustID"> & {
    acoustID: { hasKey: boolean };
  };
  actions: Omit<
    SettingsProvidersActions,
    | "onAcoustIDApplicationKeyChange"
    | "onSaveAcoustIDApplicationKey"
    | "onDeleteAcoustIDApplicationKey"
  > & {
    onSaveAcoustIDApplicationKey: (key: string) => KeyWriteOutcome;
    onDeleteAcoustIDApplicationKey: () => KeyWriteOutcome;
  };
};

/** Keep the write-only field in memory, never in the provider's saved snapshot. */
export function SettingsProvidersPanel({
  locale,
  snapshot,
  actions,
}: SettingsProvidersPanelModel) {
  const [key, setKey] = useState("");
  const revision = useRef(0);
  const writeKey = (command: () => KeyWriteOutcome) => {
    const submitted = revision.current;
    const clearIfAccepted = (accepted: boolean) => {
      if (accepted && submitted === revision.current) setKey("");
    };
    const outcome = command();
    if (typeof outcome === "boolean") clearIfAccepted(outcome);
    else void outcome.then(clearIfAccepted);
  };
  return (
    <SettingsProvidersSection
      locale={locale}
      snapshot={{
        ...snapshot,
        acoustID: { ...snapshot.acoustID, applicationKey: key },
      }}
      actions={{
        ...actions,
        onAcoustIDApplicationKeyChange: (value) => {
          revision.current++;
          setKey(value);
        },
        onSaveAcoustIDApplicationKey: () =>
          writeKey(() => actions.onSaveAcoustIDApplicationKey(key)),
        onDeleteAcoustIDApplicationKey: () =>
          writeKey(actions.onDeleteAcoustIDApplicationKey),
      }}
    />
  );
}
