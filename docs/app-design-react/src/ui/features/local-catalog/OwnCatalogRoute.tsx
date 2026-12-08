import { useEffect, useLayoutEffect, useRef, useState } from "react";
import {
  pushHashState,
  replaceHashState,
  useHashLocation,
} from "../../app/hashLocation";
import type { Locale } from "../../i18n/types";
import {
  LocalCatalogScreenView,
  type LocalCatalogScreenViewProps,
} from "./LocalCatalogScreenView";
import {
  defaultLocalCatalogRoute,
  type LocalCatalogType,
  localCatalogRouteHref,
  localCatalogTypes,
  parseLocalCatalogRoute,
} from "./localCatalogRoute";
import type {
  OwnCatalogAdapter,
  OwnCatalogDetail,
  OwnCatalogEditorDraft,
  OwnCatalogPage,
  OwnCatalogSaveResult,
} from "./OwnCatalogAdapter";

type EditorVisit = { hash: string; draft: OwnCatalogEditorDraft };
type SaveNotice = { kind: "created" | "updated"; hash: string };
type ReadResult<T> =
  | { kind: "ready"; data: T }
  | { kind: "error"; message?: string };
type ReadState<T> = { key: string; revision: unknown; result: ReadResult<T> };

function failure(reason: unknown): ReadResult<never> {
  return {
    kind: "error",
    message: reason instanceof Error ? reason.message : undefined,
  };
}

function scoped<T>(
  state: ReadState<T> | undefined,
  key: string,
  revision: unknown,
) {
  if (state?.key === key && Object.is(state.revision, revision))
    return state.result;
}

const pageCount = (total: number, limit: number) =>
  Math.max(1, Math.ceil(total / limit));

export function OwnCatalogRoute({
  locale,
  useAdapter,
}: {
  locale: Locale;
  useAdapter: () => OwnCatalogAdapter;
}) {
  const adapter = useAdapter();
  const latest = useRef(adapter);
  useLayoutEffect(() => {
    latest.current = adapter;
  }, [adapter]);
  const { pageSize, revision } = adapter;
  const hash = useHashLocation();
  const { type, id } = parseLocalCatalogRoute(hash) ?? defaultLocalCatalogRoute;

  const [filterInput, setFilterInput] = useState("");
  const [query, setQuery] = useState("");
  const [page, setPage] = useState(1);
  const [tabVisit, setTabVisit] = useState({ type, serial: 0 });
  if (tabVisit.type !== type) {
    setTabVisit({ type, serial: tabVisit.serial + 1 });
    setPage(1);
  }
  const [listVersion, setListVersion] = useState(0);
  const refreshList = () => setListVersion((value) => value + 1);
  const [counts, setCounts] = useState<
    Partial<Record<LocalCatalogType, number>>
  >({});
  const countSnapshots = useRef<
    Partial<Record<LocalCatalogType, { version: number; revision: unknown }>>
  >({});
  const [list, setList] = useState<ReadState<OwnCatalogPage>>();
  const [detail, setDetail] = useState<ReadState<OwnCatalogDetail>>();
  const [detailVersion, setDetailVersion] = useState(0);
  const retryDetail = () => setDetailVersion((value) => value + 1);
  const [editor, setEditor] = useState<EditorVisit>();
  const activeEditor = useRef<EditorVisit | undefined>(undefined);
  const [visit, setVisit] = useState({ hash, serial: 0 });
  const [notice, setNotice] = useState<SaveNotice>();
  const [writes, setWrites] = useState(0);
  const pendingWrites = useRef(0);
  const mounted = useRef(false);

  if (visit.hash !== hash) {
    setVisit({ hash, serial: visit.serial + 1 });
    setEditor(undefined);
    if (notice?.hash !== hash) setNotice(undefined);
  }

  useLayoutEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      activeEditor.current = undefined;
    };
  }, []);

  useLayoutEffect(() => {
    if (activeEditor.current?.hash !== hash) activeEditor.current = undefined;
  }, [hash]);

  useEffect(() => {
    const next = filterInput.trim();
    if (next === query) return;
    const timer = window.setTimeout(() => {
      setQuery(next);
      setPage(1);
    }, 300);
    return () => window.clearTimeout(timer);
  }, [filterInput, query]);

  const listKey = JSON.stringify([
    type,
    tabVisit.serial,
    query,
    page,
    pageSize,
    listVersion,
  ]);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    void (async () => {
      try {
        const data = await latest.current.list(
          { type, query, limit: pageSize, offset: (page - 1) * pageSize },
          signal,
        );
        if (signal.aborted) return;
        const last = pageCount(data.total, pageSize);
        if (page > last) {
          setPage(last);
          return;
        }
        setList({ key: listKey, revision, result: { kind: "ready", data } });
        if (!query) {
          countSnapshots.current[type] = { version: listVersion, revision };
          setCounts((current) => ({ ...current, [type]: data.total }));
        }
      } catch (reason) {
        if (!signal.aborted)
          setList({ key: listKey, revision, result: failure(reason) });
      }
    })();
    return () => controller.abort();
  }, [listKey, listVersion, page, pageSize, query, revision, type]);

  const countTypeFromList = query ? undefined : type;
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    for (const kind of localCatalogTypes) {
      if (kind === countTypeFromList) continue;
      const previous = countSnapshots.current[kind];
      if (
        previous?.version === listVersion &&
        Object.is(previous.revision, revision)
      )
        continue;
      void (async () => {
        try {
          const data = await latest.current.list(
            { type: kind, query: "", limit: 1, offset: 0 },
            signal,
          );
          if (!signal.aborted) {
            countSnapshots.current[kind] = { version: listVersion, revision };
            setCounts((current) => ({ ...current, [kind]: data.total }));
          }
        } catch {
          // A badge count is supplemental; the actual list surfaces failures.
        }
      })();
    }
    return () => controller.abort();
  }, [countTypeFromList, listVersion, revision]);

  const detailKey = JSON.stringify([type, id, visit.serial, detailVersion]);
  const detailRead = useRef<
    { key: string; revision: unknown; controller: AbortController } | undefined
  >(undefined);
  // Register each committed detail read before a pending save can publish its snapshot.
  useLayoutEffect(() => {
    if (!id) return;
    const controller = new AbortController();
    detailRead.current = { key: detailKey, revision, controller };
    const { signal } = controller;
    void (async () => {
      try {
        const data = await latest.current.read({ type, id }, signal);
        if (!signal.aborted)
          setDetail({
            key: detailKey,
            revision,
            result: data ? { kind: "ready", data } : { kind: "error" },
          });
      } catch (reason) {
        if (!signal.aborted)
          setDetail({ key: detailKey, revision, result: failure(reason) });
      }
    })();
    return () => {
      controller.abort();
      detailRead.current = undefined;
    };
  }, [detailKey, id, revision, type]);

  function closeEditor() {
    activeEditor.current = undefined;
    setEditor(undefined);
  }

  function openEditor(prepare: () => OwnCatalogEditorDraft) {
    if (pendingWrites.current) return;
    const next = { hash, draft: prepare() };
    activeEditor.current = next;
    setNotice(undefined);
    setEditor(next);
  }

  function openDetails(kind: LocalCatalogType, recordId: string) {
    const href = localCatalogRouteHref({ type: kind, id: recordId });
    setNotice(undefined);
    pushHashState(href, { ownCatalogDetail: href });
    return href;
  }

  function closeDetails() {
    setNotice(undefined);
    const href = localCatalogRouteHref({ type, id });
    if (window.history.state?.ownCatalogDetail === href) {
      window.history.back();
    } else {
      replaceHashState(localCatalogRouteHref({ type }));
    }
  }

  async function write<T>(command: () => T | Promise<T>): Promise<T> {
    setWrites(++pendingWrites.current);
    try {
      return await command();
    } finally {
      --pendingWrites.current;
      if (mounted.current) setWrites(pendingWrites.current);
    }
  }

  async function save(
    visit: EditorVisit,
    command: () => OwnCatalogSaveResult | Promise<OwnCatalogSaveResult>,
  ) {
    const isCurrent = () =>
      mounted.current &&
      activeEditor.current === visit &&
      window.location.hash === visit.hash;
    if (!isCurrent()) return;
    const refreshEditedDetail = () => {
      if (!id || !mounted.current) return;
      const current = parseLocalCatalogRoute(window.location.hash);
      if (current?.type === type && current.id === id) retryDetail();
    };
    let result: OwnCatalogSaveResult;
    try {
      result = await write(command);
    } catch (error) {
      if (!isCurrent()) refreshEditedDetail();
      throw error;
    }
    if (!mounted.current) return;
    refreshList();
    if (!isCurrent()) {
      refreshEditedDetail();
      return;
    }
    closeEditor();
    if (!id) {
      const href = openDetails(type, result.id);
      setNotice({ kind: "created", hash: href });
    } else {
      const read = detailRead.current;
      if (result.detail && read) {
        read.controller.abort();
        setDetail({
          key: read.key,
          revision: read.revision,
          result: { kind: "ready", data: result.detail },
        });
      } else {
        retryDetail();
      }
      setNotice({ kind: "updated", hash });
    }
  }

  async function saveRelated<T>(command: () => T | Promise<T>) {
    const result = await write(command);
    if (mounted.current) refreshList();
    return result;
  }

  const visibleEditor = editor?.hash === hash ? editor : undefined;
  const draft = visibleEditor?.draft;
  let editorSlot: LocalCatalogScreenViewProps["editor"] = null;
  if (visibleEditor && draft) {
    const common = {
      useGenreCatalog: adapter.useGenreCatalog,
      onBack: () => {
        if (!pendingWrites.current) closeEditor();
      },
    };
    const related = {
      findArtists: adapter.findArtists,
      saveArtist: (data: Parameters<OwnCatalogAdapter["saveArtist"]>[0]) =>
        saveRelated(() => adapter.saveArtist(data)),
    };
    if (draft.kind === "artists") {
      editorSlot = {
        kind: draft.kind,
        actor: {
          ...common,
          initialValues: draft.initialValues,
          onSave: (values) => save(visibleEditor, () => draft.save(values)),
        },
      };
    } else if (draft.kind === "recordings") {
      editorSlot = {
        kind: draft.kind,
        actor: {
          ...common,
          ...related,
          initialValues: draft.initialValues,
          onSave: (values) => save(visibleEditor, () => draft.save(values)),
        },
      };
    } else {
      editorSlot = {
        kind: draft.kind,
        actor: {
          ...common,
          ...related,
          initialValues: draft.initialValues,
          artists: [...(draft.artists ?? []), ...(adapter.artists ?? [])],
          recordings: [
            ...(draft.recordings ?? []),
            ...(adapter.recordings ?? []),
          ],
          findRecordings: adapter.findRecordings,
          saveRecording: (data) =>
            saveRelated(() => adapter.saveRecording(data)),
          onSave: (values) => save(visibleEditor, () => draft.save(values)),
        },
      };
    }
  }

  const result = scoped(list, listKey, revision);
  const currentPage = result?.kind === "ready" ? result.data : undefined;
  const record = scoped(detail, detailKey, revision);
  const edit = record?.kind === "ready" ? record.data.prepareEdit : undefined;
  return (
    <LocalCatalogScreenView
      list={{
        locale,
        counts,
        selectedTab: type,
        onTabChange: (next) => {
          if (next === type) return;
          closeEditor();
          setNotice(undefined);
          pushHashState(localCatalogRouteHref({ type: next }));
        },
        filter: filterInput,
        hasFilter: Boolean(query && counts[type] !== 0),
        onFilterChange: setFilterInput,
        onClearFilter: () => {
          setFilterInput("");
          setQuery("");
          setPage(1);
        },
        onCreate: () => openEditor(() => adapter.prepareCreate({ type })),
        createDisabled: Boolean(writes),
        loading: !result,
        loaded: Boolean(currentPage),
        failure: result?.kind === "error" ? result : undefined,
        page: currentPage && {
          total: currentPage.total,
          rows: currentPage.rows.map((row) => ({
            ...row,
            onOpen: () => openDetails(type, row.id),
          })),
        },
        pageNumber: currentPage ? page : 1,
        pageCount: pageCount(currentPage?.total ?? 0, pageSize),
        busy: !currentPage || filterInput.trim() !== query,
        onRetry: refreshList,
        onPageChange: setPage,
      }}
      notice={
        notice?.hash === hash
          ? {
              kind: notice.kind,
              description: adapter.noticeDescription?.[locale],
            }
          : null
      }
      details={
        id && !editorSlot
          ? {
              title: record?.kind === "ready" ? record.data.title : undefined,
              onBack: closeDetails,
              onEdit: edit && !writes ? () => openEditor(edit) : undefined,
              body:
                record?.kind === "ready"
                  ? {
                      kind: "record",
                      facts: record.data.facts,
                      tracks: record.data.tracks,
                    }
                  : record?.kind === "error"
                    ? {
                        kind: "error",
                        message: record.message,
                        onRetry: retryDetail,
                      }
                    : { kind: "loading" },
            }
          : null
      }
      editor={editorSlot}
    />
  );
}
