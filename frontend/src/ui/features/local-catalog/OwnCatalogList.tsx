import { useRef } from "react";
import { Button, Tab, TabList, TabPanel, Tabs } from "react-aria-components";
import { ActiveFilterTags } from "../../components/ActiveFilterTags";
import { AppButton } from "../../components/AppButton";
import { AppIcon } from "../../components/AppIcon";
import { AppSearchField } from "../../components/AppSearchField";
import { AppToolbar } from "../../components/AppToolbar";
import { PageHeader } from "../../components/PageHeader";
import { ui } from "../../components/uiStyles";
import type { Locale } from "../../i18n/types";
import { formatLocalDuration } from "../local-release/localReleaseFormModel";
import { type LocalCatalogType, localCatalogTypes } from "./localCatalogRoute";
import { OwnCatalogPagination } from "./OwnCatalogPagination";
import {
  type OwnCatalogMessage,
  ownCatalogMessage,
} from "./ownCatalogMessages";

type OwnCatalogRowDetail =
  | {
      kind: "artists";
      genres?: readonly string[];
      sortName?: string | null;
      linkedReleaseCount?: number;
    }
  | {
      kind: "recordings";
      artistCredit?: string;
      durationMs?: string | number | null;
      genres?: readonly string[];
    }
  | {
      kind: "releases";
      artistCredit?: string;
      trackCount?: number;
      disambiguation?: string | null;
      releaseDate?: string | null;
      country?: string | null;
      format?: string | null;
      label?: string | null;
      catalogNumber?: string | null;
    };

/**
 * Display data and the route controller's action for the row behind `id`.
 */
export type OwnCatalogListRow = {
  id: string;
  title: string;
  detail: OwnCatalogRowDetail;
  onOpen: () => void;
};

export type OwnCatalogListPage = {
  rows: readonly OwnCatalogListRow[];
  total: number;
};

export type OwnCatalogListProps = {
  locale: Locale;
  counts: Readonly<Partial<Record<LocalCatalogType, number>>>;
  selectedTab: LocalCatalogType;
  onTabChange: (key: LocalCatalogType) => void;
  filter: string;
  hasFilter: boolean;
  onFilterChange: (value: string) => void;
  onClearFilter: () => void;
  onCreate: () => void;
  createDisabled?: boolean;
  loading?: boolean;
  loaded?: boolean;
  failure?: { message?: string };
  page?: OwnCatalogListPage;
  pageNumber: number;
  pageCount: number;
  busy?: boolean;
  onRetry: () => void;
  onPageChange: (page: number) => void;
};

const tabClass =
  "flex h-8 cursor-pointer items-center gap-2 rounded-md px-3 text-sm font-medium text-[var(--muted)] transition-colors data-[selected]:bg-[var(--surface)] data-[selected]:text-[var(--ink)] data-[selected]:shadow-[0_1px_2px_rgb(0_0_0/0.08)] data-[hovered]:not-data-[selected]:text-[var(--ink)] data-[focus-visible]:outline-2 data-[focus-visible]:outline-[var(--accent)] data-[focus-visible]:outline-offset-2";

const createMessage = {
  releases: "createRelease",
  recordings: "createRecording",
  artists: "createArtist",
} as const;

const emptyMessage = {
  releases: "emptyReleases",
  recordings: "emptyRecordings",
  artists: "emptyArtists",
} as const;

function rowDescription(locale: Locale, detail: OwnCatalogRowDetail) {
  const artistCredit =
    detail.kind !== "artists" && detail.artistCredit
      ? ownCatalogMessage(locale, "artistCredit", {
          artists: detail.artistCredit,
        })
      : undefined;
  const parts =
    detail.kind === "artists"
      ? [
          detail.genres?.join(", "),
          detail.sortName,
          detail.linkedReleaseCount == null
            ? undefined
            : ownCatalogMessage(locale, "linkedReleases", {
                count: detail.linkedReleaseCount,
              }),
        ]
      : detail.kind === "recordings"
        ? [
            artistCredit,
            formatLocalDuration(detail.durationMs),
            detail.genres?.join(", "),
          ]
        : [
            artistCredit,
            detail.trackCount == null
              ? undefined
              : ownCatalogMessage(locale, "trackCount", {
                  count: detail.trackCount,
                }),
            detail.disambiguation,
            detail.releaseDate,
            detail.country,
            detail.format,
            [detail.label, detail.catalogNumber].filter(Boolean).join(" / "),
          ];
  return parts.filter(Boolean).join(" · ");
}

export function OwnCatalogList({
  locale,
  counts,
  selectedTab,
  onTabChange,
  filter,
  hasFilter,
  onFilterChange,
  onClearFilter,
  onCreate,
  createDisabled,
  loading,
  loaded,
  failure,
  page,
  pageNumber,
  pageCount,
  busy,
  onRetry,
  onPageChange,
}: OwnCatalogListProps) {
  const listRows = page?.rows ?? [];
  const filterInputRef = useRef<HTMLInputElement>(null);
  const m = (key: OwnCatalogMessage) => ownCatalogMessage(locale, key);
  return (
    <section className="mx-auto w-full min-w-0 max-w-[1100px]">
      <PageHeader title={m("title")} subtitle={m("description")} />
      <Tabs
        selectedKey={selectedTab}
        onSelectionChange={(key) => {
          const type = localCatalogTypes.find((type) => type === key);
          if (type) onTabChange(type);
        }}
        className="grid min-w-0 gap-4"
      >
        <TabList
          aria-label={m("tabListLabel")}
          className="inline-flex w-fit flex-wrap gap-1 rounded-lg bg-[var(--raised)] p-1"
        >
          {localCatalogTypes.map((type) => {
            const count = counts[type] ?? 0;
            const label = m(type);
            return (
              <Tab
                key={type}
                id={type}
                aria-label={`${label}: ${count}`}
                className={tabClass}
              >
                <span>{label}</span>
                <span
                  aria-hidden="true"
                  className="inline-flex h-5 min-w-5 items-center justify-center rounded-full bg-[var(--surface)] px-1.5 text-xs leading-none font-medium text-[var(--muted)] tabular-nums ring-1 ring-[var(--line)]"
                >
                  {count}
                </span>
              </Tab>
            );
          })}
        </TabList>
        <TabPanel id={selectedTab} className="min-w-0">
          <div className="grid gap-5">
            <AppToolbar label={m("title")}>
              <AppSearchField
                aria-label={m("filterLabel")}
                placeholder={m("filterPlaceholder")}
                value={filter}
                onChange={onFilterChange}
                inputRef={filterInputRef}
                className="w-full max-w-[420px] flex-1"
              />
              <AppButton
                variant="primary"
                isDisabled={createDisabled}
                onPress={onCreate}
              >
                <AppIcon name="plus" />
                {m(createMessage[selectedTab])}
              </AppButton>
            </AppToolbar>
            <ActiveFilterTags
              locale={locale}
              items={
                filter.trim()
                  ? [
                      {
                        id: "query",
                        label: `${m("filterLabel")}: ${filter}`,
                      },
                    ]
                  : []
              }
              focusTargetRef={filterInputRef}
              onRemove={() => onClearFilter()}
              onReset={() => onClearFilter()}
            />
            {loading ? (
              <p className="m-0 text-sm text-[var(--muted)]" role="status">
                {m("loading")}
              </p>
            ) : null}
            {failure ? (
              <div className="grid justify-items-start gap-3 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-5">
                <p className={ui.fieldError} role="alert">
                  {failure.message || m("loadError")}
                </p>
                <AppButton onPress={onRetry}>{m("retry")}</AppButton>
              </div>
            ) : null}
            {!failure && page && loaded && page.total === 0 ? (
              hasFilter ? (
                <div className="grid justify-items-start gap-3 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-6">
                  <p className="m-0 text-sm text-[var(--muted)]">
                    {m("noMatches")}
                  </p>
                  <AppButton onPress={onClearFilter}>
                    {m("clearFilter")}
                  </AppButton>
                </div>
              ) : (
                <p className="m-0 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-6 text-sm text-[var(--muted)]">
                  {m(emptyMessage[selectedTab])}
                </p>
              )
            ) : null}
            {!failure && page && listRows.length > 0 ? (
              <ul
                className={`${ui.tableFrame} m-0 list-none divide-y divide-[var(--line)] p-0`}
              >
                {listRows.map((row) => (
                  <li key={row.id}>
                    <Button
                      className="group flex min-h-14 w-full items-center justify-between gap-4 border-0 bg-transparent px-4 py-3 text-left transition-colors hover:bg-[var(--raised)] focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-[var(--accent)]"
                      isDisabled={busy}
                      onPress={row.onOpen}
                    >
                      <span className="min-w-0">
                        <strong className="block text-sm font-medium text-[var(--ink)] wrap-anywhere">
                          {row.title || "—"}
                        </strong>
                        <small className="mt-0.5 block text-xs text-[var(--muted)] wrap-anywhere">
                          {rowDescription(locale, row.detail)}
                        </small>
                      </span>
                      <AppIcon
                        name="chevronRight"
                        className="size-4 shrink-0 text-[var(--control)] transition-colors group-hover:text-[var(--ink)]"
                      />
                    </Button>
                  </li>
                ))}
              </ul>
            ) : null}
            <OwnCatalogPagination
              locale={locale}
              page={pageNumber}
              totalPages={pageCount}
              totalItems={page?.total ?? 0}
              busy={busy}
              onPageChange={onPageChange}
            />
          </div>
        </TabPanel>
      </Tabs>
    </section>
  );
}
