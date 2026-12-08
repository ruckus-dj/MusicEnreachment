import { useState } from "react";
import { AppButton } from "../../components/AppButton";
import { settingsMessages } from "./settingsFormMessages";
import {
  type SettingsDraftConflict,
  settingsConflictLabel,
} from "./settingsInteractions";

export function SettingsDraftConflictItem({
  locale,
  conflict,
  generation,
}: {
  locale: "en" | "ru";
  conflict: SettingsDraftConflict;
  generation: number;
}) {
  const [dismissedGeneration, setDismissedGeneration] = useState<number>();
  if (dismissedGeneration === generation) return null;
  const copy = settingsMessages[locale];
  const label = settingsConflictLabel(locale, conflict.group);
  const withLabel = (template: string) => template.replace("{label}", label);
  return (
    <SettingsDraftConflictNotice
      label={withLabel(copy.settingsConflict)}
      announcement="status"
      disabled={conflict.disabled}
      summary={`${withLabel(copy.changedSavedValue)} ${conflict.savedValue}.${conflict.inactiveProviderDraft ? ` ${copy.inactiveMusicBrainzDraft}` : ""}`}
      takeSaved={{
        label: withLabel(copy.takeSavedValue),
        onPress: conflict.takeSaved,
      }}
      continueEditing={{
        label: withLabel(copy.continueEditing),
        onPress: () => setDismissedGeneration(generation),
      }}
    />
  );
}

function SettingsDraftConflictNotice({
  summary,
  label,
  announcement,
  takeSaved,
  continueEditing,
  disabled,
}: {
  summary: string;
  label?: string;
  announcement: "alert" | "status";
  takeSaved: { label: string; onPress: () => void };
  continueEditing: { label: string; onPress: () => void };
  disabled?: boolean;
}) {
  return (
    <section
      aria-label={label}
      className="grid gap-2 rounded border border-[var(--warning)] bg-[var(--warning-soft)] p-3"
      role={announcement}
    >
      <p className="m-0 wrap-anywhere">{summary}</p>
      <div className="flex flex-wrap gap-2">
        <AppButton isDisabled={disabled} onPress={takeSaved.onPress}>
          {takeSaved.label}
        </AppButton>
        <AppButton isDisabled={disabled} onPress={continueEditing.onPress}>
          {continueEditing.label}
        </AppButton>
      </div>
    </section>
  );
}
