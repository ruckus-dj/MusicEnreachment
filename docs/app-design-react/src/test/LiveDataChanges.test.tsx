import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import {
  DemoMeloTroveDataChanged,
  demoMeloTroveProvider,
} from "../demo/demoMeloTroveProvider";
import { createIncomingState } from "../demo/providers/incoming/incomingModel";
import { createPublicationWalkthroughReleases } from "../demo/providers/incoming/incomingPublicationFixtures";
import { originalArtists } from "../demo/providers/library/catalogData";
import {
  createDemoDataChangedStream,
  type DemoDataChangedEvent,
  type DemoDataChangedScope,
  demoDataChanged,
} from "../demo/providers/operations/dataChanged";
import { MeloTroveUI } from "../ui/app/MeloTroveUI";

afterEach(() => {
  window.history.replaceState(
    null,
    "",
    "#/library?view=artists&publication=all&availability=all",
  );
});

it("keeps catalog search, filter and selection across a library-list read", () => {
  window.history.replaceState(
    null,
    "",
    "#/library?view=tracks&q=Static&publication=published&availability=all",
  );
  let event: DemoDataChangedEvent | undefined;
  const source = createDemoDataChangedStream(() => event);
  render(
    <DemoMeloTroveDataChanged source={source}>
      <MeloTroveUI provider={demoMeloTroveProvider} />
    </DemoMeloTroveDataChanged>,
  );

  const search = screen.getByRole("searchbox", {
    name: "Поиск в медиатеке",
  });
  expect(search).toHaveValue("Static");
  expect(screen.getByRole("radio", { name: "Опубликовано" })).toBeChecked();
  const checkbox = screen.getAllByRole("checkbox", {
    name: "Выбрать трек Static",
  })[0];
  if (!checkbox) throw new Error("Missing Static selection");
  fireEvent.click(checkbox);
  expect(checkbox).toBeChecked();
  expect(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  ).toBeVisible();

  const releases = createPublicationWalkthroughReleases();
  const staticTrack = releases
    .find((release) => release.id === "signals")
    ?.tracks.find((track) => track.id === "signals-t5");
  if (!staticTrack) throw new Error("Missing Static fixture");
  staticTrack.title = "Static (live)";
  event = demoDataChanged.libraryList(originalArtists, releases);

  act(() => source.publish("library-list"));

  expect(
    screen.getByRole("searchbox", { name: "Поиск в медиатеке" }),
  ).toHaveValue("Static");
  expect(screen.getByRole("radio", { name: "Опубликовано" })).toBeChecked();
  expect(
    screen.getAllByRole("checkbox", {
      name: "Выбрать трек Static (live)",
    })[0],
  ).toBeChecked();
  expect(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  ).toBeVisible();
  expect(screen.getAllByText("Static (live)")[0]).toBeVisible();
  expect(window.location.hash).toBe(
    "#/library?view=tracks&q=Static&publication=published&availability=all",
  );
});

it("keeps a release metadata draft and selection across a scoped release read", async () => {
  window.history.replaceState(null, "", "#/library/releases/north");
  let event: DemoDataChangedEvent | undefined;
  const source = createDemoDataChangedStream(() => event);
  render(
    <DemoMeloTroveDataChanged source={source}>
      <MeloTroveUI provider={demoMeloTroveProvider} />
    </DemoMeloTroveDataChanged>,
  );

  fireEvent.click(screen.getByText("Сведения", { exact: true }));
  const editor = screen.getByRole("region", { name: "Метаданные релиза" });
  fireEvent.click(within(editor).getByRole("button", { name: "Изменить" }));
  fireEvent.change(
    within(editor).getByRole("combobox", {
      name: "Название — Состояние переопределения",
    }),
    { target: { value: "value" } },
  );
  const title = editor.querySelector<HTMLInputElement>(
    'input[data-metadata-keys~="album"]',
  );
  if (!title) throw new Error("Missing release title field");
  fireEvent.change(title, { target: { value: "Northern Lines draft" } });
  const checkbox = screen.getByRole("checkbox", { name: /First Light/ });
  fireEvent.click(checkbox);
  expect(checkbox).toBeChecked();

  const release = createPublicationWalkthroughReleases().find(
    (candidate) => candidate.id === "north",
  );
  if (!release) throw new Error("Missing Northern Lines fixture");
  release.title = "Northern Lines updated";
  event = demoDataChanged.libraryRelease("north", release);
  act(() => source.publish("library-release/north"));

  expect(
    await screen.findByDisplayValue("Northern Lines draft"),
  ).toBeInTheDocument();
  expect(screen.getByRole("checkbox", { name: /First Light/ })).toBeChecked();
  expect(
    screen.getByRole("heading", { name: "Northern Lines updated" }),
  ).toBeVisible();

  const unrelated = createPublicationWalkthroughReleases().find(
    (candidate) => candidate.id === "rooms",
  );
  if (!unrelated) throw new Error("Missing Collected Rooms fixture");
  unrelated.title = "Collected Rooms elsewhere";
  event = demoDataChanged.libraryRelease("rooms", unrelated);
  act(() => source.publish("library-release/rooms"));

  expect(
    screen.getByRole("heading", { name: "Northern Lines updated" }),
  ).toBeVisible();
  expect(
    await screen.findByDisplayValue("Northern Lines draft"),
  ).toBeInTheDocument();
});

it("reads an off-route scope when the affected screen mounts", async () => {
  window.history.replaceState(null, "", "#/library/releases/north");
  const releases = createPublicationWalkthroughReleases();
  const staticTrack = releases
    .find((release) => release.id === "signals")
    ?.tracks.find((track) => track.id === "signals-t5");
  if (!staticTrack) throw new Error("Missing Static fixture");
  staticTrack.title = "Static (live)";
  const read = vi.fn((scope: DemoDataChangedScope) =>
    scope === "library-list"
      ? demoDataChanged.libraryList(originalArtists, releases)
      : undefined,
  );
  const source = createDemoDataChangedStream(read);
  render(
    <DemoMeloTroveDataChanged source={source}>
      <MeloTroveUI provider={demoMeloTroveProvider} />
    </DemoMeloTroveDataChanged>,
  );

  act(() => source.publish("library-list"));
  expect(read).not.toHaveBeenCalled();

  act(() => {
    window.history.replaceState(
      null,
      "",
      "#/library?view=tracks&q=Static&publication=published&availability=all",
    );
    window.dispatchEvent(new HashChangeEvent("hashchange"));
  });

  expect(await screen.findAllByText("Static (live)")).not.toHaveLength(0);
  expect(read).toHaveBeenCalledWith("library-list");
  expect(
    screen.getByRole("searchbox", { name: "Поиск в медиатеке" }),
  ).toHaveValue("Static");
  expect(screen.getByRole("radio", { name: "Опубликовано" })).toBeChecked();
});

it("keeps artist search and filter across a scoped artist read", () => {
  window.history.replaceState(
    null,
    "",
    "#/library/artists/mira?view=albums&q=Northern&publication=all&availability=all",
  );
  let event: DemoDataChangedEvent | undefined;
  const source = createDemoDataChangedStream(() => event);
  render(
    <DemoMeloTroveDataChanged source={source}>
      <MeloTroveUI provider={demoMeloTroveProvider} />
    </DemoMeloTroveDataChanged>,
  );

  expect(
    screen.getByRole("searchbox", { name: "Поиск в медиатеке" }),
  ).toHaveValue("Northern");
  expect(screen.getByRole("radio", { name: "Все" })).toBeChecked();

  const mira = originalArtists.find((artist) => artist.id === "mira");
  if (!mira) throw new Error("Missing Mira fixture");
  event = demoDataChanged.libraryArtist(
    "mira",
    { ...mira, name: "Mira Vale updated" },
    [...createPublicationWalkthroughReleases()],
  );
  act(() => source.publish("library-artist/mira"));

  expect(
    screen.getByRole("heading", { name: "Mira Vale updated" }),
  ).toBeVisible();
  expect(
    screen.getByRole("searchbox", { name: "Поиск в медиатеке" }),
  ).toHaveValue("Northern");
  expect(screen.getByRole("radio", { name: "Все" })).toBeChecked();
  expect(window.location.hash).toBe(
    "#/library/artists/mira?view=albums&q=Northern&publication=all&availability=all",
  );

  const arden = originalArtists.find((artist) => artist.id === "arden");
  if (!arden) throw new Error("Missing Arden fixture");
  event = demoDataChanged.libraryArtist(
    "arden",
    { ...arden, name: "Arden elsewhere" },
    [...createPublicationWalkthroughReleases()],
  );
  act(() => source.publish("library-artist/arden"));

  expect(
    screen.getByRole("heading", { name: "Mira Vale updated" }),
  ).toBeVisible();
});

it("keeps an expanded incoming group across an incoming-list read", () => {
  window.history.replaceState(null, "", "#/incoming-groups?group=north");
  let event: DemoDataChangedEvent | undefined;
  const source = createDemoDataChangedStream(() => event);
  render(
    <DemoMeloTroveDataChanged source={source}>
      <MeloTroveUI provider={demoMeloTroveProvider} />
    </DemoMeloTroveDataChanged>,
  );

  expect(
    screen.getByRole("button", { name: "Файлы группы «Northern lines»" }),
  ).toHaveAttribute("aria-expanded", "true");
  expect(screen.getByText("First Light")).toBeVisible();

  const groups = createIncomingState().groups;
  const north = groups.find((group) => group.id === "north");
  if (!north) throw new Error("Missing Northern lines group");
  north.reason = "Обновлено из другого окна";
  event = demoDataChanged.incomingList(groups);

  act(() => source.publish("incoming-list"));

  expect(
    screen.getByRole("button", { name: "Файлы группы «Northern lines»" }),
  ).toHaveAttribute("aria-expanded", "true");
  expect(screen.getByText("First Light")).toBeVisible();
  expect(screen.getByText("Обновлено из другого окна")).toBeVisible();
  expect(window.location.hash).toBe("#/incoming-groups?group=north");
});

it("keeps matching search and preparation while the open group is re-read", () => {
  window.history.replaceState(
    null,
    "",
    "#/incoming-groups/north/matching?release=p-north&prepare=p-japan",
  );
  let event: DemoDataChangedEvent | undefined;
  const source = createDemoDataChangedStream(() => event);
  render(
    <DemoMeloTroveDataChanged source={source}>
      <MeloTroveUI provider={demoMeloTroveProvider} />
    </DemoMeloTroveDataChanged>,
  );

  const search = within(
    screen.getByRole("region", { name: "Поиск изданий" }),
  ).getByRole("textbox", { name: "Артист и название издания" });
  const mbid = screen.getByRole("textbox", {
    name: "MBID или официальная ссылка на издание",
  });
  fireEvent.change(search, { target: { value: "Draft query" } });
  fireEvent.change(mbid, { target: { value: "p-north-draft" } });

  const group = createIncomingState().groups.find(
    (candidate) => candidate.id === "north",
  );
  if (!group) throw new Error("Missing Northern lines group");
  group.title = "Northern lines updated";
  group.reason = "Обновлено из другого окна";
  event = demoDataChanged.incomingGroup("north", group);

  act(() => source.publish("incoming-group/north"));

  expect(
    screen.getByRole("heading", {
      name: "Сопоставление · Northern lines updated",
    }),
  ).toBeVisible();
  expect(search).toHaveValue("Draft query");
  expect(mbid).toHaveValue("p-north-draft");
  expect(window.location.hash).toBe(
    "#/incoming-groups/north/matching?release=p-north&prepare=p-japan",
  );
});

it("updates only the shell incoming count for an incoming-count signal", () => {
  window.history.replaceState(null, "", "#/incoming-groups");
  let event: DemoDataChangedEvent | undefined;
  const source = createDemoDataChangedStream(() => event);
  render(
    <DemoMeloTroveDataChanged source={source}>
      <MeloTroveUI provider={demoMeloTroveProvider} />
    </DemoMeloTroveDataChanged>,
  );

  const reviewLink = () => screen.getByRole("link", { name: /Входящие/ });
  expect(reviewLink().textContent).not.toContain("42");
  expect(screen.getByText("Группы: 3 · очередь источников")).toBeVisible();

  event = demoDataChanged.incomingCount(42);
  act(() => source.publish("incoming-count"));

  expect(reviewLink().textContent).toContain("42");
  expect(screen.getByText("Группы: 3 · очередь источников")).toBeVisible();
});

it("re-reads the active snapshot after a stream reconnect", () => {
  window.history.replaceState(
    null,
    "",
    "#/library?view=tracks&q=Static&publication=published&availability=all",
  );
  const releases = createPublicationWalkthroughReleases();
  const staticTrack = releases
    .find((release) => release.id === "signals")
    ?.tracks.find((track) => track.id === "signals-t5");
  if (!staticTrack) throw new Error("Missing Static fixture");
  staticTrack.title = "Static (live)";
  const source = createDemoDataChangedStream((scope) =>
    scope === "all"
      ? demoDataChanged.all({
          artists: originalArtists,
          releases,
          groups: createIncomingState().groups,
          count: 3,
        })
      : demoDataChanged.libraryList(originalArtists, releases),
  );
  render(
    <DemoMeloTroveDataChanged source={source}>
      <MeloTroveUI provider={demoMeloTroveProvider} />
    </DemoMeloTroveDataChanged>,
  );

  source.disconnect();
  act(() => source.publish("library-list"));
  expect(screen.queryByText("Static (live)")).not.toBeInTheDocument();

  act(() => source.reconnect());
  expect(screen.getAllByText("Static (live)")[0]).toBeVisible();
  expect(
    screen.getByRole("searchbox", { name: "Поиск в медиатеке" }),
  ).toHaveValue("Static");
  expect(screen.getByRole("radio", { name: "Опубликовано" })).toBeChecked();
});
