import { useCallback, useEffect } from "react";
import { IncomingWorkspaceView } from "../features/incoming/IncomingWorkspaceView";
import type { IncomingGroupsRoute } from "../features/incoming/incomingGroupsRoute";
import { LibraryArtistRoute } from "../features/library/LibraryArtistRoute";
import { LibraryCatalogRoute } from "../features/library/LibraryCatalogRoute";
import {
  type LibraryReleaseSelection,
  LibraryReleaseWorkspaceView,
  type LibraryReleaseWorkspaceViewProps,
  useLibraryReleaseSelection,
} from "../features/library/LibraryReleaseWorkspaceView";
import { LibrarySelectionWorkspace } from "../features/library/LibrarySelectionWorkspace";
import type {
  LibraryPositionAddress,
  LibraryReleaseAddress,
} from "../features/library/libraryDetailRoute";
import { OwnCatalogRoute } from "../features/local-catalog/OwnCatalogRoute";
import { OperationsScreenView } from "../features/operations/OperationsScreenView";
import { SettingsScreenView } from "../features/settings/SettingsScreenView";
import { SetupScreenView } from "../features/setup/SetupScreenView";
import { SourcesContent } from "../features/sources/SourcesRouteOutlet";
import type { Locale } from "../i18n/types";
import {
  ApplicationFrame,
  ShellHomeView,
  ShellStartupView,
} from "../shell/ShellStartupView";
import { shellApplicationFrameState } from "../shell/shellRoute";
import { useShellPageEffects } from "../shell/useShellPageEffects";
import { useMeloTroveHashLocation } from "./hashLocation";
import type { MeloTroveModel, MeloTroveProvider } from "./MeloTroveProvider";
import {
  type MeloTroveRoute,
  meloTrovePaths,
  parseMeloTroveRoute,
} from "./MeloTroveRoute";

const sectionLinks = {
  review: meloTrovePaths.incoming,
  library: meloTrovePaths.library,
  local: meloTrovePaths.ownCatalog,
  sources: meloTrovePaths.sources,
  operations: meloTrovePaths.operations,
  settings: meloTrovePaths.settings,
};

export function MeloTroveUI({ provider }: { provider: MeloTroveProvider }) {
  const { useModel, validateLibraryId } = provider;
  const { hash, navigate } = useMeloTroveHashLocation();
  const route = parseMeloTroveRoute(hash, validateLibraryId);
  const model = useModel(route);
  const {
    locale,
    themeStore,
    footer,
    documentTitleSuffix,
    setupLink,
    incomingCount,
    startup,
    useSetupModel,
  } = model;
  const setupRequested =
    startup.kind === "ready" && route.kind === "setup" && setupLink;
  const redirect =
    startup.kind === "setup" && route.kind !== "setup"
      ? meloTrovePaths.setup
      : startup.kind === "ready" && route.kind === "setup" && !setupRequested
        ? meloTrovePaths.home
        : undefined;

  useEffect(() => {
    if (redirect) navigate(redirect);
  }, [navigate, redirect]);

  const openIncoming = useCallback(
    () => navigate(meloTrovePaths.incoming),
    [navigate],
  );
  const hasPage =
    !redirect && (startup.kind === "ready" || startup.kind === "setup");
  const focusKey =
    route.kind === "library-artist"
      ? `${meloTrovePaths.library}/artists/${route.address.artistId}`
      : route.kind === "library-catalog" ||
          route.kind === "own-catalog" ||
          route.kind === "operations" ||
          route.kind === "settings" ||
          route.kind === "setup"
        ? route.pathname
        : hash;
  useShellPageEffects({
    focusKey: hasPage ? focusKey : "",
    titleKey: hasPage && documentTitleSuffix ? hash : "",
    titleSuffix: documentTitleSuffix ?? "",
    scrollResetKey:
      hasPage && route.kind === "incoming" ? route.pathname : undefined,
  });

  const content =
    startup.kind === "setup" || setupRequested ? (
      <SetupContent useModel={useSetupModel} />
    ) : startup.kind !== "ready" ? (
      <ShellStartupView locale={locale} state={startup} />
    ) : (
      !redirect && renderRoute(route, model, openIncoming)
    );
  return (
    <ApplicationFrame
      locale={locale}
      themeStore={themeStore}
      state={shellApplicationFrameState(
        route.family,
        startup.kind === "ready" && !setupRequested ? "product" : "startup",
        {
          brandHref: meloTrovePaths.home,
          sectionLinks,
          incomingCount,
          footer,
          setupHref: setupLink ? meloTrovePaths.setup : undefined,
        },
      )}
    >
      <LibrarySelectionWorkspace data={model.librarySelection}>
        {content}
      </LibrarySelectionWorkspace>
    </ApplicationFrame>
  );
}

function renderRoute(
  route: MeloTroveRoute,
  {
    locale,
    useHomeSources,
    useOperationsModel,
    useOwnCatalogAdapter,
    useSettingsModel,
    useSourcesReaders,
    useIncomingModel,
    readLibraryRelease,
    useLibraryArtistModel,
    useLibraryCatalogModel,
  }: MeloTroveModel,
  openIncoming: () => void,
) {
  switch (route.kind) {
    case "home":
      return (
        <MeloTroveHomeContent
          locale={locale}
          openIncoming={openIncoming}
          useHomeSources={useHomeSources}
        />
      );
    case "setup":
      return null;
    case "incoming":
      return (
        <IncomingContent route={route.route} useModel={useIncomingModel} />
      );
    case "sources":
      return (
        <SourcesContent route={route.route} useReaders={useSourcesReaders} />
      );
    case "library-release": {
      const read = readLibraryRelease(
        route.address,
        route.primaryArtistResolution,
      );
      return "model" in read ? (
        <LibraryReleaseWorkspaceView
          {...read.model}
          address={route.address}
          replacePositionTab={read.replacePositionTab}
        />
      ) : (
        <ReleaseContent
          key={route.address.releaseId}
          useModel={read.useModel}
          address={route.address}
          replacePositionTab={read.replacePositionTab}
        />
      );
    }
    case "library-artist":
      return (
        <LibraryArtistRoute
          key={route.address.artistId}
          artistId={route.address.artistId}
          useModel={useLibraryArtistModel}
        />
      );
    case "library-catalog":
      return (
        <LibraryCatalogRoute
          locale={locale}
          hash={route.hash}
          useModel={useLibraryCatalogModel}
        />
      );
    case "own-catalog":
      return (
        <OwnCatalogRoute locale={locale} useAdapter={useOwnCatalogAdapter} />
      );
    case "settings":
      return <SettingsContent useModel={useSettingsModel} />;
    case "operations":
      return <OperationsScreenView useModel={useOperationsModel} />;
  }
}

function SettingsContent({
  useModel,
}: {
  useModel: MeloTroveModel["useSettingsModel"];
}) {
  return <SettingsScreenView {...useModel()} />;
}

function SetupContent({
  useModel,
}: {
  useModel: MeloTroveModel["useSetupModel"];
}) {
  const model = useModel();
  return model ? <SetupScreenView {...model} /> : null;
}

function IncomingContent({
  route,
  useModel,
}: {
  route: IncomingGroupsRoute;
  useModel: MeloTroveModel["useIncomingModel"];
}) {
  return <IncomingWorkspaceView {...useModel()} route={route} />;
}

function ReleaseContent({
  useModel,
  address,
  replacePositionTab,
}: {
  useModel: (
    selection: LibraryReleaseSelection,
  ) => LibraryReleaseWorkspaceViewProps;
  address: LibraryReleaseAddress | LibraryPositionAddress;
  replacePositionTab?: boolean;
}) {
  const selection = useLibraryReleaseSelection(address.releaseId);
  return (
    <LibraryReleaseWorkspaceView
      {...useModel(selection)}
      address={address}
      replacePositionTab={replacePositionTab}
    />
  );
}

function MeloTroveHomeContent({
  locale,
  openIncoming,
  useHomeSources,
}: {
  locale: Locale;
  openIncoming: () => void;
  useHomeSources: MeloTroveModel["useHomeSources"];
}) {
  const sources = useHomeSources();
  return (
    <ShellHomeView
      locale={locale}
      sources={sources}
      sourcesHref={meloTrovePaths.sources}
      onOpenIncoming={openIncoming}
    />
  );
}
