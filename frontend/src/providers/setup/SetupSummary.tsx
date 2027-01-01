import { useEffect, useState } from "react";
import { listInstallations } from "../../api/generated/client";
import type {
  InstallationResponse,
  SetupStateBody,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import { acoustIDStatus } from "../../ui/features/AcoustIDKeys";
import type { SetupScreenSummaryStepView } from "../../ui/features/setup/SetupScreenView";
import type { SetupSummaryTool } from "../../ui/features/setup/SetupSummaryView";
import {
  type SetupFeedback,
  setupFeedback,
  setupFeedbackText,
  setupHttpError,
  setupMessages,
} from "../../ui/features/setup/setupMessages";

function toolStatus(
  tool: InstallationResponse | undefined,
  loading: boolean,
): SetupSummaryTool {
  if (loading) return { state: "loading" };
  if (!tool) return { state: "unknown" };
  if (tool.active && tool.state === "ready" && tool.verified_at && tool.version)
    return { state: "ready", version: tool.version };
  return { state: "notReady", installationState: tool.state };
}

export function useSetupSummaryModel(
  state: SetupStateBody,
): SetupScreenSummaryStepView {
  const { locale } = useI18n();
  const messages = setupMessages[locale];
  const [installations, setInstallations] = useState<InstallationResponse[]>(
    [],
  );
  const [loading, setLoading] = useState(true);
  const [inventoryError, setInventoryError] = useState<SetupFeedback | null>(
    null,
  );
  const ffmpegID = state.settings.active_ffmpeg_installation_id || "";
  const fpcalcID = state.settings.active_fpcalc_installation_id || "";

  useEffect(() => {
    let current = true;
    setLoading(true);
    setInventoryError(null);
    setInstallations([]);
    void listInstallations(undefined, { cache: "no-store" })
      .then((response) => {
        if (response.status !== 200) throw setupHttpError(response);
        if (current) setInstallations(response.data.installations || []);
      })
      .catch((reason: unknown) => {
        if (current)
          setInventoryError(setupFeedback(reason, "toolsInventoryLoadError"));
      })
      .finally(() => {
        if (current) setLoading(false);
      });
    return () => {
      current = false;
    };
  }, []);

  const ffmpeg = installations.find((item) => item.id === ffmpegID);
  const fpcalc = installations.find((item) => item.id === fpcalcID);
  return {
    locale,
    status: {
      healthy: state.configuration_health.healthy,
      problems: state.configuration_health.problems ?? [],
    },
    values: {
      publication: {
        directory: state.settings.output_directory,
        format: state.settings.publication_format,
        removeSources: state.settings.publication_remove_sources,
        autoCompleteAlbums: state.settings.publication_auto_complete_albums,
      },
      tools: {
        ffmpeg: toolStatus(ffmpeg, loading),
        fpcalc: toolStatus(fpcalc, loading),
        notice: inventoryError
          ? `${messages.toolsInventoryUnavailable}${setupFeedbackText(inventoryError, locale)}`
          : undefined,
      },
      metadata: {
        musicbrainz: {
          verified: Boolean(state.settings.musicbrainz_verified_at),
          endpoint:
            state.settings.musicbrainz_mode === "self-hosted"
              ? state.settings.musicbrainz_base_url
              : undefined,
        },
        lrclibEnabled: state.settings.lrclib_enabled,
        acoustID: acoustIDStatus(
          state.settings.has_acoustid_application_key,
          state.settings.has_acoustid_user_key,
          state.settings.acoustid_keys_verified,
        ),
        genreCatalogReady: state.genre_catalog.ready,
      },
      technical: {
        platform: `${state.platform.goos}/${state.platform.goarch}`,
        toolsDirectory: state.settings.tools_directory,
        musicbrainzCheckedAt: state.settings.musicbrainz_verified_at,
        ffmpegCheckedAt: ffmpeg?.verified_at,
        fpcalcCheckedAt: fpcalc?.verified_at,
      },
      showNextStep: true,
    },
  };
}
