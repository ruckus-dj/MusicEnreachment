import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MatchingScreenHarness as MatchingRoute } from "../../../test/MatchingScreenHarness";
import {
  replaceHashState,
  useHashLocation,
} from "../../../ui/app/hashLocation";
import { IncomingWorkspaceView } from "../../../ui/features/incoming/IncomingWorkspaceView";
import {
  incomingGroupMatchingHref,
  parseIncomingGroupsRoute,
} from "../../../ui/features/incoming/incomingGroupsRoute";
import { ManualReleasePreparationOutlet } from "../../../ui/features/matching/ManualReleasePreparationOutlet";
import type { MatchingWorkspaceData } from "../../../ui/features/matching/matchingWorkspaceData";
import { useMatchingWorkspace } from "../../../ui/features/matching/useMatchingWorkspace";
import { sourceLocationHref } from "../../../ui/features/sources/sourcesRoute";
import { I18nProvider, useI18n } from "../demoPreferences";
import { useDemoIncomingWorkspaceData } from "../incoming/IncomingWorkspaceAnchor";
import {
  assignFile,
  createIncomingState,
  type IncomingReleases,
  incomingFixtures,
} from "../incoming/incomingModel";
import type { CatalogArtist } from "../library/catalogData";
import {
  createLocalProviderState,
  localProviderReleases,
} from "../local-catalog/localProviderModel";
import { useDemoMatchingData } from "./useDemoMatchingData";

const originalScrollIntoView = Object.getOwnPropertyDescriptor(
  HTMLElement.prototype,
  "scrollIntoView",
);
let previousLanguagePreference: string | null = null;

function MatchingHarness({
  artists,
  providers,
  releaseId,
  localReleaseId,
}: {
  artists?: CatalogArtist[];
  providers?: IncomingReleases;
  releaseId?: string;
  localReleaseId?: string;
} = {}) {
  const [state, setState] = useState(createIncomingState);
  return (
    <>
      <button
        type="button"
        onClick={() =>
          setState((current) => ({
            ...current,
            inventoryVersion: current.inventoryVersion + 1,
          }))
        }
      >
        Change inventory
      </button>
      <MatchingRoute
        state={state}
        onState={setState}
        artists={artists}
        providers={providers}
        releaseId={releaseId}
        localReleaseId={localReleaseId}
      />
    </>
  );
}

function LinkSaveHarness({
  initialReleases,
  providers,
  releaseId,
  onReleases,
}: {
  initialReleases: IncomingReleases;
  providers?: IncomingReleases;
  releaseId?: string;
  onReleases?: (releases: IncomingReleases) => void;
}) {
  const [state, setState] = useState(createIncomingState);
  const [releases, setReleases] = useState(initialReleases);
  return (
    <MatchingRoute
      state={state}
      onState={setState}
      releases={releases}
      providers={providers}
      releaseId={releaseId}
      onReleases={(next) => {
        setReleases(next);
        onReleases?.(next);
      }}
    />
  );
}

function publishedSnapshot(releases: IncomingReleases) {
  return JSON.stringify(
    releases.map((release) => ({
      id: release.id,
      tracks: release.tracks.map((track) => ({
        id: track.id,
        published: track.published,
      })),
    })),
  );
}

function LocaleSwitch() {
  const { setPreference } = useI18n();
  return (
    <button type="button" onClick={() => setPreference("en")}>
      Switch locale
    </button>
  );
}

function selectPosition(region: HTMLElement, title: string) {
  fireEvent.click(
    within(region).getByRole("button", {
      name: new RegExp(`^Открыть позицию .* · ${title}$`),
    }),
  );
}

function assignFirstLight(region: HTMLElement, title = "First Light") {
  selectPosition(region, title);
  fireEvent.click(
    within(region).getByRole("button", {
      name: /^Добавить 01 - First Light\.flac к позиции/,
    }),
  );
}

it("reviews standalone files, resolves album tags, and keeps search drafts through list and creation routes", async () => {
  const state = createIncomingState();
  const groupId = "paper-orbits";
  const matchingHref = incomingGroupMatchingHref(groupId);
  const navigate = (href: string) => act(() => replaceHashState(href));
  function Workspace() {
    const route = parseIncomingGroupsRoute(useHashLocation());
    const data = useDemoIncomingWorkspaceData({
      list: {
        state,
        providers: [
          ...incomingFixtures.providerReleases,
          ...localProviderReleases(createLocalProviderState()),
        ],
      },
      creationData: {
        locale: "en",
        useCreationData: () => ({
          kind: "loading",
          message: "Loading creation",
        }),
      },
    });
    return <IncomingWorkspaceView {...data} route={route} />;
  }
  navigate("#/incoming-groups");
  const { container } = render(<Workspace />);
  expect(container.querySelector("[data-matching-screen]")).toBeNull();

  navigate(matchingHref);
  expect(screen.getByText(/MusicBrainz не нашёл исполнителя/)).toBeVisible();
  expect(container.querySelector("[data-matching-positions]")).toBeNull();
  const details = () =>
    within(container.querySelector<HTMLElement>("[data-matching-inspector]")!);
  const inspector = details();
  expect(inspector.getByText("3:17")).toBeVisible();
  expect(inspector.getAllByText("Paper Orbits")).toHaveLength(2);
  expect(
    inspector.getByRole("link", { name: "Полный анализ" }),
  ).toHaveAttribute("href", sourceLocationHref("root-inbox", "loc-paper-f1"));
  expect(
    within(
      container.querySelector<HTMLElement>("[data-matching-sources]")!,
    ).getAllByRole("listitem"),
  ).toHaveLength(1);
  const search = screen.getByRole("textbox", {
    name: "Поиск по каталогам",
  });
  expect(search).toHaveValue("Paper Orbits Unlit Maps");
  expect(screen.queryByText("Совпадений нет.")).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Искать" }));
  expect(await screen.findByText("Совпадений нет.")).toBeVisible();

  navigate("#/incoming-groups");
  expect(search).toBeInTheDocument();
  expect(search).not.toBeVisible();

  navigate(
    incomingGroupMatchingHref(groupId, undefined, {
      creatingLocalRelease: true,
    }),
  );
  expect(screen.getByText("Loading creation")).toBeVisible();
  expect(search).not.toBeVisible();

  navigate(matchingHref);
  expect(search).toBeVisible();
  expect(search).toHaveValue("Paper Orbits Unlit Maps");

  navigate(incomingGroupMatchingHref("hours"));
  expect(container.querySelector("[data-matching-positions]")).toBeNull();
  expect(
    screen.getByRole("textbox", { name: "Поиск по каталогам" }),
  ).toHaveValue("Arden Trio Small Hours");
  fireEvent.click(screen.getByRole("button", { name: "Искать" }));
  const edition = await screen.findByRole("button", {
    name: /^Выбрать «Small Hours» \(MusicBrainz,/,
  });
  fireEvent.click(edition);
  await screen.findByRole("region", { name: "Позиции · Small Hours" });

  navigate(incomingGroupMatchingHref("north"));
  expect(
    screen.getByRole("button", { name: "Выбрать 01 - First Light.flac" }),
  ).toHaveAttribute("aria-pressed", "true");
  const row = screen.getByRole("button", {
    name: "Выбрать 03 - Northbound (live?).flac",
  });
  expect(within(row).getByText("Northbound (live?)")).toBeVisible();
  expect(within(row).getByText("Northern lines · 2020")).toBeVisible();
  fireEvent.click(row);
  expect(
    details().getAllByText(/Northbound \(live\?\)/).length,
  ).toBeGreaterThan(0);
  const north = screen.getByRole("region", {
    name: "Позиции · Northern Lines",
  });
  selectPosition(north, "Northbound");
  expect(details().getByRole("table")).toHaveTextContent("Northbound (live?)");
  expect(details().getByText("3:46")).toBeVisible();
  expect(screen.getByText("Назначено 7/9")).toBeVisible();
  expect(screen.getByText(/43% ниже порога/)).toBeVisible();
  fireEvent.click(
    within(north).getByRole("button", { name: /^Добавить 03 - Northbound/ }),
  );
  expect(screen.getByText("Назначено 8/9")).toBeVisible();
  expect(
    screen.getByRole("link", { name: "Предыдущая группа" }),
  ).toHaveAttribute("href", incomingGroupMatchingHref("hours"));

  navigate(incomingGroupMatchingHref("mix"));
  expect(screen.getByText(/^[1-4] \/ 4$/)).toBeVisible();
  expect(screen.getByText("Назначено 5/36")).toBeVisible();
  expect(screen.getByText("Пустых треков 31")).toBeVisible();
}, 10_000);

it("switches between Local and MusicBrainz search results without losing the draft", async () => {
  render(
    <MatchingHarness
      providers={[
        ...incomingFixtures.providerReleases,
        ...localProviderReleases(createLocalProviderState()),
      ]}
    />,
  );
  const openSearch = () => {
    fireEvent.click(screen.getByRole("button", { name: "Сменить издание" }));
    return within(screen.getByRole("region", { name: "Поиск изданий" }));
  };
  const positions = () =>
    screen.getByRole("region", { name: "Позиции · Northern Lines" });
  const search = openSearch();
  expect(search.queryByRole("list")).not.toBeInTheDocument();
  fireEvent.change(
    search.getByRole("textbox", { name: "Поиск по каталогам" }),
    { target: { value: "Northern Lines" } },
  );
  fireEvent.click(search.getByRole("button", { name: "Искать" }));
  const local = await search.findByRole("button", {
    name: /^Выбрать «Northern Lines» \(Local,/,
  });
  const remote = () =>
    search.getAllByRole("button", {
      name: /^Выбрать «Northern Lines» \(MusicBrainz,/,
    })[0];
  expect(
    search.getAllByRole("link", { name: "Открыть издание в MusicBrainz" })[0],
  ).toHaveAttribute(
    "href",
    expect.stringMatching(/^https:\/\/musicbrainz\.org\/release\//),
  );
  expect(local).toHaveAccessibleName(/Исполнитель: Mira Vale.*Треков: 1\b/);
  expect(remote()).toHaveAccessibleName(/Исполнитель: Mira Vale.*Треков: 11\b/);
  expect(search.getByRole("button", { pressed: true })).toHaveAccessibleName(
    /MusicBrainz/,
  );
  fireEvent.click(local);
  expect(screen.getByText("Назначено 0/9")).toBeVisible();
  assignFirstLight(positions(), "Green Room");
  expect(screen.getByText("Назначено 1/9")).toBeVisible();
  openSearch();
  fireEvent.click(remote());
  openSearch();
  expect(search.getByRole("button", { pressed: true })).toHaveAccessibleName(
    /MusicBrainz/,
  );
  fireEvent.click(
    search.getByRole("button", { name: /^Выбрать «Northern Lines» \(Local,/ }),
  );
  openSearch();
  expect(search.getByRole("button", { pressed: true })).toHaveAccessibleName(
    /Local/,
  );
  fireEvent.click(screen.getByRole("button", { name: "К трекам" }));
  expect(screen.getByText("Назначено 1/9")).toBeVisible();
});

it("uses the prepared identity even when another route has the same ID", async () => {
  const onSelect = vi.fn();
  // An adapter may open a saved edition after preparation, irrespective of catalog.
  const selection = { provider: "Orbit", id: "p-japan" };
  let finish!: (value: typeof selection) => void;
  const delayed = new Promise<typeof selection>((resolve) => {
    finish = resolve;
  });
  const prepare = vi
    .fn<MatchingWorkspaceData["prepare"]>()
    .mockResolvedValueOnce(undefined)
    .mockReturnValueOnce(delayed)
    .mockResolvedValue(selection);
  function Preparation({ hidden = false }) {
    const data = useDemoMatchingData({});
    const target = data.targets.find((item) => item.id === selection.id);
    if (!target) throw new Error("Missing matching fixture");
    const model = useMatchingWorkspace({
      data: {
        ...data,
        targets: [...data.targets, { ...target, ...selection, mode: "local" }],
        prepare,
      },
      prepareReleaseId: selection.id,
      hidden,
      onSelect,
    });
    if (model.kind !== "workspace") throw new Error("Missing workspace");
    return (
      <ManualReleasePreparationOutlet
        locale={model.locale}
        source={model.preparation}
      />
    );
  }
  const view = render(<Preparation />);
  const submit = screen.getByRole("button", { name: "Подготовить издание" });
  fireEvent.click(submit);
  expect(await screen.findByRole("alert")).toBeVisible();
  expect(onSelect).not.toHaveBeenCalled();
  fireEvent.click(submit);
  view.rerender(<Preparation hidden />);
  await act(async () => {
    finish(selection);
    await delayed;
  });
  expect(onSelect).not.toHaveBeenCalled();
  view.rerender(<Preparation />);
  await act(async () => {
    fireEvent.click(submit);
  });
  expect(prepare).toHaveBeenCalledTimes(3);
  expect(onSelect).toHaveBeenCalledExactlyOnceWith({
    ...selection,
    mode: "local",
  });
});

it("routes a provider edition and writes assignments into that edition's draft", () => {
  render(<MatchingHarness releaseId="p-japan" />);
  const positions = screen.getByRole("region", {
    name: "Позиции · Northern Lines",
  });
  expect(screen.getByText("Пустых треков 11")).toBeVisible();
  assignFirstLight(positions);
  expect(screen.getByText("Назначено 1/9")).toBeVisible();
  expect(screen.getByText("Пустых треков 10")).toBeVisible();
});

it("keeps edits local and never saves links that were not in the preview", () => {
  const state = createIncomingState();
  const onState = vi.fn();
  const onReleases = vi.fn();
  const workspace = (data: typeof state) => (
    <MatchingRoute
      state={data}
      onState={onState}
      releases={incomingFixtures.releases}
      onReleases={onReleases}
      releaseId="p-japan"
    />
  );
  const { rerender } = render(workspace(state));
  assignFirstLight(
    screen.getByRole("region", { name: "Позиции · Northern Lines" }),
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );
  expect(onState).not.toHaveBeenCalled();
  expect(onReleases).not.toHaveBeenCalled();
  expect(
    state.groups.find(({ id }) => id === "north")?.drafts,
  ).not.toHaveProperty("p-japan");

  // An incoming read can add a base association with the same inventory
  // revision. It was never shown to the operator and must not be committed.
  const latest = structuredClone(state);
  const group = latest.groups.find(({ id }) => id === "north");
  const target = incomingFixtures.providerReleases.find(
    ({ id }) => id === "p-japan",
  );
  if (!group || !target) throw new Error("Missing matching fixtures");
  expect(
    assignFile(
      group,
      target.tracks[1].id,
      group.fileIds[1],
      incomingFixtures.files,
      incomingFixtures.releases,
      incomingFixtures.providerReleases,
      target,
    ),
  ).toBe(true);
  rerender(workspace(latest));

  fireEvent.click(screen.getByRole("button", { name: "Сохранить связи" }));
  expect(onState).toHaveBeenCalledOnce();
  expect(onReleases).toHaveBeenCalledOnce();
  expect(onState.mock.calls[0][0].receipts[0].positions).toHaveLength(1);
});

it("prefers an exact Local route and keeps its draft across a provider switch", () => {
  const localReleases = localProviderReleases(createLocalProviderState());
  const local = localReleases[0];
  if (!local) throw new Error("Missing Local matching fixture");
  const providers = [...incomingFixtures.providerReleases, ...localReleases];
  const { rerender } = render(
    <MatchingHarness
      providers={providers}
      releaseId="p-japan"
      localReleaseId={local.id}
    />,
  );
  const localPositions = screen.getByRole("region", {
    name: "Позиции · Northern Lines",
  });
  assignFirstLight(localPositions, "Green Room");
  expect(screen.getByText("Назначено 1/9")).toBeVisible();
  rerender(
    <MatchingHarness
      providers={providers}
      releaseId="p-japan"
      localReleaseId={undefined}
    />,
  );
  expect(screen.getByText("Назначено 0/9")).toBeVisible();
  expect(screen.getByText("Пустых треков 11")).toBeVisible();
  rerender(
    <MatchingHarness
      providers={providers}
      releaseId="p-japan"
      localReleaseId={local.id}
    />,
  );
  expect(screen.getByText("Назначено 1/9")).toBeVisible();
});

it("keeps search recoverable for an unknown Local route", () => {
  const localReleases = localProviderReleases(createLocalProviderState());
  render(
    <MatchingHarness
      providers={[...incomingFixtures.providerReleases, ...localReleases]}
      localReleaseId="missing-local-release"
    />,
  );
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Цель сопоставления не найдена",
  );
  expect(
    screen.getByRole("region", { name: "Поиск изданий" }),
  ).toBeInTheDocument();
});

afterEach(() => {
  window.history.replaceState(null, "", "/");
  if (previousLanguagePreference === null)
    window.localStorage.removeItem("music-design-v2-language");
  else
    window.localStorage.setItem(
      "music-design-v2-language",
      previousLanguagePreference,
    );
  if (originalScrollIntoView)
    Object.defineProperty(
      HTMLElement.prototype,
      "scrollIntoView",
      originalScrollIntoView,
    );
  else delete (HTMLElement.prototype as Partial<HTMLElement>).scrollIntoView;
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

beforeEach(() => {
  previousLanguagePreference = window.localStorage.getItem(
    "music-design-v2-language",
  );
  window.localStorage.setItem("music-design-v2-language", "ru");
});

it("opens the link preview without replacing the selected pair inspector and focuses its heading on each open", () => {
  const { container } = render(<MatchingHarness />);
  const inspector = () => container.querySelector("[data-matching-inspector]");
  const before = inspector();
  const openPreview = () =>
    fireEvent.click(
      screen.getByRole("button", { name: "Предпросмотр назначений" }),
    );
  expect(screen.getByText("Назначено 7/9")).toBeVisible();
  openPreview();
  expect(container.querySelector(".matching-commit")).not.toBeInTheDocument();
  expect(inspector()).toBe(before);
  expect(before).not.toBeVisible();

  const heading = screen.getByRole("heading", {
    name: "Предпросмотр назначений",
  });
  expect(heading).toHaveFocus();
  expect(
    screen.queryByRole("region", { name: "Сравнить метаданные" }),
  ).not.toBeInTheDocument();
  expect(
    screen.queryByRole("checkbox", { name: /Включить/ }),
  ).not.toBeInTheDocument();
  expect(
    within(
      screen.getByRole("region", { name: "Предпросмотр назначений" }),
    ).getByText(/Назначено файлов: 7/),
  ).toBeInTheDocument();
  expect(
    screen.getByText(/Во входящих останутся файлы: 2/),
  ).toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: "Вернуться к объекту" }));
  expect(container.querySelector(".matching-commit")).toBeInTheDocument();
  expect(before).toBeVisible();
  openPreview();
  expect(
    screen.getByRole("heading", { name: "Предпросмотр назначений" }),
  ).toHaveFocus();
});

it("places files before positions, with a details pane and separate commit footer below", () => {
  const { container } = render(<MatchingHarness />);
  const layout = container.querySelector<HTMLElement>(
    "[data-matching-workspace]",
  );
  const inspector = container.querySelector<HTMLElement>(
    "[data-matching-inspector]",
  );
  const target = container.querySelector<HTMLElement>(
    "[data-matching-positions]",
  );
  const sources = container.querySelector<HTMLElement>(
    "[data-matching-sources]",
  );
  const grid = sources?.parentElement;
  expect(layout).toContainElement(grid ?? null);
  expect(grid).toHaveClass("grid");
  expect(sources?.nextElementSibling).toBe(target);
  expect(inspector).toHaveAccessibleName("Сведения о файле");
  expect(inspector?.parentElement).toBe(grid?.parentElement);
  expect(grid?.compareDocumentPosition(inspector!)).toBe(
    Node.DOCUMENT_POSITION_FOLLOWING,
  );
  const footer = layout!.querySelector<HTMLElement>(".matching-commit")!;
  expect(grid).not.toContainElement(footer);
  expect(within(footer).getByText("Назначено 7/9")).toBeVisible();
  expect(within(footer).getByText("Свободно 2")).toBeVisible();
  expect(within(footer).getByText("Пустых треков 3")).toBeVisible();
  expect(screen.queryByRole("region", { name: "Поиск изданий" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Сменить издание" }));
  expect(screen.getByRole("region", { name: "Поиск изданий" })).toBeVisible();
});

it("does not move focus back to the preview after a locale change", () => {
  render(
    <I18nProvider>
      <LocaleSwitch />
      <MatchingHarness />
    </I18nProvider>,
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );
  const heading = screen.getByRole("heading", {
    name: "Предпросмотр назначений",
  });
  const switchLocale = screen.getByRole("button", { name: "Switch locale" });
  switchLocale.focus();
  fireEvent.click(switchLocale);

  expect(switchLocale).toHaveFocus();
  expect(heading).not.toHaveFocus();
});

it("blocks saving a stale link preview without a confirmation dialog", () => {
  render(<MatchingHarness />);
  const openPreview = () =>
    fireEvent.click(
      screen.getByRole("button", { name: "Предпросмотр назначений" }),
    );
  openPreview();

  expect(screen.getByRole("button", { name: "Сохранить связи" })).toBeEnabled();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: "Change inventory" }));
  expect(screen.getByRole("alert")).toHaveTextContent("Предпросмотр устарел");
  expect(
    screen.getByRole("button", { name: "Сохранить связи" }),
  ).toBeDisabled();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

  fireEvent.click(screen.getByRole("button", { name: "Вернуться к объекту" }));
  openPreview();
  fireEvent.click(screen.getByRole("button", { name: "Сохранить связи" }));
  expect(
    screen.getByRole("heading", { name: "Связи сопоставления сохранены" }),
  ).toHaveFocus();
  expect(
    screen.queryByRole("heading", { name: "Предпросмотр назначений" }),
  ).not.toBeInTheDocument();
});

it("saves only matching links and leaves published objects byte-identical", () => {
  const initialReleases = structuredClone(incomingFixtures.releases);
  const publishedBefore = publishedSnapshot(initialReleases);
  const projectNorth = incomingFixtures.releases.find(
    (release) => release.id === "north",
  );
  if (!projectNorth) throw new Error("Missing project north fixture");
  const providers = [...incomingFixtures.providerReleases, projectNorth];
  let savedReleases: IncomingReleases | undefined;

  const { rerender } = render(
    <LinkSaveHarness
      initialReleases={initialReleases}
      providers={providers}
      onReleases={(next) => {
        savedReleases = next;
      }}
    />,
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр назначений" }),
  );
  expect(
    screen.queryByRole("region", { name: "Сравнить метаданные" }),
  ).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Сохранить связи" }));

  expect(
    screen.getByRole("heading", { name: "Связи сопоставления сохранены" }),
  ).toHaveFocus();
  const remaining = screen.getByRole("region", {
    name: "Остались во входящих",
  });
  expect(
    within(remaining).getByText("session fragment.flac"),
  ).toBeInTheDocument();
  expect(
    within(remaining).getByText("03 - Northbound (live?).flac"),
  ).toBeInTheDocument();
  expect(publishedSnapshot(savedReleases ?? [])).toBe(publishedBefore);

  fireEvent.click(screen.getByRole("button", { name: "Проверить публикацию" }));
  expect(
    screen.getByRole("heading", { name: "Публикация по сохранённым связям" }),
  ).toHaveFocus();
  expect(
    screen.queryByRole("radio", { name: "Принудительная" }),
  ).not.toBeInTheDocument();
  expect(publishedSnapshot(savedReleases ?? [])).toBe(publishedBefore);
  fireEvent.click(screen.getByRole("button", { name: "К сохранённым связям" }));
  expect(
    screen.getByRole("button", { name: "Проверить публикацию" }),
  ).toHaveFocus();

  fireEvent.click(screen.getByRole("button", { name: "Проверить публикацию" }));
  expect(
    screen.getByRole("heading", { name: "Публикация по сохранённым связям" }),
  ).toHaveFocus();
  rerender(
    <LinkSaveHarness
      initialReleases={initialReleases}
      providers={providers}
      releaseId="north"
      onReleases={(next) => {
        savedReleases = next;
      }}
    />,
  );
  expect(
    screen.queryByRole("heading", {
      name: "Публикация по сохранённым связям",
    }),
  ).not.toBeInTheDocument();
  expect(
    screen.getByRole("heading", { name: "Связи сопоставления сохранены" }),
  ).toBeInTheDocument();

  fireEvent.click(
    screen.getByRole("button", { name: "Продолжить сопоставление" }),
  );
  expect(
    screen.getByRole("button", { name: "Выбрать session fragment.flac" }),
  ).toBeInTheDocument();
  expect(
    screen.getByRole("button", {
      name: "Выбрать 03 - Northbound (live?).flac",
    }),
  ).toBeInTheDocument();
});
