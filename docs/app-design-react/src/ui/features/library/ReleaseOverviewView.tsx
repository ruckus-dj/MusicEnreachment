import { useId, useRef, useState } from "react";
import { Checkbox } from "react-aria-components";
import { navigateHash } from "../../app/hashLocation";
import { meloTrovePaths } from "../../app/MeloTroveRoute";
import { AppButton } from "../../components/AppButton";
import { AppIcon } from "../../components/AppIcon";
import type { Locale } from "../../i18n/types";
import { AlbumReviewView } from "./AlbumReviewView";
import { type CatalogueMessage, catalogueMessage } from "./catalogueMessages";
import { catalogueStyles } from "./catalogueStyles";
import {
  type LibraryArtistReleaseTrackRow,
  LibraryArtistReleaseTracksView,
} from "./LibraryArtistReleaseTracksView";
import {
  LibraryDeletionControlOutlet,
  type LibraryReleaseDeletionSource,
} from "./LibraryDeletionControlOutlet";
import { LibraryEditionArtwork } from "./LibraryEditionArtwork";
import {
  LibraryPrimaryArtistControl,
  type LibraryPrimaryArtistModel,
} from "./LibraryPrimaryArtistControl";
import { MetadataSource, type MetadataSourceModel } from "./MetadataSource";
import { MusicBrainzSourceLink } from "./MusicBrainzSourceLink";
import {
  ReleaseMetadataEditorOutlet,
  type ReleaseMetadataEditorSource,
} from "./metadata/ReleaseMetadataEditorOutlet";
import {
  ReleaseCoverEditorDialog,
  ReleaseCoverEditorOutlet,
  type ReleaseCoverEditorSource,
  ReleaseCoverEditorTrigger,
} from "./ReleaseCoverEditorOutlet";
import {
  ReleasePublicationPreviewDialog,
  type ReleasePublicationPreviewSource,
} from "./ReleasePublicationPreviewDialog";
import {
  type TrackProviderRefreshModel,
  TrackProviderRefreshView,
} from "./TrackScreenView";

export type ReleaseOverviewSelection = {
  isSelected: boolean;
  isIndeterminate?: boolean;
  isDisabled?: boolean;
  onChange?: (selected: boolean) => void;
};

export type ReleaseOverviewHeading = {
  title: string;
  disambiguation?: string | null;
  year?: string | null;
  country?: string | null;
  label?: string | null;
  catalog?: string | null;
  /** Provider attribution text, already resolved by the host. */
  providerText?: string | null;
  /** Exact provider page for the release, when the host can validate it. */
  providerHref?: string | null;
  palette?: string;
  artwork: {
    imageSrc?: string;
    imageFile?: File;
    imageAlt?: string;
  };
  counts: {
    positions: number;
    published: number;
    available?: number;
  };
  /** Total duration in seconds, or `null` when any position is unknown. */
  durationSeconds?: number | null;
  selection?: ReleaseOverviewSelection;
};

export type ReleaseOverviewCredit = {
  name: string;
  canonicalName?: string | null;
  href?: string | null;
  joinPhrase?: string | null;
  role?: string | null;
};

export type ReleaseOverviewMedia = {
  key: string;
  /** One-based medium number used by the release positions. */
  number: number;
  title: string;
  format: string;
  tracks: readonly LibraryArtistReleaseTrackRow[];
};

type ReleaseOverviewContent = {
  metadataSource?: MetadataSourceModel;
  heading: ReleaseOverviewHeading;
  /** Optional exact artist destination for quick navigation. */
  artistHref?: string;
  credentials: readonly ReleaseOverviewCredit[];
  media: readonly ReleaseOverviewMedia[];
  /** Saved positions shown when the release has no medium records. */
  fallbackTracks?: readonly LibraryArtistReleaseTrackRow[];
  /** Saved positions that do not belong to any recorded medium. */
  unassignedTracks?: readonly LibraryArtistReleaseTrackRow[];
  /** Narrow slots for the existing management actors. */
  metadataEditor?: ReleaseMetadataEditorSource;
  publication?: ReleasePublicationPreviewSource;
  deletion?: LibraryReleaseDeletionSource;
  /** Release cover management; the shell binds the trigger and dialog. */
  cover?: ReleaseCoverEditorSource;
  /** Provider refresh and extra management, inside the collapsed details. */
  providerRefresh?: TrackProviderRefreshModel;
  primaryArtist?: LibraryPrimaryArtistModel;
  primaryArtistResolution?: {
    ready: boolean;
    backHref: string;
    trackHref: string;
  };
};

export type ReleaseOverviewViewProps = {
  locale: Locale;
  libraryHref: string;
  /** Whether the retained metadata editor is on the active surface. */
  metadataEditorVisible?: boolean;
} & (
  | {
      heading: null;
      unavailable?:
        | { status: "loading"; message: string }
        | {
            status: "error";
            title: string;
            message: string;
            incomingLabel: string;
          };
    }
  | ReleaseOverviewContent
);

const selectionClass =
  "group inline-flex min-h-9 cursor-pointer items-center gap-2 rounded-lg border border-[var(--line)] bg-[var(--surface)] px-3 py-1.5 text-sm text-[var(--ink)] hover:border-[var(--control)] hover:bg-[var(--raised)] data-[focus-visible]:outline-2 data-[focus-visible]:outline-[var(--accent)] data-[focus-visible]:outline-offset-2 data-[disabled]:cursor-default data-[disabled]:opacity-50";
const selectionBox =
  "grid size-4 place-items-center rounded border border-[var(--control)] bg-[var(--surface)] text-xs leading-none text-[var(--button-text)] group-data-[selected]:border-[var(--accent)] group-data-[selected]:bg-[var(--accent)] group-data-[indeterminate]:border-[var(--accent)] group-data-[indeterminate]:bg-[var(--accent)]";
const sectionHeading = "m-0 text-base leading-[22px] font-[650] wrap-anywhere";
const subHeading = "m-0 text-sm font-semibold wrap-anywhere";
const meta = "m-0 text-sm text-[var(--muted)] wrap-anywhere";
const detailsClass =
  "min-w-0 overflow-hidden rounded-xl border border-[var(--line)] bg-[var(--surface)]";
const detailsTriggerClass =
  "flex w-full cursor-pointer items-center justify-between gap-3 bg-transparent px-4 py-3 text-left font-medium text-[var(--ink)] hover:bg-[var(--raised)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:-outline-offset-2 pointer-coarse:min-h-11";
const detailsPanelClass =
  "grid min-w-0 gap-4 border-t border-[var(--line)] p-4";

/**
 * Copy that belongs to the exact release destination only. The paired
 * catalogue namespace stays identical to the application copy.
 */
const exactReleaseCopy = {
  en: {
    releaseNotFound: "Release not found",
    releaseLinkMismatch: "This link does not match a library release.",
    backToArtist: "Artist",
    releaseArtists: "Release artists",
    releaseMedia: "Media and positions",
    details: "Details",
    medium: "Medium",
    mediaUntitled: "Untitled",
    mediaUnspecified: "Not specified",
    mediaPositionsUnspecified: "No positions specified",
    mediaNotSaved: "Media information has not been saved.",
    positionsWithoutMedia: "Positions without saved media information:",
  },
  ru: {
    releaseNotFound: "Издание не найдено",
    releaseLinkMismatch: "Эта ссылка не соответствует изданию медиатеки.",
    backToArtist: "К артисту",
    releaseArtists: "Исполнители релиза",
    releaseMedia: "Носители и позиции",
    details: "Сведения",
    medium: "Носитель",
    mediaUntitled: "Без названия",
    mediaUnspecified: "Не указан",
    mediaPositionsUnspecified: "Позиции не указаны",
    mediaNotSaved: "Сведения о носителях не сохранены.",
    positionsWithoutMedia: "Позиции без сведений о носителе:",
  },
} as const;

type ExactReleaseMessage = keyof (typeof exactReleaseCopy)["en"];

function totalDuration(seconds: number | null | undefined, unknown: string) {
  if (seconds == null || !Number.isFinite(seconds) || seconds < 0)
    return unknown;
  const rounded = Math.round(seconds);
  return `${Math.floor(rounded / 60)}:${String(rounded % 60).padStart(2, "0")}`;
}

function CreditList({
  locale,
  credits,
}: {
  locale: Locale;
  credits: readonly ReleaseOverviewCredit[];
}) {
  const m = (key: CatalogueMessage) => catalogueMessage(locale, key);
  if (!credits.length) return <span className={meta}>{m("notSpecified")}</span>;
  const occurrences = new Map<string, number>();
  const keyedCredits = credits.map((credit) => {
    const identity = JSON.stringify(credit);
    const occurrence = occurrences.get(identity) ?? 0;
    occurrences.set(identity, occurrence + 1);
    return { credit, key: `${identity}:${occurrence}` };
  });
  return (
    <ul className="m-0 flex list-none flex-wrap items-baseline gap-x-3 gap-y-1 p-0">
      {keyedCredits.map(({ credit, key }, index) => (
        <li key={key} className="min-w-0">
          {credit.href ? (
            <a
              className="text-[var(--accent-strong)] underline-offset-2 hover:underline"
              href={credit.href}
            >
              {credit.name}
            </a>
          ) : (
            credit.name
          )}
          {credit.canonicalName && credit.canonicalName !== credit.name && (
            <span className="text-[var(--muted)]">{` (${credit.canonicalName})`}</span>
          )}
          {credit.joinPhrase ?? (index < credits.length - 1 ? " " : "")}
          {credit.role ? (
            <span className="text-[var(--muted)]"> · {credit.role}</span>
          ) : null}
        </li>
      ))}
    </ul>
  );
}

/**
 * Copy-ready focused release composition. The host resolves release facts,
 * selection and workflow state; management editors and publication/deletion
 * dialogs cross the boundary as narrow element slots. The artwork is the cover
 * editor trigger, tracks stay immediately available, and metadata plus
 * provider refinement live in one collapsed details disclosure.
 */
export function ReleaseOverviewView(props: ReleaseOverviewViewProps) {
  const { locale, libraryHref } = props;
  const m = (key: CatalogueMessage, values?: Record<string, string | number>) =>
    catalogueMessage(locale, key, values);
  const t = (key: ExactReleaseMessage) => exactReleaseCopy[locale][key];
  const [detailsOpen, setDetailsOpen] = useState(false);
  const detailsPanelId = useId();
  const reviewPanel = useRef<HTMLDetailsElement>(null);

  if (props.heading === null) {
    const { unavailable } = props;
    if (unavailable?.status === "loading")
      return <p role="status">{unavailable.message}</p>;
    if (unavailable?.status === "error")
      return (
        <section className={catalogueStyles.object}>
          <h1>{unavailable.title}</h1>
          <p role="alert" className="text-[var(--error)]">
            {unavailable.message}
          </p>
          <AppButton onPress={() => navigateHash(meloTrovePaths.incoming)}>
            {unavailable.incomingLabel}
          </AppButton>
        </section>
      );
    return (
      <section className={catalogueStyles.object}>
        <nav className={catalogueStyles.heroBack} aria-label={m("navigation")}>
          <a href={libraryHref}>{m("backToLibrary")}</a>
        </nav>
        <header className={catalogueStyles.objectHeader}>
          <div>
            <h1>{t("releaseNotFound")}</h1>
            <p>{t("releaseLinkMismatch")}</p>
          </div>
          <a href={libraryHref}>{m("allLibrary")}</a>
        </header>
      </section>
    );
  }

  const {
    heading,
    artistHref,
    credentials,
    media,
    fallbackTracks,
    unassignedTracks,
    metadataEditor,
    metadataEditorVisible,
    publication,
    deletion,
    cover,
    providerRefresh,
    primaryArtist,
    primaryArtistResolution,
  } = props;
  const formatter = new Intl.NumberFormat(locale);
  const source = props.metadataSource;
  const review = source && !("retry" in source) ? source.review : undefined;
  const unknown =
    source && ("retry" in source || source.receipt?.status === "unknown");
  const assignment = providerRefresh?.albumReview;
  const selection = heading.selection;
  const selected = Boolean(selection?.isSelected);
  const mixed = Boolean(selection?.isIndeterminate);
  const duration = totalDuration(heading.durationSeconds, m("durationUnknown"));
  const hasArtwork = Boolean(
    heading.artwork.imageSrc || heading.artwork.imageFile,
  );
  const hasDetails = Boolean(
    metadataEditor ||
      providerRefresh?.action ||
      providerRefresh?.issue ||
      providerRefresh?.genreError ||
      deletion,
  );
  const publicationCount = publication
    ? new Set(
        [
          ...media.flatMap((medium) => medium.tracks),
          ...(fallbackTracks ?? []),
          ...(unassignedTracks ?? []),
        ]
          .filter((track) => track.selection?.isSelected)
          .map((track) => track.id),
      ).size
    : 0;

  const content = (
    <section
      className={`${catalogueStyles.object} ${publicationCount ? "pb-24" : ""}`}
      aria-labelledby="release-title"
    >
      <nav className={catalogueStyles.heroBack} aria-label={m("navigation")}>
        <a href={libraryHref}>{m("backToLibrary")}</a>
        {artistHref && (
          <>
            {" · "}
            <a href={artistHref}>{t("backToArtist")}</a>
          </>
        )}
      </nav>
      <header className="grid min-w-0 gap-3 border-b border-[var(--line)] pb-4">
        <div
          className={
            hasArtwork
              ? "grid min-w-0 items-center gap-4 sm:grid-cols-[160px_minmax(0,1fr)] sm:gap-5"
              : "flex min-w-0 items-center gap-3"
          }
        >
          {cover ? (
            <ReleaseCoverEditorTrigger
              locale={locale}
              title={heading.title}
              palette={heading.palette}
              artwork={heading.artwork}
              size={hasArtwork ? "feature" : "compact"}
              fit={hasArtwork ? "contain" : "cover"}
            />
          ) : hasArtwork ? (
            <LibraryEditionArtwork
              title={heading.title}
              palette={heading.palette}
              imageSrc={heading.artwork.imageSrc}
              imageFile={heading.artwork.imageFile}
              imageAlt={heading.artwork.imageAlt}
              size="feature"
              fit="contain"
            />
          ) : (
            <LibraryEditionArtwork
              title={heading.title}
              palette={heading.palette}
            />
          )}
          <div className="grid min-w-0 gap-1 wrap-anywhere">
            <h1
              id="release-title"
              className="m-0 text-[26px]/[1.2] font-semibold tracking-[-.02em]"
            >
              {heading.title}
            </h1>
            {heading.disambiguation && (
              <p className={meta}>{heading.disambiguation}</p>
            )}
            {(heading.year ||
              heading.country ||
              heading.label ||
              heading.catalog) && (
              <p className={meta}>
                {heading.year || m("dateNotSpecified")} ·{" "}
                {heading.country || m("countryUnspecified")} ·{" "}
                {heading.label || "—"} · {heading.catalog || "—"}
              </p>
            )}
            <div className="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1 text-sm">
              <span className="text-[var(--muted)]">{t("releaseArtists")}</span>
              <CreditList locale={locale} credits={credentials} />
            </div>
            {heading.providerHref ? (
              <MusicBrainzSourceLink
                href={heading.providerHref}
                locale={locale}
              />
            ) : heading.providerText ? (
              <p className={meta}>{heading.providerText}</p>
            ) : null}
            <p className={meta}>
              {formatter.format(heading.counts.positions)} {m("positionsCount")}{" "}
              · {formatter.format(heading.counts.published)}{" "}
              {m("publishedCount")}
              {heading.counts.available !== undefined &&
                ` · ${m("withAudio")}: ${formatter.format(heading.counts.available)}`}
              {` · ${duration} ${m("total")}`}
            </p>
          </div>
        </div>
      </header>
      {(primaryArtist || primaryArtistResolution) && (
        <section
          className={
            primaryArtistResolution
              ? "grid min-w-0 gap-2 rounded-lg border border-[var(--line)] bg-[var(--raised)] p-3"
              : "grid min-w-0 gap-1"
          }
          aria-labelledby="release-primary-artist-heading"
        >
          <h2 id="release-primary-artist-heading" className="sr-only">
            {locale === "ru" ? "Основной исполнитель" : "Primary artist"}
          </h2>
          {primaryArtistResolution && (
            <p className={meta} role="status">
              {primaryArtistResolution.ready
                ? locale === "ru"
                  ? "Основной исполнитель сохранён. Теперь можно открыть предпросмотр публикации."
                  : "Primary artist saved. You can now preview publication."
                : locale === "ru"
                  ? "Выберите основного исполнителя для пути публикации. Состав исполнителей релиза не изменится."
                  : "Choose the primary artist for the publication path. The release credits will not change."}
            </p>
          )}
          {primaryArtist && (
            <LibraryPrimaryArtistControl
              locale={locale}
              model={primaryArtist}
              focusOnMount={
                Boolean(primaryArtistResolution) &&
                metadataEditorVisible !== false
              }
            />
          )}
          {primaryArtistResolution && (
            <div className="flex flex-wrap gap-x-4 gap-y-1 text-sm">
              {primaryArtistResolution.ready && (
                <a
                  className="inline-flex min-h-9 items-center font-semibold text-[var(--accent-strong)] underline"
                  href={primaryArtistResolution.trackHref}
                >
                  {locale === "ru"
                    ? "К публикации трека"
                    : "Open track publication"}
                </a>
              )}
              <a
                className="inline-flex min-h-9 items-center text-[var(--accent-strong)] underline"
                href={primaryArtistResolution.backHref}
              >
                {locale === "ru"
                  ? "Назад к очереди публикации"
                  : "Back to publication queue"}
              </a>
            </div>
          )}
        </section>
      )}
      {(providerRefresh?.rematch || providerRefresh?.identity) && (
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <TrackProviderRefreshView
            rematch={providerRefresh.rematch}
            identity={providerRefresh.identity}
          />
        </div>
      )}
      {props.metadataSource && (
        <MetadataSource
          locale={locale}
          model={props.metadataSource}
          openReview={
            assignment && !unknown
              ? () => {
                  const panel = reviewPanel.current;
                  if (!panel) return;
                  panel.open = true;
                  panel.querySelector("summary")?.focus();
                  panel.scrollIntoView?.({ block: "nearest" });
                }
              : undefined
          }
        />
      )}
      {!unknown && assignment && review?.status === "waiting" && (
        <details ref={reviewPanel} className="grid gap-2">
          <summary className="cursor-pointer font-medium">
            {locale === "ru"
              ? "Проверьте сопоставление альбома"
              : "Review album matching"}
          </summary>
          <AlbumReviewView
            key={assignment.revision}
            locale={locale}
            review={{
              ...assignment,
              editions: assignment.editions?.filter((item) => item.current),
              onConfirm: (id) =>
                id === undefined
                  ? assignment.onConfirm()
                  : Promise.resolve("conflict" as const),
            }}
          />
          <AppButton
            size="sm"
            onPress={() => {
              const panel = reviewPanel.current;
              if (!panel) return;
              panel.open = false;
              panel.querySelector("summary")?.focus();
            }}
          >
            {locale === "ru"
              ? "Отложить без подтверждения"
              : "Defer without confirming"}
          </AppButton>
        </details>
      )}
      {!unknown && !review && assignment && (
        <AlbumReviewView
          key={assignment.revision}
          locale={locale}
          review={assignment}
        />
      )}
      {hasDetails && (
        <section className={detailsClass} aria-label={t("details")}>
          <button
            type="button"
            className={detailsTriggerClass}
            aria-expanded={detailsOpen}
            aria-controls={detailsPanelId}
            onClick={() => setDetailsOpen((open) => !open)}
          >
            <span>{t("details")}</span>
            <AppIcon
              name="chevronRight"
              className={`size-4 text-[var(--muted)] transition-transform motion-safe:duration-150 ${detailsOpen ? "rotate-90" : ""}`}
            />
          </button>
          <div
            id={detailsPanelId}
            hidden={!detailsOpen}
            className={detailsPanelClass}
          >
            {providerRefresh && (
              <TrackProviderRefreshView
                {...providerRefresh}
                rematch={undefined}
                identity={undefined}
              />
            )}
            {metadataEditor && (
              <ReleaseMetadataEditorOutlet
                source={metadataEditor}
                visible={metadataEditorVisible !== false && detailsOpen}
              />
            )}
            {deletion && (
              <div className="justify-self-start">
                <LibraryDeletionControlOutlet
                  locale={locale}
                  kind="release"
                  source={deletion}
                />
              </div>
            )}
          </div>
        </section>
      )}
      <section
        className="grid min-w-0 gap-3"
        aria-labelledby="release-media-heading"
      >
        <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
          <h2 id="release-media-heading" className={sectionHeading}>
            {t("releaseMedia")}
          </h2>
          {selection && (
            <Checkbox
              aria-label={m("selectAllEditionPositions")}
              className={selectionClass}
              isSelected={selected}
              isIndeterminate={mixed}
              isDisabled={selection.isDisabled || !selection.onChange}
              onChange={selection.onChange}
            >
              <span aria-hidden="true" className={selectionBox}>
                {selected ? (
                  <AppIcon name="check" className="size-3" />
                ) : mixed ? (
                  <span className="h-0.5 w-2 rounded bg-current" />
                ) : null}
              </span>
              <span>{m("selectAllEditionPositions")}</span>
            </Checkbox>
          )}
        </div>
        {media.length ? (
          media.map((medium) => {
            const label = `${t("medium")} ${medium.number} · ${
              medium.title || t("mediaUntitled")
            } · ${medium.format || t("mediaUnspecified")}`;
            return (
              <section className="min-w-0" key={medium.key} aria-label={label}>
                <h3 className={`${subHeading} mb-1.5`}>{label}</h3>
                {medium.tracks.length ? (
                  <LibraryArtistReleaseTracksView
                    locale={locale}
                    releaseTitle={label}
                    tracks={medium.tracks}
                  />
                ) : (
                  <p className={meta}>{t("mediaPositionsUnspecified")}</p>
                )}
              </section>
            );
          })
        ) : (
          <p className={meta}>{t("mediaNotSaved")}</p>
        )}
        {!media.length && fallbackTracks?.length ? (
          <div className="min-w-0">
            <LibraryArtistReleaseTracksView
              locale={locale}
              releaseTitle={heading.title}
              tracks={fallbackTracks}
            />
          </div>
        ) : null}
        {media.length && unassignedTracks?.length ? (
          <div className="min-w-0">
            <p className={meta}>{t("positionsWithoutMedia")}</p>
            <LibraryArtistReleaseTracksView
              locale={locale}
              releaseTitle={heading.title}
              tracks={unassignedTracks}
            />
          </div>
        ) : null}
      </section>
      <ReleasePublicationPreviewDialog
        locale={locale}
        count={publicationCount}
        source={publication}
      />
      {cover && (
        <ReleaseCoverEditorDialog
          locale={locale}
          releaseTitle={heading.title}
        />
      )}
    </section>
  );

  return cover ? (
    <ReleaseCoverEditorOutlet source={cover}>
      {content}
    </ReleaseCoverEditorOutlet>
  ) : (
    content
  );
}
