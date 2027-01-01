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

export type AcoustIDReadback = Partial<
  Pick<
    SetupStateBody["settings"],
    | "has_acoustid_application_key"
    | "has_acoustid_user_key"
    | "acoustid_keys_verified"
  >
>;

export function acoustIDModel(
  settings: SetupStateBody["settings"],
  setBusy: (busy: boolean) => void,
  refresh: () => Promise<unknown>,
  onUnread: (patch: AcoustIDReadback) => void,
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
          await refresh().catch(() =>
            onUnread({ acoustid_keys_verified: false }),
          );
          return "conflict";
        }
        if (status === 422) return "rejected";
        if (status === 502) return "unavailable";
        if (status !== 204) return "failed";
        try {
          await refresh();
        } catch {
          // A 204 confirms the mutation even if readback failed. Only apply
          // facts proved by that response. Never keep draft keys in the host.
          if (change === "application") {
            onUnread({
              has_acoustid_application_key: false,
              acoustid_keys_verified: false,
            });
          } else if (change === "user") {
            onUnread({
              has_acoustid_user_key: false,
              acoustid_keys_verified: false,
            });
          } else {
            onUnread({
              has_acoustid_application_key: true,
              has_acoustid_user_key: true,
              acoustid_keys_verified: true,
            });
          }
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
