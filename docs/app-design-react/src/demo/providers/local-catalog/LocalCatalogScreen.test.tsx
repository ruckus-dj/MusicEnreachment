import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { pushHashState } from "../../../ui/app/hashLocation";
import type {
  OwnCatalogAdapter,
  OwnCatalogDetail,
  OwnCatalogSaveResult,
} from "../../../ui/features/local-catalog/OwnCatalogAdapter";
import { OwnCatalogRoute } from "../../../ui/features/local-catalog/OwnCatalogRoute";
import type {
  LocalProviderRecord,
  LocalProviderState,
} from "./localProviderModel";
import { useDemoOwnCatalogAdapter } from "./useLocalCatalogScreenDemoProvider";

function LocalCatalogScreen(
  props: Parameters<typeof useDemoOwnCatalogAdapter>[0],
) {
  function useAdapter() {
    return useDemoOwnCatalogAdapter(props);
  }
  return <OwnCatalogRoute locale="ru" useAdapter={useAdapter} />;
}

const localRelease = (index: number): LocalProviderRecord => ({
  id: `synthetic-release-${index}`,
  key: `synthetic-release-key-${index}`,
  provider: "Local",
  title: `Synthetic Release ${index}`,
  release_group_title: `Synthetic Release ${index}`,
  artistIds: [],
  tracks: [],
});

const externalRelease: LocalProviderRecord = {
  id: "external-release",
  key: "mb-external-release",
  provider: "MusicBrainz",
  title: "External Session",
  release_group_title: "External Session",
  artistIds: [],
  tracks: [],
};

const externalArtist: LocalProviderRecord = {
  id: "external-artist",
  key: "mb-external-artist",
  provider: "MusicBrainz",
  name: "External Artist",
};

const state: LocalProviderState = {
  type: "releases",
  selectedId: null,
  query: "",
  editing: false,
  creating: false,
  draft: null,
  items: {
    releases: [
      ...Array.from({ length: 7 }, (_, index) => localRelease(index + 1)),
      externalRelease,
    ],
    recordings: [],
    artists: [externalArtist],
  },
  notice: "",
};

beforeEach(() => {
  window.history.replaceState(null, "", "#/own-catalog");
});

afterEach(() => {
  window.history.replaceState(null, "", "#/own-catalog");
});

const filter = () => screen.getByLabelText("Фильтр по всем записям");

const pager = () =>
  screen.getByRole("navigation", { name: "Страницы собственного каталога" });

const expectPage = (page: number, pages: number) =>
  waitFor(() =>
    expect(within(pager()).getByRole("status")).toHaveTextContent(
      `Страница ${page} из ${pages}`,
    ),
  );

const row = (title: string) =>
  screen.getByRole("button", { name: new RegExp(`^${title}\\b`) });

it("filters Local records before paging and restores the tab, filter and page after a record", async () => {
  render(<LocalCatalogScreen state={state} onState={() => undefined} />);

  const releasesTab = await screen.findByRole("tab", { name: "Релизы: 7" });
  expect(within(releasesTab).getByText("7")).toBeInTheDocument();
  await expectPage(1, 3);
  expect(row("Synthetic Release 1")).toBeInTheDocument();
  expect(
    within(row("Synthetic Release 1")).getByText("Треков: 0"),
  ).toBeInTheDocument();
  expect(
    screen.queryByRole("button", { name: /^Synthetic Release 7\b/ }),
  ).not.toBeInTheDocument();

  fireEvent.click(
    within(pager()).getByRole("button", { name: "Следующая страница" }),
  );
  await expectPage(2, 3);
  fireEvent.click(
    within(pager()).getByRole("button", { name: "Следующая страница" }),
  );
  await expectPage(3, 3);
  expect(row("Synthetic Release 7")).toBeInTheDocument();

  // A filter match that lives outside the current page returns to the first page.
  fireEvent.change(filter(), { target: { value: "Synthetic Release 1" } });
  expect(
    await screen.findByRole("button", { name: /^Synthetic Release 1\b/ }),
  ).toBeInTheDocument();
  expect(
    screen.queryByRole("button", { name: /^Synthetic Release 7\b/ }),
  ).not.toBeInTheDocument();

  fireEvent.change(filter(), { target: { value: "Synthetic" } });
  await expectPage(1, 3);
  fireEvent.click(
    within(pager()).getByRole("button", { name: "Следующая страница" }),
  );
  await expectPage(2, 3);
  fireEvent.click(row("Synthetic Release 4"));
  expect(
    await screen.findByRole("heading", { name: "Synthetic Release 4" }),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Назад" }));
  expect(await screen.findByLabelText("Фильтр по всем записям")).toHaveValue(
    "Synthetic",
  );
  await expectPage(2, 3);
  expect(row("Synthetic Release 4")).toBeInTheDocument();
  expect(window.location.hash).toBe("#/own-catalog");
  expect(screen.getByRole("tab", { name: /^Релизы/ })).toHaveAttribute(
    "aria-selected",
    "true",
  );

  // External records never become rows and an external-only match is a filter miss.
  fireEvent.change(filter(), { target: { value: "External Session" } });
  expect(
    await screen.findByText("По фильтру ничего не найдено."),
  ).toBeInTheDocument();
  expect(
    screen.queryByRole("button", { name: /^External Session/ }),
  ).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Сбросить фильтр" }));
  await expectPage(1, 3);
  expect(row("Synthetic Release 1")).toBeInTheDocument();

  // An empty tab is distinct from a filter miss, and external artists stay out of the rows.
  fireEvent.click(screen.getByRole("tab", { name: /^Артисты/ }));
  expect(window.location.hash).toBe("#/own-catalog?type=artists");
  expect(await screen.findByText(/пока нет артистов/)).toBeInTheDocument();
  expect(
    screen.queryByText("По фильтру ничего не найдено."),
  ).not.toBeInTheDocument();
  expect(screen.queryByText("External Artist")).not.toBeInTheDocument();
});

it("renders a localized failure for a direct link to a non-Local record", async () => {
  window.history.replaceState(
    null,
    "",
    "#/own-catalog?type=releases&id=external-release",
  );
  render(<LocalCatalogScreen state={state} onState={() => undefined} />);

  expect(screen.getByRole("heading", { name: "Запись" })).toBeInTheDocument();
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Не удалось загрузить данные записи.",
  );
  expect(screen.getByRole("button", { name: "Повторить" })).toBeInTheDocument();
  expect(
    screen.queryByRole("button", { name: "Редактировать" }),
  ).not.toBeInTheDocument();
});

it("opens the accepted ID, keeps that hash on edit, and shows the demo commit notices", async () => {
  function StatefulCatalog() {
    const [catalog, setCatalog] = useState(state);
    return <LocalCatalogScreen state={catalog} onState={setCatalog} />;
  }
  render(<StatefulCatalog />);
  fireEvent.click(screen.getByRole("tab", { name: "Артисты: 0" }));
  fireEvent.click(screen.getByRole("button", { name: "Создать артиста" }));
  fireEvent.change(screen.getByLabelText("Имя · Обязательно"), {
    target: { value: "New Local Artist" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Сохранить" }));

  expect(
    await screen.findByRole("heading", { name: "New Local Artist" }),
  ).toBeInTheDocument();
  const notice = screen.getByRole("status");
  expect(notice).toHaveTextContent("Запись Local создана.");
  expect(notice).toHaveTextContent("изменения хранятся в памяти страницы");
  const createdHash = window.location.hash;
  expect(createdHash).toMatch(/^#\/own-catalog\?type=artists&id=local-/);
  fireEvent.click(screen.getByRole("button", { name: "Редактировать" }));
  expect(screen.getByLabelText("Имя · Обязательно")).toHaveValue(
    "New Local Artist",
  );
  fireEvent.change(screen.getByLabelText("Имя · Обязательно"), {
    target: { value: "Edited Local Artist" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Сохранить" }));
  await screen.findByRole("heading", { name: "Edited Local Artist" });
  expect(window.location.hash).toBe(createdHash);
  expect(screen.getByRole("status")).toHaveTextContent(
    "Запись Local обновлена.",
  );

  fireEvent.click(screen.getByRole("button", { name: "Назад" }));
  await screen.findByRole("tab", { name: "Артисты: 1" });
  expect(window.location.hash).toBe("#/own-catalog?type=artists");
  expect(screen.queryByText(/Запись Local обновлена/)).toBeNull();
});

it("shows the active Local filter as a removable chip and resets paging", async () => {
  render(<LocalCatalogScreen state={state} onState={() => undefined} />);

  fireEvent.change(filter(), { target: { value: "Synthetic" } });
  await expectPage(1, 3);
  await waitFor(() =>
    expect(
      within(pager()).getByRole("button", { name: "Следующая страница" }),
    ).toBeEnabled(),
  );
  fireEvent.click(
    within(pager()).getByRole("button", { name: "Следующая страница" }),
  );
  await expectPage(2, 3);

  const tag = screen
    .getByText("Фильтр по всем записям: Synthetic")
    .closest<HTMLElement>('[role="row"]');
  if (!tag) throw new Error("Missing active Local filter tag");
  fireEvent.click(within(tag).getByRole("button"));

  expect(filter()).toHaveValue("");
  await expectPage(1, 3);
  expect(screen.queryByText("Фильтр по всем записям: Synthetic")).toBeNull();
});

it.each([
  [/^Релизы/, "Создать релиз", "Жанры релиза"],
  [/^Композиции/, "Создать композицию", "Жанры записи"],
  [/^Артисты/, "Создать артиста", "Жанры артиста"],
])("supplies the genre catalog model to the %s editor", async (tab, create, genres) => {
  render(
    <LocalCatalogScreen
      state={state}
      onState={() => undefined}
      genresLoaded
      genreOptions={[{ id: "test-genre", name: "Test Genre" }]}
    />,
  );
  fireEvent.click(screen.getByRole("tab", { name: tab }));
  fireEvent.click(screen.getByRole("button", { name: create }));
  fireEvent.click(screen.getByRole("button", { name: genres }));

  fireEvent.click(await screen.findByRole("option", { name: "Test Genre" }));
  fireEvent.click(screen.getByRole("button", { name: "Готово" }));
  expect(screen.getByText("Test Genre")).toBeInTheDocument();
});

it("opens canonical record hashes and follows browser Back and Forward", async () => {
  window.history.replaceState(
    null,
    "",
    "#/own-catalog?type=releases&id=synthetic-release-2",
  );
  render(<LocalCatalogScreen state={state} onState={() => undefined} />);

  expect(
    await screen.findByRole("heading", { name: "Synthetic Release 2" }),
  ).toBeInTheDocument();

  // A deep link has no pushed detail marker, so Back replaces it with the list.
  fireEvent.click(screen.getByRole("button", { name: "Назад" }));
  expect(await screen.findByRole("tab", { name: "Релизы: 7" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  expect(window.location.hash).toBe("#/own-catalog");

  // Opening a row pushes a detail entry; browser Back and Forward follow it.
  await expectPage(1, 3);
  fireEvent.click(row("Synthetic Release 1"));
  expect(
    await screen.findByRole("heading", { name: "Synthetic Release 1" }),
  ).toBeInTheDocument();
  expect(window.location.hash).toBe(
    "#/own-catalog?type=releases&id=synthetic-release-1",
  );

  window.history.back();
  expect(await screen.findByRole("tab", { name: "Релизы: 7" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  expect(window.location.hash).toBe("#/own-catalog");

  window.history.forward();
  expect(
    await screen.findByRole("heading", { name: "Synthetic Release 1" }),
  ).toBeInTheDocument();
  expect(window.location.hash).toBe(
    "#/own-catalog?type=releases&id=synthetic-release-1",
  );
});

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((accept) => {
    resolve = accept;
  });
  return { promise, resolve };
}

function CatalogWithAdapter({
  adapt,
}: {
  adapt: (base: OwnCatalogAdapter) => OwnCatalogAdapter;
}) {
  function useAdapter() {
    return adapt(useDemoOwnCatalogAdapter({ state, onState: () => undefined }));
  }
  return <OwnCatalogRoute locale="ru" useAdapter={useAdapter} />;
}

it("debounces typed list requests and applies trimmed filters before paging", async () => {
  const requests = vi.fn<OwnCatalogAdapter["list"]>();
  render(
    <CatalogWithAdapter
      adapt={(base) => ({
        ...base,
        list: (request, signal) => {
          requests(request, signal);
          return base.list(request, signal);
        },
      })}
    />,
  );
  await expectPage(1, 3);
  requests.mockClear();
  fireEvent.change(filter(), { target: { value: "Syn" } });
  fireEvent.change(filter(), { target: { value: "  Synthetic Release 7 " } });
  expect(requests).not.toHaveBeenCalled();
  expect(
    await screen.findByRole("button", { name: /^Synthetic Release 7\b/ }),
  ).toBeInTheDocument();
  expect(
    requests.mock.calls
      .filter(([request]) => request.query)
      .map(([request]) => request),
  ).toEqual([
    { type: "releases", query: "Synthetic Release 7", limit: 3, offset: 0 },
  ]);
});

it("ignores an obsolete detail response even when the adapter does not cancel it", async () => {
  const obsolete = deferred<OwnCatalogDetail>();
  let obsoleteSignal: AbortSignal | undefined;
  window.history.replaceState(
    null,
    "",
    "#/own-catalog?type=releases&id=synthetic-release-1",
  );
  render(
    <CatalogWithAdapter
      adapt={(base) => ({
        ...base,
        read: (request, signal) => {
          if (request.id !== "synthetic-release-1")
            return base.read(request, signal);
          obsoleteSignal = signal;
          return obsolete.promise;
        },
      })}
    />,
  );
  act(() =>
    pushHashState("#/own-catalog?type=releases&id=synthetic-release-2"),
  );
  const current = await screen.findByRole("heading", {
    name: "Synthetic Release 2",
  });
  expect(obsoleteSignal?.aborted).toBe(true);
  await act(async () => obsolete.resolve({ title: "Obsolete", facts: [] }));
  expect(current).toBeInTheDocument();
  expect(screen.queryByRole("heading", { name: "Obsolete" })).toBeNull();
});

it.each([
  false,
  true,
])("keeps an accepted edit over a delayed detail refresh (revision changes during save: %s)", async (revisionDuringSave) => {
  const obsolete = deferred<OwnCatalogDetail>();
  const accepted = deferred<OwnCatalogSaveResult>();
  const id = "artist-to-edit";
  const href = `#/own-catalog?type=artists&id=${id}`;
  window.history.replaceState(null, "", href);

  const save = vi.fn(() => accepted.promise);
  const refresh = vi.fn((_signal: AbortSignal) => obsolete.promise);
  function catalog(revision: number) {
    return (
      <CatalogWithAdapter
        adapt={(base) => ({
          ...base,
          revision,
          read: (_, signal) =>
            revision
              ? refresh(signal)
              : {
                  title: "Original Artist",
                  facts: [],
                  prepareEdit: () => ({
                    kind: "artists",
                    initialValues: {
                      name: "Original Artist",
                      sortName: "",
                      tags: "",
                      genres: [],
                    },
                    save,
                  }),
                },
        })}
      />
    );
  }

  const { rerender } = render(catalog(0));
  fireEvent.click(await screen.findByRole("button", { name: "Редактировать" }));
  fireEvent.change(screen.getByLabelText("Имя · Обязательно"), {
    target: { value: "Accepted Artist" },
  });
  if (!revisionDuringSave) rerender(catalog(1));
  fireEvent.click(screen.getByRole("button", { name: "Сохранить" }));
  expect(save).toHaveBeenCalledOnce();
  if (revisionDuringSave) rerender(catalog(1));
  expect(refresh).toHaveBeenCalledOnce();

  await act(async () =>
    accepted.resolve({ id, detail: { title: "Accepted Artist", facts: [] } }),
  );
  expect(
    screen.getByRole("heading", { name: "Accepted Artist" }),
  ).toBeVisible();
  await act(async () =>
    obsolete.resolve({ title: "Obsolete Artist", facts: [] }),
  );
  expect(
    screen.getByRole("heading", { name: "Accepted Artist" }),
  ).toBeVisible();
  expect(screen.queryByRole("heading", { name: "Obsolete Artist" })).toBeNull();
  expect(refresh.mock.calls[0][0].aborted).toBe(true);
  expect(window.location.hash).toBe(href);
});

it("ignores a late create after leaving and returning to the same tab", async () => {
  const accepted = deferred<OwnCatalogSaveResult>();
  const save = vi.fn(() => accepted.promise);
  render(
    <CatalogWithAdapter
      adapt={(base) => ({
        ...base,
        prepareCreate: ({ type }) =>
          type === "artists"
            ? { kind: "artists", save }
            : base.prepareCreate({ type }),
      })}
    />,
  );
  await expectPage(1, 3);
  fireEvent.click(screen.getByRole("tab", { name: "Артисты: 0" }));
  fireEvent.click(screen.getByRole("button", { name: "Создать артиста" }));
  fireEvent.change(screen.getByLabelText("Имя · Обязательно"), {
    target: { value: "Late Artist" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Сохранить" }));
  expect(save).toHaveBeenCalledOnce();

  act(() =>
    pushHashState("#/own-catalog?type=releases&id=synthetic-release-1"),
  );
  await screen.findByRole("heading", { name: "Synthetic Release 1" });
  act(() => pushHashState("#/own-catalog?type=artists"));
  await screen.findByText(/пока нет артистов/);
  await act(async () => accepted.resolve({ id: "late-artist" }));
  expect(window.location.hash).toBe("#/own-catalog?type=artists");
  expect(screen.queryByText(/Запись Local создана/)).toBeNull();
});
