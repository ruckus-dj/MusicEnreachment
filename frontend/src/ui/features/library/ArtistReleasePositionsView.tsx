import { type ComponentProps, useContext } from "react";
import { AppButton } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";
import { catalogueMessage } from "./catalogueMessages";
import {
  type LibraryArtistReleaseTrackRow,
  LibraryArtistReleaseTracksView,
} from "./LibraryArtistReleaseTracksView";
import { LibraryPaginationControls } from "./LibraryPaginationView";
import { LibrarySelectionControlContext } from "./LibrarySelectionWorkspace";
import type {
  LibraryModelReader,
  LibraryModelSource,
} from "./libraryModelSource";

/** Separate positions transport states; the edition heading stays outside. */
export type ArtistReleasePositionsModel =
  | { state: "loading" }
  | {
      state: "error";
      message: string;
      onRetry: () => void;
    }
  | {
      state: "ready";
      tracks: readonly LibraryArtistReleaseTrackRow[];
      pagination?: ComponentProps<typeof LibraryPaginationControls> | null;
    };

const errorPanelClass =
  "grid justify-items-start gap-2 rounded-md border border-[var(--error)] bg-[var(--surface)] p-4 text-sm text-[var(--error)] [&>p]:m-0";

/**
 * Edition positions surface. The host owns loading, retry and page state; this
 * module renders the shared track table, pagination and status copy for one
 * expanded edition.
 */
type ArtistReleasePositionsViewProps = {
  locale: Locale;
  releaseId?: string;
  releaseTitle: string;
  positions: ArtistReleasePositionsModel;
  releaseSelection?: ComponentProps<
    typeof LibraryArtistReleaseTracksView
  >["releaseSelection"];
};

function ArtistReleasePositionsView({
  locale,
  releaseId,
  releaseTitle,
  positions,
  releaseSelection,
}: ArtistReleasePositionsViewProps) {
  const control = useContext(LibrarySelectionControlContext);
  if (positions.state === "loading")
    return <p role="status">{catalogueMessage(locale, "loadingPositions")}</p>;
  if (positions.state === "error")
    return (
      <section className={errorPanelClass} role="alert">
        <p>{positions.message}</p>
        <AppButton onPress={positions.onRetry}>
          {catalogueMessage(locale, "retry")}
        </AppButton>
      </section>
    );
  return (
    <div className="mt-2.5 min-w-0">
      <LibraryArtistReleaseTracksView
        locale={locale}
        releaseTitle={releaseTitle}
        tracks={
          control && releaseId
            ? positions.tracks.map((track) => ({
                ...track,
                selection: control({
                  kind: "position",
                  position: {
                    release_id: releaseId,
                    position_id: track.id,
                    title: track.title,
                    release_title: releaseTitle,
                  },
                }),
              }))
            : positions.tracks
        }
        releaseSelection={
          control && releaseId
            ? control({ kind: "release", id: releaseId })
            : releaseSelection
        }
      />
      {positions.pagination && (
        <LibraryPaginationControls {...positions.pagination} />
      )}
    </div>
  );
}

export type ArtistReleasePositionsSource =
  LibraryModelSource<ArtistReleasePositionsModel>;

type PositionsFrame = Omit<ArtistReleasePositionsViewProps, "positions">;

function ReadPositions({
  useModel,
  ...frame
}: PositionsFrame &
  Pick<LibraryModelReader<ArtistReleasePositionsModel>, "useModel">) {
  const positions = useModel();
  return positions ? (
    <ArtistReleasePositionsView {...frame} positions={positions} />
  ) : null;
}

export function ArtistReleasePositionsOutlet({
  source,
  ...frame
}: PositionsFrame & { source: ArtistReleasePositionsSource }) {
  return "useModel" in source ? (
    <ReadPositions {...frame} key={source.key} useModel={source.useModel} />
  ) : (
    <ArtistReleasePositionsView {...frame} positions={source} />
  );
}
