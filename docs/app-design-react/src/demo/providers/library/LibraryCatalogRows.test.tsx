import { render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { LibraryCatalogResultView } from "../../../ui/features/library/LibraryCatalogResults";
import {
  LibrarySelectionControlContext,
  LibrarySelectionWorkspace,
  useLibrarySelectionScreen,
} from "../../../ui/features/library/LibrarySelectionWorkspace";
import {
  originalArtists,
  originalFiles,
  originalReleases,
} from "./catalogData";
import {
  libraryCatalogAlbumResults,
  libraryCatalogTrackResults,
} from "./LibraryCatalogRows";
import {
  demoCatalogSelection,
  demoLibrarySelectionData,
} from "./SelectionDock";

const release = originalReleases[0];
function Results({
  view,
  files,
  releases,
  expanded,
}: {
  view: "albums" | "tracks";
  files: typeof originalFiles;
  releases: typeof originalReleases;
  expanded: string | null;
}) {
  const selection = useLibrarySelectionScreen(
    demoCatalogSelection(
      new Set(
        releases.flatMap((release) => release.tracks.map(({ id }) => id)),
      ),
      releases,
    ),
    "ru",
    view,
    true,
  );
  const data = {
    locale: "ru" as const,
    artists: originalArtists,
    releases,
    hasAudio: () => true,
    files,
  };
  return (
    <LibrarySelectionControlContext.Provider value={selection?.control}>
      <LibraryCatalogResultView
        locale="ru"
        results={
          view === "albums"
            ? {
                kind: "albums",
                model: libraryCatalogAlbumResults({ ...data, expanded }),
              }
            : { kind: "tracks", ...libraryCatalogTrackResults(data) }
        }
        albumExpansion={{
          expandedId: expanded,
          onToggleExpanded: () => undefined,
        }}
      />
    </LibrarySelectionControlContext.Provider>
  );
}

const rows = (
  view: "albums" | "tracks",
  files = originalFiles,
  releases = originalReleases,
  expanded: string | null = release.id,
) => (
  <LibrarySelectionWorkspace
    data={demoLibrarySelectionData({
      locale: "ru",
      releases,
      preview: () => ({ status: "ready", rows: [] }),
    })}
  >
    <Results
      view={view}
      files={files}
      releases={releases}
      expanded={expanded}
    />
  </LibrarySelectionWorkspace>
);

const mobileRow = (title: string) =>
  screen
    .getAllByRole("button", { name: title })
    .map((button) => button.closest("article"))
    .find((article): article is HTMLElement => Boolean(article));

it("opens album tracks below the entire album row", () => {
  const partial = {
    ...release,
    tracks: [{ ...release.tracks[0], published: null }],
  };
  const { rerender } = render(rows("albums", originalFiles, [partial]));
  const grid = screen.getByRole("grid", { name: "Альбомы медиатеки" });
  const trigger = within(grid).getByRole("button", { name: release.title });
  const albumRow = trigger.closest("tr");
  const detailsRow = albumRow?.nextElementSibling;
  const span = detailsRow?.firstElementChild;
  if (!span || !detailsRow || !albumRow)
    throw new Error("Missing album details row");
  expect(albumRow.querySelector("table")).toBeNull();
  expect(albumRow).toHaveTextContent("0 / 1");
  expect(albumRow).toHaveTextContent("Полнота неизвестна");
  expect(detailsRow.children).toHaveLength(1);
  expect(
    span.getAttribute("colspan") ?? span.getAttribute("aria-colspan"),
  ).toBe(String(grid.querySelectorAll(":scope > thead > tr > th").length));
  expect(
    within(detailsRow as HTMLElement).getByRole("link", {
      name: "First Light",
    }),
  ).toBeVisible();

  rerender(rows("albums", originalFiles, [partial], null));
  expect(
    within(grid).getByRole("button", { name: release.title }),
  ).toHaveAttribute("aria-expanded", "false");
  expect(detailsRow).not.toBeInTheDocument();
});

it("switches desktop catalog views without hook-order warnings", () => {
  const originalError = console.error;
  const errors: unknown[][] = [];
  const errorSpy = vi.spyOn(console, "error").mockImplementation((...args) => {
    errors.push(args);
    originalError(...args);
  });
  try {
    const { rerender } = render(rows("albums", originalFiles, [release]));
    expect(
      screen.getByRole("grid", { name: "Альбомы медиатеки" }),
    ).toBeTruthy();
    rerender(rows("tracks", originalFiles, [release]));
    expect(screen.getByRole("grid", { name: "Треки медиатеки" })).toBeTruthy();
    rerender(rows("albums", originalFiles, [release]));
    expect(
      screen.getByRole("grid", { name: "Альбомы медиатеки" }),
    ).toBeTruthy();

    const hookWarnings = errors
      .flat()
      .map(String)
      .filter((message) =>
        /^(?:Warning: )?(?:The final argument passed to .*changed size|React has detected a change in the order of Hooks)/i.test(
          message,
        ),
      );
    expect(hookWarnings).toEqual([]);
  } finally {
    errorSpy.mockRestore();
  }
});

it("renders mobile albums as labeled rows with expansion and selection controls", () => {
  render(rows("albums", originalFiles, [release]));
  // JSDOM renders both responsive surfaces; identify desktop semantically.
  expect(screen.getByRole("grid", { name: "Альбомы медиатеки" })).toBeTruthy();
  const albumRow = mobileRow(release.title);
  expect(albumRow).not.toBeNull();
  if (!albumRow) throw new Error("expected the mobile album article");
  expect(within(albumRow).getByText("Исполнитель")).toBeTruthy();
  expect(
    within(albumRow).getByRole("button", { name: release.title }),
  ).toHaveAttribute("aria-expanded", "true");
  expect(
    within(albumRow).getByRole("checkbox", {
      name: `Выбрать позиции: ${release.title}`,
    }),
  ).toBeTruthy();
  expect(
    within(albumRow).getByRole("link", { name: /First Light/ }),
  ).toBeTruthy();
});

it("renders mobile album credits, fallback artist links, and unknown artists", () => {
  const credited = {
    ...release,
    title: "Credited release",
    credits: [
      { artistId: originalArtists[0].id, credit: "Credit artist" },
      { artistId: null, credit: "Guest credit", joinPhrase: " feat. " },
    ],
  };
  const fallback = {
    ...release,
    id: "fallback",
    title: "Fallback release",
    credits: [],
    artistId: originalArtists[0].id,
  };
  const unknown = {
    ...release,
    id: "unknown",
    title: "Unknown release",
    credits: [],
    artistId: null,
  };
  render(rows("albums", originalFiles, [credited, fallback, unknown]));
  const creditRow = mobileRow(credited.title);
  expect(creditRow).not.toBeNull();
  const creditField = within(creditRow as HTMLElement).getByText(
    "Исполнитель",
    {
      selector: "dt",
    },
  ).parentElement;
  expect(
    within(creditField as HTMLElement).getByRole("link", {
      name: "Credit artist",
    }),
  ).toBeTruthy();
  expect(creditField?.querySelector("dd")?.textContent).toContain(
    "Guest credit",
  );
  const fallbackRow = mobileRow(fallback.title);
  const fallbackField = within(fallbackRow as HTMLElement).getByText(
    "Исполнитель",
    {
      selector: "dt",
    },
  ).parentElement;
  expect(
    within(fallbackField as HTMLElement).getByRole("link", {
      name: "Mira Vale",
    }),
  ).toHaveAttribute("href", `#/library/artists/${originalArtists[0].id}`);
  const unknownRow = mobileRow(unknown.title);
  expect(unknownRow).not.toBeNull();
  const unknownField = within(unknownRow as HTMLElement).getByText(
    "Исполнитель",
    {
      selector: "dt",
    },
  ).parentElement;
  expect(
    within(unknownField as HTMLElement).getByText("Артист не указан", {
      selector: "dd",
    }),
  ).toBeTruthy();
});

it("uses only recorded technical source properties and shows unknown otherwise", () => {
  const files = structuredClone(originalFiles);
  files["north-f1"].bits = null;
  files["north-f1"].sampleRate = undefined;
  render(rows("tracks", files, [release]));
  const mobile = screen.getByRole("list", { name: "Треки медиатеки" });
  expect(mobile.className).toContain("max-[599px]:grid");
  const desktop = screen.getByRole("grid", { name: "Треки медиатеки" });
  expect(desktop).toBeTruthy();
  const trackRow = within(mobile)
    .getByRole("link", { name: /First Light/ })
    .closest("li");
  expect(trackRow).not.toBeNull();
  const propertiesLabel = within(trackRow as HTMLElement).getByText(
    "Параметры",
    {
      selector: "dt",
    },
  );
  const propertiesField = propertiesLabel.parentElement;
  expect(propertiesField).not.toBeNull();
  expect(
    within(propertiesField as HTMLElement).getByText("—", { selector: "dd" }),
  ).toBeTruthy();
  expect(
    within(trackRow as HTMLElement).queryByText("24 bit · 48 kHz"),
  ).toBeNull();
});
