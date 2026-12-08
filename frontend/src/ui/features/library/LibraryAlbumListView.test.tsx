import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import {
  LibraryAlbumListView,
  type LibraryAlbumRow,
} from "./LibraryAlbumListView";

const coverURL =
  "/api/library/releases/release-1/cover/thumbnails/generation-1";

function album(overrides: Partial<LibraryAlbumRow> = {}): LibraryAlbumRow {
  return {
    id: "local:release-1",
    title: "Covered Album",
    href: "#/library/releases/release-1",
    artist: "Album Artist",
    provider: "local",
    ...overrides,
  };
}

function renderAlbums(albums: readonly LibraryAlbumRow[]) {
  return render(
    <LibraryAlbumListView
      locale="en"
      albums={albums}
      expandedId={null}
      onToggleExpanded={() => {}}
    />,
  );
}

it("renders lazy decorative cover thumbnails in both album layouts", () => {
  const { container } = renderAlbums([album({ coverSrc: coverURL })]);
  const images = Array.from(container.querySelectorAll("img"));
  const foreground = images.filter(
    (image) => !image.hasAttribute("data-artwork-backdrop"),
  );
  const backdrop = images.filter((image) =>
    image.hasAttribute("data-artwork-backdrop"),
  );

  expect(images).toHaveLength(3);
  expect(foreground).toHaveLength(2);
  expect(backdrop).toHaveLength(1);
  expect(backdrop[0]).toHaveAttribute("aria-hidden", "true");
  for (const image of images) {
    expect(image).toHaveAttribute("src", coverURL);
    expect(image).toHaveAttribute("alt", "");
    expect(image).toHaveAttribute("loading", "lazy");
    expect(image).toHaveAttribute("referrerpolicy", "no-referrer");
  }

  const artworkSizes = Array.from(
    container.querySelectorAll("[data-artwork-size]"),
  ).map((element) => element.getAttribute("data-artwork-size"));
  expect(artworkSizes).toEqual(["hero", "row"]);
});

it("falls back to the title initial after a cover load error", () => {
  const { container, getAllByText } = renderAlbums([
    album({ coverSrc: coverURL }),
  ]);
  const foreground = Array.from(
    container.querySelectorAll("img:not([data-artwork-backdrop])"),
  );
  expect(foreground).toHaveLength(2);
  expect(container.querySelectorAll("img[data-artwork-backdrop]")).toHaveLength(
    1,
  );

  for (const image of foreground) fireEvent.error(image);

  expect(container.querySelectorAll("img")).toHaveLength(0);
  expect(container.querySelectorAll("[data-artwork-backdrop]")).toHaveLength(0);
  expect(getAllByText("C", { exact: true })).toHaveLength(2);
});

it("keeps the title initial when the host has no selected cover", () => {
  const { container, getAllByText } = renderAlbums([album()]);

  expect(container.querySelector("img")).toBeNull();
  expect(container.querySelector("[data-artwork-backdrop]")).toBeNull();
  expect(getAllByText("C", { exact: true })).toHaveLength(2);
});

it("shares the expanded album's edition choice between desktop and mobile layouts", () => {
  const missing = album({ id: "absent", missing: true });
  render(
    <LibraryAlbumListView
      locale="en"
      albums={[missing]}
      expandedId={missing.id}
      onToggleExpanded={() => {}}
      detail={{
        kind: "missing-edition",
        chooser: {
          key: missing.id,
          useEditionPage: () => ({
            status: "ready",
            total: 2,
            editions: [
              { key: "cd", label: "CD", trackCount: null },
              { key: "vinyl", label: "Vinyl", trackCount: null },
            ],
          }),
          useEditionTracks: ({ editionKey }) => ({
            status: "ready",
            tracks: editionKey
              ? {
                  trackCount: 1,
                  tracks: [{ key: "song", title: `Song on ${editionKey}` }],
                }
              : null,
          }),
        },
      }}
    />,
  );
  const pickers = screen.getAllByRole("combobox");
  expect(pickers).toHaveLength(2);
  expect(screen.queryByText("Song on vinyl")).not.toBeInTheDocument();
  fireEvent.change(pickers[0], { target: { value: "vinyl" } });
  expect(pickers[1]).toHaveValue("vinyl");
  expect(screen.getAllByText("Song on vinyl")).toHaveLength(2);
});
