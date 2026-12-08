import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { LibraryCatalogAlbumModel } from "./LibraryCatalogResults";
import {
  type LibraryCatalogRead,
  type LibraryCatalogReader,
  LibraryCatalogRoute,
} from "./LibraryCatalogRoute";

it("requests album details by UI-owned expansion and clears it on a tab switch", () => {
  window.history.replaceState(null, "", "#/library?view=albums");
  const useAlbums = vi.fn(
    (_expanded: string | null): LibraryCatalogAlbumModel => ({
      albums: [{ id: "album-1", title: "First album", provider: "local" }],
    }),
  );
  const useModel = vi.fn<LibraryCatalogReader>((query) => ({
    page: {
      summary: { artists: 1, releases: 1, positions: 1, published: 0 },
      status: { kind: "ready", hasItems: true, total: 1 },
      results:
        query.view === "albums"
          ? {
              kind: "albums",
              model: { key: "test-albums", useModel: useAlbums },
            }
          : { kind: "artists", artists: [] },
    },
  }));
  render(<LibraryCatalogRoute locale="en" useModel={useModel} />);

  expect(useModel).toHaveBeenLastCalledWith({
    view: "albums",
    query: "",
    publication: "all",
    availability: "all",
    offset: 0,
  });
  expect(useAlbums).toHaveBeenLastCalledWith(null);
  const table = screen.getByRole("grid", { name: "Library albums" });
  fireEvent.click(within(table).getByRole("button", { name: "First album" }));
  expect(useAlbums).toHaveBeenLastCalledWith("album-1");

  fireEvent.click(screen.getByRole("tab", { name: "Artists" }));
  fireEvent.click(screen.getByRole("tab", { name: "All releases" }));
  expect(useAlbums).toHaveBeenLastCalledWith(null);
});

it("clamps only an accepted page, not a pending or failed read", async () => {
  window.history.replaceState(null, "", "#/library?view=artists&offset=100");
  let status: LibraryCatalogRead["status"] = { kind: "loading" };
  const useModel = vi.fn<LibraryCatalogReader>(() => ({
    page: { summary: null, status, results: { kind: "artists", artists: [] } },
  }));
  const { rerender } = render(
    <LibraryCatalogRoute locale="en" useModel={useModel} />,
  );
  expect(window.location.hash).toContain("offset=100");

  status = { kind: "failure", status: 500, retry: vi.fn() };
  rerender(<LibraryCatalogRoute locale="en" useModel={useModel} />);
  expect(window.location.hash).toContain("offset=100");

  status = { kind: "ready", hasItems: false, total: 10 };
  rerender(<LibraryCatalogRoute locale="en" useModel={useModel} />);
  await waitFor(() => {
    expect(useModel).toHaveBeenLastCalledWith(
      expect.objectContaining({ offset: 0 }),
    );
    expect(window.location.hash).not.toContain("offset=");
  });
});

it("localizes a membership failure without asking the provider for copy", () => {
  window.history.replaceState(null, "", "#/library");
  const retry = vi.fn();
  const useModel: LibraryCatalogReader = () => ({
    page: {
      summary: null,
      results: { kind: "artists", artists: [] },
      status: {
        kind: "ready",
        hasItems: true,
        total: 1,
      },
    },
    selection: { kind: "failure", reason: "unavailable", retry },
  });
  const { rerender } = render(
    <LibraryCatalogRoute locale="en" useModel={useModel} />,
  );
  expect(
    screen.getByText("Could not determine this page’s positions."),
  ).toBeVisible();
  rerender(<LibraryCatalogRoute locale="ru" useModel={useModel} />);
  expect(
    screen.getByText("Не удалось определить позиции на странице."),
  ).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Повторить" }));
  expect(retry).toHaveBeenCalledTimes(1);
});

it("discards a draft search when the browser restores another catalog address", () => {
  vi.useFakeTimers();
  try {
    window.history.replaceState(null, "", "#/library?q=Current");
    const useModel = vi.fn<LibraryCatalogReader>(() => ({
      page: {
        summary: null,
        results: { kind: "artists", artists: [] },
        status: { kind: "ready", hasItems: false, total: 0 },
      },
    }));
    render(<LibraryCatalogRoute locale="en" useModel={useModel} />);
    const search = screen.getByRole("searchbox", {
      name: "Search the library",
    });
    fireEvent.change(search, { target: { value: "Not committed" } });
    expect(useModel).toHaveBeenLastCalledWith(
      expect.objectContaining({ query: "Current" }),
    );

    act(() => {
      window.history.replaceState(null, "", "#/library?q=Restored");
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    act(() => vi.advanceTimersByTime(300));
    expect(search).toHaveValue("Restored");
    expect(window.location.hash).toBe("#/library?q=Restored");
    expect(useModel).toHaveBeenLastCalledWith(
      expect.objectContaining({ query: "Restored" }),
    );
  } finally {
    vi.useRealTimers();
  }
});
