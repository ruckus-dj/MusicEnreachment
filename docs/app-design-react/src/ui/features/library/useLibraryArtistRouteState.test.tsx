import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { useLibraryArtistRouteState } from "./useLibraryArtistRouteState";

const address =
  "#/library/artists/mira?view=albums&q=Mira&publication=published&availability=missing&offset=50";

function visit(hash: string) {
  window.history.replaceState(null, "", hash);
  window.dispatchEvent(new HashChangeEvent("hashchange"));
}

beforeEach(() => {
  vi.useFakeTimers();
  visit(address);
});

afterEach(() => {
  vi.useRealTimers();
  visit("#/library");
});

it("keeps a draft out of requests and page links until the debounce commits it", () => {
  const { result } = renderHook(() => useLibraryArtistRouteState("mira"));
  act(() => result.current.controls.onQueryChange("Next artist"));

  expect(result.current.controls.query).toBe("Next artist");
  expect(result.current.request).toMatchObject({
    query: "Mira",
    offset: 50,
    limit: 50,
  });
  expect(result.current.pageHref(100)).toBe(
    address.replace("offset=50", "offset=100"),
  );
  act(() => vi.advanceTimersByTime(249));
  expect(window.location.hash).toBe(address);
  act(() => vi.advanceTimersByTime(1));
  expect(window.location.hash).toBe(
    "#/library/artists/mira?view=albums&q=Next+artist&publication=published&availability=missing",
  );
});

it("adopts a restored deep link and cancels typing even when the query did not change", () => {
  const { result } = renderHook(() => useLibraryArtistRouteState("mira"));
  act(() => result.current.controls.onQueryChange("Uncommitted"));
  const restored = address.replace("offset=50", "offset=100");
  act(() => visit(restored));
  act(() => vi.advanceTimersByTime(300));

  expect(result.current.controls.query).toBe("Mira");
  expect(result.current.request.offset).toBe(100);
  expect(window.location.hash).toBe(restored);
});

it("preserves the committed query in the link back to the catalog", () => {
  const { result } = renderHook(() => useLibraryArtistRouteState("mira"));
  expect(result.current.libraryHref).toBe(address.replace("/artists/mira", ""));
});

it("leaves a bare address alone for an unchanged filter", () => {
  const bare = "#/library/artists/mira";
  visit(bare);
  const { result } = renderHook(() => useLibraryArtistRouteState("mira"));
  act(() => result.current.controls.onFilterChange("all"));
  expect(window.location.hash).toBe(bare);
});
