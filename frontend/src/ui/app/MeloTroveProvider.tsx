import type { ThemePreferenceStore } from "../components/themePreference";
import type { IncomingWorkspaceData } from "../features/incoming/IncomingWorkspaceView";
import type { LibraryArtistReader } from "../features/library/LibraryArtistRoute";
import type { LibraryCatalogReader } from "../features/library/LibraryCatalogRoute";
import type {
  LibraryReleaseSelection,
  LibraryReleaseWorkspaceViewProps,
} from "../features/library/LibraryReleaseWorkspaceView";
import type {
  LibrarySelectionData,
  LibrarySelectionMembership,
} from "../features/library/LibrarySelectionWorkspace";
import type {
  LibraryIdValidator,
  LibraryPositionAddress,
  LibraryPrimaryArtistResolution,
  LibraryReleaseAddress,
} from "../features/library/libraryDetailRoute";
import type { OwnCatalogAdapter } from "../features/local-catalog/OwnCatalogAdapter";
import type { OperationsModelSource } from "../features/operations/OperationsScreenView";
import type { SettingsScreenViewProps } from "../features/settings/SettingsScreenView";
import type { SetupScreenViewProps } from "../features/setup/SetupScreenView";
import type { SourcesReaders } from "../features/sources/SourcesRouteOutlet";
import type { Locale } from "../i18n/types";
import type { ShellHomeSourceRead } from "../shell/ShellStartupView";
import type { ShellFrameData } from "../shell/shellRoute";
import type { MeloTroveRoute } from "./MeloTroveRoute";

export type MeloTroveStartup =
  | { kind: "ready" }
  | { kind: "loading-server" }
  | { kind: "setup" }
  | { kind: "setup-error"; message?: string; retry: () => void }
  | {
      kind: "diagnostic";
      message?: string;
      platform: string;
      retry: () => void;
    };

export interface MeloTroveModel {
  locale: Locale;
  themeStore: ThemePreferenceStore;
  footer: ShellFrameData["footer"];
  /** Host-owned title suffix; omit it to leave the document title alone. */
  documentTitleSuffix?: string;
  setupLink?: boolean;
  incomingCount?: number;
  startup: MeloTroveStartup;
  /** Called by the UI only while the matching route is mounted. */
  useHomeSources: () => ShellHomeSourceRead;
  /** Called by the UI only while the matching route is mounted. */
  useOperationsModel: OperationsModelSource;
  useOwnCatalogAdapter: () => OwnCatalogAdapter;
  useSettingsModel: () => SettingsScreenViewProps;
  useSetupModel: () => SetupScreenViewProps | null;
  useSourcesReaders: () => SourcesReaders;
  useIncomingModel: () => IncomingWorkspaceData;
  readLibraryRelease: (
    address: LibraryReleaseAddress | LibraryPositionAddress,
    primaryArtistResolution?: LibraryPrimaryArtistResolution,
  ) => LibraryReleaseRead;
  useLibraryArtistModel: LibraryArtistReader;
  useLibraryCatalogModel: LibraryCatalogReader;
  librarySelection?: LibrarySelectionData;
}

export type LibraryReleaseRead =
  | { model: LibraryReleaseWorkspaceViewProps; replacePositionTab?: boolean }
  | {
      useModel: (
        selection: LibraryReleaseSelection,
      ) => LibraryReleaseWorkspaceViewProps;
      replacePositionTab?: boolean;
    };

export type LibraryPageModel<Model> = {
  page: Model;
  selection?: LibrarySelectionMembership;
};

/** The host implements the data hooks, not the screens. */
export interface MeloTroveProvider {
  useModel: (route: MeloTroveRoute) => MeloTroveModel;
  validateLibraryId?: LibraryIdValidator;
}
