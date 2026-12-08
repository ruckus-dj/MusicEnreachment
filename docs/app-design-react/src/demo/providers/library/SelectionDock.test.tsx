import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { LibrarySelectionScreenFrame } from "../../../ui/features/library/LibrarySelectionScreenFrame";
import {
  type LibrarySelectionData,
  LibrarySelectionWorkspace,
  useLibrarySelectionScreen,
} from "../../../ui/features/library/LibrarySelectionWorkspace";
import type { OriginalRelease, OriginalTrack } from "./catalogData";
import {
  demoCatalogSelection,
  demoLibrarySelectionData,
} from "./SelectionDock";

const track = (id: string, title: string): OriginalTrack => ({
  id,
  title,
  position: 1,
  duration: null,
  artistId: null,
  sourceId: null,
  published: null,
});

const release: OriginalRelease = {
  id: "release-1",
  title: "Release",
  artistId: null,
  year: "2026",
  country: "",
  catalog: "",
  label: "",
  providerId: null,
  tracks: [
    track("visible", "Visible"),
    track("hidden-1", "Hidden one"),
    track("hidden-2", "Hidden two"),
  ],
};

function Page({
  visible,
  releases,
  page,
}: {
  visible: string[];
  releases: OriginalRelease[];
  page: string;
}) {
  const selection = useLibrarySelectionScreen(
    demoCatalogSelection(new Set(visible), releases),
    "ru",
    page,
    true,
  );
  if (!selection) throw new Error("Missing selection workspace");
  return (
    <LibrarySelectionScreenFrame {...selection.frame}>
      <button
        type="button"
        onClick={() => selection.control({ kind: "page" }).onChange(true)}
      >
        Select page
      </button>
    </LibrarySelectionScreenFrame>
  );
}

const ready: LibrarySelectionData["preview"] = () => ({
  status: "ready",
  rows: [],
});
const dock = ({
  visible = release.tracks.map(({ id }) => id),
  releases = [release],
  preview = ready,
  queue = vi.fn(),
  showDeletion = true,
  page = "catalog",
} = {}) => (
  <LibrarySelectionWorkspace
    data={demoLibrarySelectionData({
      releases,
      locale: "ru",
      preview,
      queueDeletion: showDeletion ? queue : undefined,
    })}
  >
    <Page visible={visible} releases={releases} page={page} key={page} />
  </LibrarySelectionWorkspace>
);

function selectPage() {
  fireEvent.click(screen.getByRole("button", { name: "Select page" }));
}

it("opens publication deletion from the overflow menu with its consequences", async () => {
  render(dock());
  selectPage();

  expect(
    screen.queryByRole("button", { name: "Удалить публикации" }),
  ).toBeNull();
  const trigger = screen.getByRole("button", {
    name: "Другие действия с выбранными позициями",
  });
  fireEvent.click(trigger);
  fireEvent.click(
    await screen.findByRole("menuitem", { name: "Удалить публикации" }),
  );

  const dialog = await screen.findByRole("dialog");
  expect(
    within(dialog).getByText(/Будут затронуты только перечисленные/),
  ).toBeVisible();
  expect(
    within(dialog).getByText(/Прототип только ставит демонстрационный запрос/),
  ).toBeVisible();
  expect(
    within(dialog).getByRole("button", { name: "Подтвердить удаление" }),
  ).toBeDisabled();
  fireEvent.click(within(dialog).getByRole("button", { name: "Отмена" }));
  await waitFor(() => expect(trigger).toHaveFocus());
});

it("does not offer deletion without the host capability", () => {
  render(dock({ showDeletion: false }));
  selectPage();

  expect(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  ).toBeVisible();
  expect(
    screen.queryByRole("button", {
      name: "Другие действия с выбранными позициями",
    }),
  ).toBeNull();
});

it("retains cross-route and hidden selections while preview and review stay UI-owned", async () => {
  const preview = vi.fn<LibrarySelectionData["preview"]>(ready);
  const { rerender } = render(dock({ preview }));
  selectPage();
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  await screen.findByRole("dialog");
  expect(preview.mock.calls[0]?.[0]).toEqual(
    expect.arrayContaining([
      expect.objectContaining({
        release_id: release.id,
        position_id: "hidden-1",
      }),
    ]),
  );
  rerender(dock({ preview, visible: ["visible"], page: "artist" }));
  expect(screen.queryByRole("dialog")).toBeNull();

  expect(screen.getByRole("status")).toHaveTextContent(
    "Выбрано позиций: 3 · Вне этой страницы: 2",
  );
  fireEvent.click(screen.getByRole("button", { name: "Проверить выбор" }));
  const dialog = screen.getByRole("dialog");
  expect(within(dialog).getByText("Hidden one")).toBeVisible();
  fireEvent.click(
    within(dialog).getByRole("button", {
      name: "Снять выбор: Hidden one · Release",
    }),
  );
  expect(
    within(screen.getByRole("dialog")).queryByText("Hidden one"),
  ).toBeNull();
  fireEvent.click(
    within(screen.getByRole("dialog")).getByRole("button", { name: "Закрыть" }),
  );
  expect(screen.getByRole("status")).toHaveTextContent(
    "Выбрано позиций: 2 · Вне этой страницы: 1",
  );
  rerender(
    dock({
      preview,
      visible: ["visible"],
      page: "artist",
      releases: [{ ...release, tracks: [release.tracks[0]] }],
    }),
  );
  expect(screen.getByRole("status")).toHaveTextContent("Выбрано позиций: 1");
});

it("revalidates frozen deletion paths and queues only unchanged outputs", async () => {
  const publication = (
    path: string,
  ): NonNullable<OriginalTrack["published"]> => ({
    path,
    tags: {},
    codec: "FLAC",
    container: "FLAC",
    readAt: "",
    sourceId: null,
    coverHash: null,
    lyrics: null,
  });
  const publishedRelease = {
    ...release,
    tracks: release.tracks.map((track) => ({
      ...track,
      published: publication(`${track.id}.flac`),
    })),
  };
  const queue = vi.fn();
  const { rerender } = render(dock({ releases: [publishedRelease], queue }));
  selectPage();
  fireEvent.click(
    screen.getByRole("button", {
      name: "Другие действия с выбранными позициями",
    }),
  );
  fireEvent.click(
    await screen.findByRole("menuitem", { name: "Удалить публикации" }),
  );
  const dialog = await screen.findByRole("dialog");
  rerender(
    dock({
      queue,
      releases: [
        {
          ...publishedRelease,
          tracks: publishedRelease.tracks.map((track) =>
            track.id === "visible"
              ? { ...track, published: publication("moved.flac") }
              : track,
          ),
        },
      ],
    }),
  );
  fireEvent.click(
    within(dialog).getByRole("button", { name: "Подтвердить удаление" }),
  );
  expect(queue).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      libraryTrackIds: ["hidden-1", "hidden-2"],
    }),
  );
  expect(window.location.hash).toBe("#/operations");
});

it("retries the frozen preview once and aborts it on navigation", async () => {
  const preview = vi
    .fn<LibrarySelectionData["preview"]>()
    .mockRejectedValueOnce(new Error("temporary failure"))
    .mockImplementationOnce(
      (_positions, signal) =>
        new Promise((_, reject) => {
          signal.addEventListener("abort", () => reject(new Error("aborted")), {
            once: true,
          });
        }),
    );
  const { rerender } = render(dock({ preview }));
  selectPage();
  fireEvent.click(
    screen.getByRole("button", { name: "Предпросмотр публикации" }),
  );
  const retry = await screen.findByRole("button", { name: "Повторить" });
  const releases = [{ ...release, tracks: [release.tracks[0]] }];
  rerender(dock({ preview, releases }));
  act(() => {
    fireEvent.click(retry);
    fireEvent.click(retry);
  });
  expect(preview).toHaveBeenCalledTimes(2);
  expect(preview.mock.calls[1][0]).toEqual(preview.mock.calls[0][0]);
  expect(preview.mock.calls[1][0]).toHaveLength(3);

  rerender(dock({ preview, releases, page: "artist" }));
  expect(preview.mock.calls[1][1].aborted).toBe(true);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.getByRole("status")).toHaveTextContent("Выбрано позиций: 1");
});
