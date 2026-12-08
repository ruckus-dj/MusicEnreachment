import type { ComponentProps } from "react";
import { useEffect, useRef, useState } from "react";
import {
  Disclosure,
  DisclosureGroup,
  DisclosurePanel,
  Heading,
} from "react-aria-components";
import { ActiveFilterTags } from "../../components/ActiveFilterTags";
import { AppButton } from "../../components/AppButton";
import { AppIcon } from "../../components/AppIcon";
import type { Locale } from "../../i18n/types";
import { ArtistEditionRowView } from "./ArtistEditionRowView";
import {
  ArtistMissingGroupChooserOutlet,
  type ArtistMissingGroupChooserSource,
} from "./ArtistMissingGroupChooserView";
import type { ArtistReleasePositionsSource } from "./ArtistReleasePositionsView";
import { type CatalogueMessage, catalogueMessage } from "./catalogueMessages";
import { catalogueStyles } from "./catalogueStyles";
import {
  type EntityRematchModel,
  EntityRematchView,
} from "./EntityRematchView";
import { LibraryArtistHeadingView } from "./LibraryArtistHeadingView";
import type { LibraryArtistPhoto } from "./LibraryArtistPhoto";
import {
  LibraryCatalogQueryControls,
  libraryActiveFilterTags,
} from "./LibraryCatalogControls";
import type { LibraryStateFilter } from "./LibraryCatalogFilterView";
import {
  type LibraryDeletionControlModel,
  LibraryDeletionControlOutlet,
  type LibraryReleaseDeletionSource,
} from "./LibraryDeletionControlOutlet";
import { LibraryDeletionControlView } from "./LibraryDeletionControlView";
import { LibraryPaginationControls } from "./LibraryPaginationView";
import type {
  LibraryAvailabilityFilter,
  LibraryPublicationFilter,
} from "./libraryDetailRoute";
import { MusicBrainzSourceLink } from "./MusicBrainzSourceLink";
import {
  ArtistMetadataCardOutlet,
  type ArtistMetadataCardSource,
} from "./metadata/ArtistMetadataCardLoaderView";
import type { ReleaseMetadataEditorSource } from "./metadata/ReleaseMetadataEditorOutlet";
import { TrackProviderRefreshView } from "./TrackScreenView";
import type { useLibraryArtistRouteState } from "./useLibraryArtistRouteState";

export type ArtistHeadingModel = {
  name: string;
  disambiguation?: string | null;
  genres: readonly string[];
  palette?: string;
  /** Optional credited portrait; the compact monogram is the fallback. */
  photo?: LibraryArtistPhoto | null;
  /** Exact MusicBrainz artist page, rendered as the header source link. */
  providerHref?: string;
  count: {
    releases: number;
    positions: number;
    published: number;
    available?: number;
    missing: number;
    local: number;
  };
  discographyComplete?: boolean;
  selection?: {
    total: number;
    selected: number;
    onChange?: (value: boolean) => void;
  };
};

/** Deletion accepts a ready workflow or mounts its reader in the details panel. */
export type ArtistDeletionAction =
  | {
      kind: "dialog";
      control: LibraryDeletionControlModel | LibraryReleaseDeletionSource;
    }
  | { kind: "button"; isDisabled: boolean; onPress?: () => void };

type ReleaseSelection = {
  isSelected: boolean;
  isIndeterminate?: boolean;
  isDisabled?: boolean;
  onChange?: (selected: boolean) => void;
};

export type ArtistEditionModel = {
  key: string;
  title: string;
  /** Release detail route; omitted by hosts without a release screen. */
  titleHref?: string;
  year: string;
  catalog: string;
  /** Preformatted accessibility label: title · year · catalogue number. */
  ariaLabel: string;
  artwork: {
    palette?: string;
    title: string;
    imageSrc?: string;
    imageAlt?: string;
  };
  /** Total duration in seconds, or `null` when any position is unknown. */
  durationSeconds?: number | null;
  /** Provider attribution text, already resolved by the host. */
  providerText?: string;
  positionCount: number;
  country: string;
  label: string;
  availableCount?: number;
  publishedCount: number;
  /** Declared provider total, present only when the provider cache is complete. */
  providerTrackCount: number | null;
  metadataChangedCount: number;
  selection?: ReleaseSelection;
  trackSelection?: ReleaseSelection;
  /** Direct data or a reader mounted only while this edition is expanded. */
  positions?: ArtistReleasePositionsSource;
  editor?: ReleaseMetadataEditorSource;
};

export type ArtistMissingGroupCredit = {
  name: string;
  href?: string | null;
  joinPhrase?: string | null;
};

export type ArtistMissingGroupModel = {
  key: string;
  title: string;
  artistName: string;
  originalReleaseDate?: string | null;
  providerKey?: string;
  providerHref?: string;
  artistCredits?: readonly ArtistMissingGroupCredit[];
  chooser: ArtistMissingGroupChooserSource;
};

export type ArtistTagFocus = {
  scope: "artist" | "release";
  releaseId?: string;
  ref: (node: HTMLDivElement | null) => void;
};

/** One ordered server row: a local edition or an absent provider group. */
export type ArtistReleaseRowModel =
  | { kind: "edition"; edition: ArtistEditionModel }
  | { kind: "missing-group"; group: ArtistMissingGroupModel };

/** Separate release transport states; the heading stays visible while loading. */
type ArtistReleasesModel =
  | { state: "loading"; message: string }
  | {
      state: "error";
      message: string;
      retryLabel: string;
      onRetry: () => void;
    }
  | {
      state: "empty";
      title: string;
      description: string;
      pagination?: ComponentProps<typeof LibraryPaginationControls> | null;
    }
  | {
      state: "ready";
      rows: readonly ArtistReleaseRowModel[];
      pagination?: ComponentProps<typeof LibraryPaginationControls> | null;
    };

/** Artist transport states shown before a heading is available. */
type ArtistStatusModel =
  | { state: "loading"; message: string }
  | {
      state: "error";
      message: string;
      retryLabel: string;
      onRetry: () => void;
    };

export type ArtistScreenViewContent = {
  deletion: ArtistDeletionAction;
  providerIssue?: string;
  entityRematch?: EntityRematchModel;
  metadata: ArtistMetadataCardSource;
  query: string;
  filter: LibraryStateFilter;
  onQueryChange: (value: string) => void;
  onFilterChange: (value: LibraryStateFilter) => void;
  /** Canonical independent filter axes; tags render each non-default axis. */
  publication?: LibraryPublicationFilter;
  availability?: LibraryAvailabilityFilter;
  /** Atomically clears only the publication axis, preserving query/availability. */
  onPublicationChange?: (value: LibraryPublicationFilter) => void;
  /** Atomically clears only the availability axis, preserving query/publication. */
  onAvailabilityChange?: (value: LibraryAvailabilityFilter) => void;
  /** Clears search and both canonical filter axes in one navigation. */
  onResetFilters?: () => void;
  editionsKey: string;
  releases: ArtistReleasesModel;
  expandedReleaseId?: string;
  tagFocus?: ArtistTagFocus;
};

type ArtistScreenViewProps =
  | {
      locale: Locale;
      libraryHref: string;
      heading: null;
      /** Omitted means the link does not resolve to a library artist. */
      status?: ArtistStatusModel;
    }
  | ({
      locale: Locale;
      libraryHref: string;
      heading: ArtistHeadingModel;
    } & ArtistScreenViewContent);

type ArtistLoadState =
  | { state: "loading" }
  | { state: "error"; message: string; onRetry: () => void };

/** Data and service actions returned by the host, without screen controls. */
export type LibraryArtistPageData = { outcome?: "artist-deleted" } & (
  | { locale: Locale; heading: null; status?: ArtistLoadState }
  | ({
      locale: Locale;
      heading: ArtistHeadingModel;
      releases:
        | ArtistLoadState
        | {
            state: "ready";
            rows: readonly ArtistReleaseRowModel[];
            total?: number;
          };
    } & Pick<
      ArtistScreenViewContent,
      | "deletion"
      | "providerIssue"
      | "entityRematch"
      | "metadata"
      | "expandedReleaseId"
      | "tagFocus"
    >)
);

/** Binds route controls and localizes the release list's transport states. */
export function buildLibraryArtistScreenViewProps(
  page: LibraryArtistPageData,
  routeState: ReturnType<typeof useLibraryArtistRouteState>,
): ArtistScreenViewProps {
  const { request, libraryHref, pageHref, controls } = routeState;
  const { locale } = page;
  if (!page.heading) {
    const { status } = page;
    return {
      locale,
      libraryHref,
      heading: null,
      status:
        status?.state === "loading"
          ? { ...status, message: catalogueMessage(locale, "loadingArtist") }
          : status && {
              ...status,
              retryLabel: catalogueMessage(locale, "retry"),
            },
    };
  }

  const { releases } = page;
  const { offset, limit, query, publication, availability } = request;
  let releaseState: ArtistReleasesModel;
  if (releases.state === "loading") {
    releaseState = {
      state: "loading",
      message: catalogueMessage(locale, "loadingReleases"),
    };
  } else if (releases.state === "error") {
    releaseState = {
      ...releases,
      retryLabel: catalogueMessage(locale, "retry"),
    };
  } else {
    const { rows, total } = releases;
    const of = catalogueMessage(locale, "of");
    const pagination =
      total !== undefined && (offset > 0 || total > limit)
        ? {
            label: catalogueMessage(locale, "releasePages"),
            status: rows.length
              ? `${offset + 1}–${Math.min(offset + limit, total)} ${of} ${total}`
              : `0 ${of} ${total}`,
            previous: {
              label: catalogueMessage(locale, "previous"),
              disabled: offset === 0,
              href: pageHref(Math.max(0, offset - limit)),
            },
            next: {
              label: catalogueMessage(locale, "next"),
              disabled: offset + limit >= total,
              href: pageHref(offset + limit),
            },
          }
        : null;
    releaseState = rows.length
      ? { state: "ready", rows, pagination }
      : {
          state: "empty",
          title: catalogueMessage(locale, "noReleasesFound"),
          description: catalogueMessage(
            locale,
            query || publication !== "all" || availability !== "all"
              ? "changeFilters"
              : "artistHasNoReleases",
          ),
          pagination,
        };
  }
  return {
    ...page,
    ...controls,
    libraryHref,
    editionsKey: request.artistId,
    releases: releaseState,
  };
}

const statePanelClass =
  "grid justify-items-start gap-2 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-5 text-sm [&>h2]:m-0 [&>h2]:text-base [&>h2]:font-semibold [&>p]:m-0 [&>p]:text-[var(--muted)]";

const copy = {
  en: {
    details: "Details",
    releases: "Releases",
  },
  ru: {
    details: "Сведения",
    releases: "Издания",
  },
} as const;

const detailsDisclosureClass = "group mb-5 min-w-0";
const detailsTriggerClass =
  "flex w-full items-center justify-between gap-3 rounded-xl border border-[var(--line)] bg-[var(--surface)] px-4 py-3 text-left font-medium text-[var(--ink)] hover:bg-[var(--raised)] focus-visible:outline-2 focus-visible:outline-[var(--focus)] focus-visible:outline-offset-2";
const detailsPanelClass = "mt-3 grid min-w-0 gap-3";
const detailsDangerClass = `flex flex-wrap items-center gap-2 rounded-xl border border-[var(--line)] bg-[var(--surface)] px-4 py-3 ${catalogueStyles.artistDanger}`;

function MissingGroupCredits({
  credits,
}: {
  credits: readonly ArtistMissingGroupCredit[];
}) {
  const occurrences = new Map<string, number>();
  return (
    <>
      {credits.map((credit, index) => {
        const identity = `${credit.name}\u0000${credit.href ?? ""}\u0000${credit.joinPhrase ?? ""}`;
        const occurrence = occurrences.get(identity) ?? 0;
        occurrences.set(identity, occurrence + 1);
        return (
          <span key={`${identity}-${occurrence}`}>
            {credit.href ? (
              <a href={credit.href}>{credit.name}</a>
            ) : (
              credit.name
            )}
            {credit.joinPhrase ?? (index < credits.length - 1 ? " " : "")}
          </span>
        );
      })}
    </>
  );
}

/**
 * Copy-ready artist screen composition.
 *
 * The host owns reads, writes and selection. Prepared models mount fixed
 * metadata, edition and deletion views; lazy live workflows can still bind
 * their own narrow actors.
 */
export function ArtistScreenView(props: ArtistScreenViewProps) {
  const { locale, libraryHref } = props;
  const m = (key: CatalogueMessage, values?: Record<string, string | number>) =>
    catalogueMessage(locale, key, values);
  const searchInputRef = useRef<HTMLInputElement>(null);
  const text = copy[locale];
  const requestedTagFocus = props.heading ? props.tagFocus : undefined;
  const artistKey = props.heading ? props.editionsKey : undefined;
  const tagFocusRef =
    requestedTagFocus?.scope === "artist" ? requestedTagFocus.ref : undefined;
  const [expandedArtistKey, setExpandedArtistKey] = useState(
    tagFocusRef ? artistKey : undefined,
  );
  const detailsExpanded =
    artistKey !== undefined && expandedArtistKey === artistKey;
  useEffect(() => {
    setExpandedArtistKey((current) =>
      tagFocusRef || current === artistKey ? artistKey : undefined,
    );
  }, [artistKey, tagFocusRef]);

  if (!props.heading)
    return (
      <section className={catalogueStyles.object}>
        <nav className={catalogueStyles.heroBack} aria-label={m("navigation")}>
          <a href={libraryHref}>{m("backToLibrary")}</a>
        </nav>
        {props.status?.state === "loading" ? (
          <p className={statePanelClass} role="status">
            {props.status.message}
          </p>
        ) : props.status?.state === "error" ? (
          <section
            className={`${statePanelClass} text-[var(--error)]`}
            role="alert"
          >
            <p>{props.status.message}</p>
            <AppButton onPress={props.status.onRetry}>
              {props.status.retryLabel}
            </AppButton>
          </section>
        ) : (
          <header className={catalogueStyles.objectHeader}>
            <div>
              <h1>{m("artistNotFound")}</h1>
              <p>{m("artistLinkMismatch")}</p>
            </div>
            <a href={libraryHref}>{m("allLibrary")}</a>
          </header>
        )}
      </section>
    );

  const {
    heading,
    deletion,
    providerIssue,
    entityRematch,
    query,
    filter,
    onQueryChange,
    onFilterChange,
    publication,
    availability,
    onPublicationChange,
    onAvailabilityChange,
    onResetFilters,
    editionsKey,
    releases,
    expandedReleaseId,
  } = props;

  const activeFilterTags = libraryActiveFilterTags(
    locale,
    query,
    filter,
    publication && availability ? { publication, availability } : undefined,
  );

  return (
    <section className={catalogueStyles.object} aria-labelledby="artist-title">
      <nav className={catalogueStyles.heroBack} aria-label={m("navigation")}>
        <a href={libraryHref}>{m("backToLibrary")}</a>
      </nav>
      <LibraryArtistHeadingView
        locale={locale}
        name={heading.name}
        disambiguation={heading.disambiguation}
        genres={heading.genres}
        palette={heading.palette}
        photo={heading.photo}
        providerHref={heading.providerHref}
        count={heading.count}
        discographyComplete={heading.discographyComplete}
        selection={heading.selection}
      />
      {providerIssue && <TrackProviderRefreshView issue={providerIssue} />}
      {providerIssue && entityRematch && (
        <EntityRematchView {...entityRematch} />
      )}
      <Disclosure
        className={detailsDisclosureClass}
        isExpanded={detailsExpanded}
        onExpandedChange={(expanded) =>
          setExpandedArtistKey(expanded ? artistKey : undefined)
        }
      >
        <Heading level={2} className="m-0">
          <AppButton
            slot="trigger"
            variant="ghost"
            className={detailsTriggerClass}
          >
            <span>{text.details}</span>
            <AppIcon
              name="chevronRight"
              className="size-4 text-[var(--muted)] transition-transform group-data-[expanded]:rotate-90 motion-safe:duration-150"
            />
          </AppButton>
        </Heading>
        <DisclosurePanel className={detailsPanelClass}>
          <div
            ref={detailsExpanded ? tagFocusRef : undefined}
            tabIndex={tagFocusRef ? -1 : undefined}
            className="grid min-w-0 gap-3"
          >
            <ArtistMetadataCardOutlet
              key={editionsKey}
              source={props.metadata}
              locale={locale}
            />
          </div>
          <div className={detailsDangerClass}>
            {deletion.kind === "dialog" ? (
              "useModel" in deletion.control ||
              "prepare" in deletion.control ? (
                <LibraryDeletionControlOutlet
                  locale={locale}
                  kind="artist"
                  source={deletion.control}
                />
              ) : (
                <LibraryDeletionControlView
                  locale={locale}
                  kind="artist"
                  {...deletion.control}
                />
              )
            ) : (
              <AppButton
                className="border-[color-mix(in_srgb,var(--error)_45%,var(--control))]! bg-transparent! text-[var(--error)]!"
                isDisabled={deletion.isDisabled}
                onPress={deletion.onPress}
              >
                {m("deleteArtist")}
              </AppButton>
            )}
          </div>
        </DisclosurePanel>
      </Disclosure>
      <section className="min-w-0" aria-labelledby="artist-releases-title">
        <h2
          id="artist-releases-title"
          className="m-0 mb-3 text-base font-semibold"
        >
          {text.releases}
        </h2>
        <div className={catalogueStyles.controls}>
          <LibraryCatalogQueryControls
            locale={locale}
            search={query}
            onSearch={onQueryChange}
            filter={filter}
            onFilter={onFilterChange}
            inputRef={searchInputRef}
          />
          <ActiveFilterTags
            locale={locale}
            items={activeFilterTags}
            focusTargetRef={searchInputRef}
            onRemove={(id) => {
              if (id === "search") onQueryChange("");
              else if (id === "publication") onPublicationChange?.("all");
              else if (id === "availability") onAvailabilityChange?.("all");
              else if (id === "status") onFilterChange("all");
            }}
            onReset={
              onResetFilters ??
              (() => {
                onQueryChange("");
                onFilterChange("all");
              })
            }
          />
        </div>
        {releases.state === "loading" ? (
          <p className={statePanelClass} role="status">
            {releases.message}
          </p>
        ) : releases.state === "error" ? (
          <section
            className={`${statePanelClass} text-[var(--error)]`}
            role="alert"
          >
            <p>{releases.message}</p>
            <AppButton onPress={releases.onRetry}>
              {releases.retryLabel}
            </AppButton>
          </section>
        ) : releases.state === "empty" ? (
          <>
            <section className={statePanelClass}>
              <h2>{releases.title}</h2>
              <p>{releases.description}</p>
            </section>
            {releases.pagination && (
              <LibraryPaginationControls {...releases.pagination} />
            )}
          </>
        ) : (
          <>
            <DisclosureGroup
              key={editionsKey}
              className={catalogueStyles.editions}
              allowsMultipleExpanded
              defaultExpandedKeys={
                expandedReleaseId ? new Set([expandedReleaseId]) : undefined
              }
            >
              {releases.rows.map((row) =>
                row.kind === "edition" ? (
                  <ArtistEditionRowView
                    key={row.edition.key}
                    locale={locale}
                    edition={row.edition}
                    tagFocus={requestedTagFocus}
                  />
                ) : (
                  <div className={catalogueStyles.albumRow} key={row.group.key}>
                    <article
                      className={`${catalogueStyles.albumCard} grid gap-2 p-5`}
                    >
                      <Heading level={2} className="m-0 text-base">
                        {row.group.title}
                      </Heading>
                      <span className={catalogueStyles.albumMeta}>
                        {row.group.originalReleaseDate || m("dateNotSpecified")}
                        {row.group.artistCredits?.length ? (
                          <>
                            {" · "}
                            <MissingGroupCredits
                              credits={row.group.artistCredits}
                            />
                          </>
                        ) : row.group.artistName ? (
                          <> · {row.group.artistName}</>
                        ) : null}
                      </span>
                      {row.group.providerHref ? (
                        <MusicBrainzSourceLink
                          href={row.group.providerHref}
                          locale={locale}
                        />
                      ) : row.group.providerKey ? (
                        <span className={catalogueStyles.albumMeta}>
                          {m("musicBrainzId")}: {row.group.providerKey}
                        </span>
                      ) : null}
                      <ArtistMissingGroupChooserOutlet
                        source={row.group.chooser}
                        locale={locale}
                        groupTitle={row.group.title}
                      />
                    </article>
                  </div>
                ),
              )}
            </DisclosureGroup>
            {releases.pagination && (
              <LibraryPaginationControls {...releases.pagination} />
            )}
          </>
        )}
      </section>
    </section>
  );
}
