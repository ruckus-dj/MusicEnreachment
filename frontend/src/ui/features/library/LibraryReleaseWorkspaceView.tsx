import { type ComponentProps, Fragment, useEffect, useState } from "react";
import { navigateHash, replaceHashState } from "../../app/hashLocation";
import { meloTrovePaths } from "../../app/MeloTroveRoute";
import type { Locale } from "../../i18n/types";
import {
  type LibraryPositionAddress,
  type LibraryReleaseAddress,
  libraryPositionHref,
  libraryReleaseHref,
  parseLibraryPositionAddress,
  parseLibraryReleaseAddress,
} from "./libraryDetailRoute";
import { libraryReleaseMessage } from "./libraryReleaseMessages";
import {
  ReleaseOverviewView,
  type ReleaseOverviewViewProps,
} from "./ReleaseOverviewView";
import { TrackReadErrorNoticeView } from "./TrackReadErrorNoticeView";
import {
  type TrackProviderRefreshModel,
  TrackScreenView,
  type TrackScreenViewProps,
} from "./TrackScreenView";

type DistributiveOmit<T, K extends PropertyKey> = T extends unknown
  ? Omit<T, K>
  : never;

/** Fixed release overview model; the workspace supplies the frame locale. */
export type LibraryReleaseOverviewModel = DistributiveOmit<
  ReleaseOverviewViewProps,
  "locale"
>;

/** One keyed position screen; the workspace owns its locale and visibility. */
export type LibraryReleasePositionModel = Omit<
  TrackScreenViewProps,
  "locale" | "active" | "notFound" | "tab" | "initialTab" | "onTabChange"
>;

/** Typed read-error notice; the workspace supplies the frame locale. */
export type LibraryReleasePositionNoticeModel = Omit<
  ComponentProps<typeof TrackReadErrorNoticeView>,
  "locale"
>;

/** One keyed position entry; the host owns the key and its diagnostics. */
export type LibraryReleasePositionEntry = {
  id: string;
  screen: LibraryReleasePositionModel;
  /** Host-owned read error mounted after this key, when present. */
  notice?: LibraryReleasePositionNoticeModel;
  /** Its preview controller also serves the edition's aggregate preparation. */
  aggregatePublication?: boolean;
};

export type LibraryReleaseWorkspaceViewProps = {
  locale: Locale;
  overview: LibraryReleaseOverviewModel;
  /**
   * Edition-level provider refresh model. Only the live host supplies it, and
   * only while the edition is visible; the overview renders the refresh control.
   */
  overviewProviderRefresh?: TrackProviderRefreshModel;
  /**
   * Known position IDs for the release, with current facts for visible
   * or retained actors. The view decides which ones to mount.
   */
  positions: readonly LibraryReleasePositionEntry[];
  /** Terminal result of a deletion of this exact release, not its publication. */
  outcome?: "release-deleted";
};

export type LibraryReleaseSelection = {
  selected: ReadonlySet<string>;
  onSelect: (ids: readonly string[], selected: boolean) => void;
};

/** One local track selection for the edition and its positions. */
export function useLibraryReleaseSelection(
  releaseId: string,
): LibraryReleaseSelection {
  const [stored, setStored] = useState({
    releaseId,
    selected: new Set<string>(),
  });
  const selection =
    stored.releaseId === releaseId
      ? stored
      : { releaseId, selected: new Set<string>() };
  if (selection !== stored) setStored(selection);
  return {
    selected: selection.selected,
    onSelect(ids, selected) {
      setStored((current) => {
        if (current.releaseId !== releaseId) return current;
        const next = new Set(current.selected);
        for (const id of ids) {
          if (selected) next.add(id);
          else next.delete(id);
        }
        return { releaseId, selected: next };
      });
    },
  };
}

type Props = LibraryReleaseWorkspaceViewProps & {
  address: LibraryReleaseAddress | LibraryPositionAddress;
  replacePositionTab?: boolean;
};

/** Reset retained interface state when moving to another exact edition. */
export function LibraryReleaseWorkspaceView(props: Props) {
  return <ReleaseWorkspace key={props.address.releaseId} {...props} />;
}

function ReleaseWorkspace({
  locale,
  address,
  replacePositionTab,
  overview,
  overviewProviderRefresh,
  positions,
  outcome,
}: Props) {
  const requestedPosition = "positionId" in address ? address : undefined;
  const activePositionId = positions.find(
    ({ id }) => id === requestedPosition?.positionId,
  )?.id;
  const showPosition = activePositionId !== undefined;
  const [visitedEdition, setVisitedEdition] = useState(false);
  const showEdition = overview.heading !== null && !showPosition;
  if (showEdition && !visitedEdition) setVisitedEdition(true);
  const [visitedPositions, setVisitedPositions] = useState<ReadonlySet<string>>(
    () => new Set(),
  );
  if (activePositionId && !visitedPositions.has(activePositionId))
    setVisitedPositions(new Set([...visitedPositions, activePositionId]));

  useEffect(() => {
    if (outcome !== "release-deleted") return;
    const hash = window.location.hash;
    const current =
      parseLibraryPositionAddress(hash) ?? parseLibraryReleaseAddress(hash);
    if (current?.releaseId === address.releaseId)
      navigateHash(meloTrovePaths.library);
  }, [address.releaseId, outcome]);

  if (overview.heading === null)
    return <ReleaseOverviewView locale={locale} {...overview} />;
  const missingPosition = requestedPosition && !showPosition;
  const editionControls = !showPosition && !missingPosition;
  return (
    <section
      className={`grid min-w-0 gap-3 text-sm leading-[18px] text-ink ${showPosition ? "" : "mx-auto max-w-5xl"}`}
    >
      {(showEdition || visitedEdition) && (
        <div hidden={showPosition}>
          <ReleaseOverviewView
            locale={locale}
            {...overview}
            heading={{
              ...overview.heading,
              selection: editionControls
                ? overview.heading.selection
                : undefined,
            }}
            metadataEditorVisible={!showPosition}
            publication={editionControls ? overview.publication : undefined}
            deletion={editionControls ? overview.deletion : undefined}
            providerRefresh={
              editionControls
                ? (overviewProviderRefresh ?? overview.providerRefresh)
                : undefined
            }
          />
        </div>
      )}
      {missingPosition && (
        <TrackScreenView
          locale={locale}
          notFound={{
            message: libraryReleaseMessage(locale, "positionNotFound"),
            releaseHref: libraryReleaseHref(address.releaseId),
            releaseLabel: libraryReleaseMessage(locale, "fullRelease"),
          }}
        />
      )}
      {positions.map(({ id, screen, notice, aggregatePublication }) => {
        const active = id === activePositionId;
        const positionAddress = active ? requestedPosition : undefined;
        return (
          <Fragment key={id}>
            {(active || aggregatePublication || visitedPositions.has(id)) && (
              <TrackScreenView
                locale={locale}
                active={active}
                {...screen}
                initialTab={positionAddress?.tab}
                onTabChange={
                  positionAddress
                    ? (tab) => {
                        const href = libraryPositionHref(
                          address.releaseId,
                          id,
                          {
                            tab: tab === "overview" ? undefined : tab,
                            from: positionAddress.from,
                          },
                        );
                        if (replacePositionTab) replaceHashState(href);
                        else navigateHash(href);
                      }
                    : undefined
                }
              />
            )}
            {!requestedPosition && notice && (
              <TrackReadErrorNoticeView locale={locale} {...notice} />
            )}
          </Fragment>
        );
      })}
    </section>
  );
}
