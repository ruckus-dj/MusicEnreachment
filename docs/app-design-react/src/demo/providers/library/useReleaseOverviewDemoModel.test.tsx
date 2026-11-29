import "@testing-library/jest-dom/vitest";
import { act, renderHook } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { LibraryReleaseOverviewModel } from "../../../ui/features/library/LibraryReleaseWorkspaceView";
import type {
  CatalogArtist,
  OriginalRelease,
  OriginalTrack,
  SourceFiles,
} from "./catalogData";
import {
  originalArtists,
  originalFiles,
  originalReleases,
} from "./catalogData";
import { useReleaseOverviewDemoModel } from "./useReleaseOverviewDemoModel";

const artist: CatalogArtist = { id: "artist", name: "Artist" };

function track(id: string, title: string, position: number): OriginalTrack {
  return {
    id,
    title,
    position,
    duration: 100,
    artistId: artist.id,
    sourceId: null,
    published: null,
  };
}

function release(id: string, tracks: OriginalTrack[]): OriginalRelease {
  return {
    id,
    title: id,
    artistId: artist.id,
    year: "2026",
    country: "",
    catalog: "",
    label: "",
    providerId: null,
    tracks,
  };
}

const firstRelease = release("release-one", [
  track("one", "One", 1),
  track("two", "Two", 2),
]);
const secondRelease = release("release-two", [track("other", "Other", 1)]);

type HarnessProps = {
  release?: OriginalRelease;
  files?: SourceFiles;
  selected?: ReadonlySet<string>;
  onSelect?: (ids: string[], value: boolean) => void;
  editionControls?: boolean;
};

function useModel({
  release: modelRelease = firstRelease,
  files = {},
  selected,
  onSelect,
  editionControls,
}: HarnessProps = {}) {
  return useReleaseOverviewDemoModel({
    release: modelRelease,
    artists: [artist],
    files,
    selected,
    onSelect,
    editionControls,
  });
}

function content(model: LibraryReleaseOverviewModel) {
  if (!("media" in model)) throw new Error("Expected release content");
  return model;
}

function rows(model: LibraryReleaseOverviewModel) {
  const releaseContent = content(model);
  return [
    ...releaseContent.media.flatMap((medium) => medium.tracks),
    ...(releaseContent.fallbackTracks ?? []),
    ...(releaseContent.unassignedTracks ?? []),
  ];
}

describe("useReleaseOverviewDemoModel selection", () => {
  it("starts empty and keeps local selection across edition retention", () => {
    const { result, rerender } = renderHook((props: HarnessProps) =>
      useModel(props),
    );

    expect(
      rows(result.current).every((row) => !row.selection?.isSelected),
    ).toBe(true);
    expect(content(result.current).heading.selection?.isSelected).toBe(false);

    act(() => rows(result.current)[0].selection?.onChange?.(true));
    expect(rows(result.current)[0].selection?.isSelected).toBe(true);
    expect(content(result.current).heading.selection?.isSelected).toBe(false);
    expect(content(result.current).heading.selection?.isIndeterminate).toBe(
      true,
    );

    act(() => content(result.current).heading.selection?.onChange?.(true));
    expect(rows(result.current).every((row) => row.selection?.isSelected)).toBe(
      true,
    );
    expect(content(result.current).heading.selection?.isSelected).toBe(true);

    rerender({ editionControls: false });
    expect(content(result.current).heading.selection).toBeUndefined();
    expect(rows(result.current).every((row) => row.selection?.isSelected)).toBe(
      true,
    );

    rerender({ editionControls: true });
    expect(content(result.current).heading.selection?.isSelected).toBe(true);
  });

  it("resets local selection when the release identity changes", () => {
    const { result, rerender } = renderHook((props: HarnessProps) =>
      useModel(props),
    );

    act(() => rows(result.current)[0].selection?.onChange?.(true));
    expect(rows(result.current)[0].selection?.isSelected).toBe(true);

    rerender({ release: secondRelease });
    expect(rows(result.current)[0].selection?.isSelected).toBe(false);
  });

  it("uses the provided controlled selection and callback", () => {
    const onSelect = vi.fn();
    const { result, rerender } = renderHook((props: HarnessProps) =>
      useModel(props),
    );

    rerender({ selected: new Set(["one"]), onSelect });
    expect(rows(result.current)[0].selection?.isSelected).toBe(true);
    expect(rows(result.current)[1].selection?.isSelected).toBe(false);

    act(() => rows(result.current)[0].selection?.onChange?.(false));
    expect(onSelect).toHaveBeenCalledWith(["one"], false);
    expect(rows(result.current)[0].selection?.isSelected).toBe(true);

    rerender({ selected: new Set(), onSelect });
    expect(rows(result.current)[0].selection?.isSelected).toBe(false);
  });
});

describe("useReleaseOverviewDemoModel source facts", () => {
  it("counts available source variants from inventory locations", () => {
    const sourceRelease = originalReleases.find((item) => item.id === "north");
    if (!sourceRelease) throw new Error("Missing demo release");
    const { result } = renderHook(() =>
      useReleaseOverviewDemoModel({
        release: sourceRelease,
        artists: originalArtists,
        files: originalFiles,
      }),
    );

    const firstRow = rows(result.current)[0];
    expect(firstRow).toMatchObject({
      sourceCount: 2,
      availableSourceCount: 2,
      properties: "24 bit · 48 kHz",
    });
    expect(firstRow).not.toHaveProperty("hasAudio");
  });
});
