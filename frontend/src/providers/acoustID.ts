import {
  deleteAcoustidApplicationKey,
  deleteAcoustidUserKey,
  setAcoustidKeys,
} from "../api/generated/client";
import type { SetupStateBody } from "../api/generated/client.schemas";
import type {
  AcoustIDModel,
  AcoustIDResult,
} from "../ui/features/AcoustIDKeys";

export function acoustIDModel(
  settings: SetupStateBody["settings"],
  setBusy: (busy: boolean) => void,
  refresh: () => Promise<unknown>,
): AcoustIDModel {
  return {
    hasApplication: settings.has_acoustid_application_key,
    hasUser: settings.has_acoustid_user_key,
    verified: settings.acoustid_keys_verified,
    async write(change): Promise<AcoustIDResult> {
      setBusy(true);
      try {
        const { status } =
          change === "application"
            ? await deleteAcoustidApplicationKey()
            : change === "user"
              ? await deleteAcoustidUserKey()
              : await setAcoustidKeys(change);
        if (status === 409) {
          await refresh().catch(() => {});
          return "conflict";
        }
        if (status === 422) return "rejected";
        if (status === 502) return "unavailable";
        if (status !== 204) return "failed";
        try {
          await refresh();
        } catch {
          return "refreshFailed";
        }
        return typeof change === "string" ? "deleted" : "saved";
      } catch {
        // Never expose diagnostics from a request carrying credentials.
        return "failed";
      } finally {
        setBusy(false);
      }
    },
  };
}
