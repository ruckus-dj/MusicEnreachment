import type { AcoustIDModel } from "../../ui/features/AcoustIDKeys";
import type { DemoSettings } from "./settings/SettingsScreen";

export function acoustIDDemo(
  settings: DemoSettings,
  onSettings: (next: DemoSettings) => void,
): AcoustIDModel {
  const hasApplication = settings.hasAcoustIDApplicationKey ?? false;
  const hasUser = settings.hasAcoustIDUserKey ?? false;
  return {
    hasApplication,
    hasUser,
    verified:
      hasApplication && hasUser && settings.acoustIDKeysVerified === true,
    write(change) {
      if (typeof change === "string") {
        onSettings({
          ...settings,
          hasAcoustIDApplicationKey: change !== "application" && hasApplication,
          hasAcoustIDUserKey: change !== "user" && hasUser,
          acoustIDKeysVerified: false,
        });
        return "deleted";
      }
      const application = change.application_key?.trim();
      const user = change.user_key?.trim();
      if (
        (!application && !user) ||
        (!application && !hasApplication) ||
        (!user && !hasUser)
      )
        return "rejected";
      onSettings({
        ...settings,
        hasAcoustIDApplicationKey: true,
        hasAcoustIDUserKey: true,
        acoustIDKeysVerified: true,
      });
      return "saved";
    },
  };
}
