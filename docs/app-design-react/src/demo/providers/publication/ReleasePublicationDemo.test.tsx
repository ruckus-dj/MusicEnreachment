import "@testing-library/jest-dom/vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { AggregatePublicationPreviewView } from "../../../ui/features/library/AggregatePublicationPreviewView";
import { useI18n } from "../demoPreferences";
import type {
  CatalogArtist,
  OriginalRelease,
  OriginalTrack,
  SourceFile,
} from "../library/catalogData";
import type { DemoPublicationCatalog } from "./libraryPublicationDemo";
import {
  type ReleasePublicationDemoProvider,
  useReleasePublicationDemoModel,
} from "./ReleasePublicationDemo";
import { useReleasePublicationPreviewState } from "./useReleasePublicationPreviewState";

function ReleasePublicationDemo(
  props: Parameters<typeof useReleasePublicationDemoModel>[0],
) {
  const { locale } = useI18n();
  const model = useReleasePublicationDemoModel(props);
  return (
    <AggregatePublicationPreviewView
      {...model}
      locale={locale}
      inlineInspector
      hideHeading
    />
  );
}

const artist: CatalogArtist = { id: "artist", name: "Artist" };

function track(
  id: string,
  title: string,
  position: number,
  sourceId: string,
): OriginalTrack {
  return {
    id,
    title,
    position,
    duration: 100,
    artistId: artist.id,
    sourceId,
    published: null,
  };
}

function source(id: string): SourceFile {
  return {
    id,
    name: `${id}.flac`,
    duration: 100,
    size: "1",
    tags: {},
    available: true,
    locations: [{ id: `${id}-location`, rootId: "root", path: `${id}.flac` }],
    path: `${id}.flac`,
    codec: "FLAC",
    bits: 16,
    sampleRate: 44_100,
    bitrate: 1_000,
  };
}

function release(tracks: OriginalTrack[]): OriginalRelease {
  return {
    id: "release",
    title: "Release",
    artistId: artist.id,
    year: "2026",
    country: "",
    catalog: "",
    label: "",
    providerId: null,
    tracks,
  };
}

function catalog(inventoryVersion = 1): DemoPublicationCatalog {
  return {
    releases: [
      release([
        track("one", "One", 1, "source-one"),
        track("two", "Two", 2, "source-two"),
      ]),
    ],
    files: {
      "source-one": source("source-one"),
      "source-two": source("source-two"),
    },
    artists: [artist],
    destination: { outputDirectory: "/out", format: "mka" },
    inventoryVersion,
  };
}

function provider(
  publicationCatalog: DemoPublicationCatalog = catalog(),
  onQueue = vi.fn(),
): ReleasePublicationDemoProvider {
  return { catalog: publicationCatalog, pending: [], onQueue };
}

function PreviewHarness({
  open,
  publicationRelease,
  publicationProvider,
  selectedIds,
}: {
  open: boolean;
  publicationRelease: OriginalRelease;
  publicationProvider: ReleasePublicationDemoProvider;
  selectedIds: ReadonlySet<string>;
}) {
  const preview = useReleasePublicationPreviewState(publicationRelease.id);
  return open ? (
    <ReleasePublicationDemo
      release={publicationRelease}
      provider={publicationProvider}
      selectedIds={selectedIds}
      preview={preview}
    />
  ) : null;
}

describe("ReleasePublicationDemo", () => {
  it("leaves unprepared selected positions not-prepared instead of blocked", () => {
    render(
      <PreviewHarness
        open
        publicationRelease={release([
          track("one", "One", 1, "source-one"),
          track("two", "Two", 2, "source-two"),
        ])}
        publicationProvider={provider()}
        selectedIds={new Set(["one", "two"])}
      />,
    );

    expect(
      within(screen.getByRole("button", { name: "01. One" })).getByText(
        "Предпросмотр не подготовлен",
      ),
    ).toBeVisible();
    expect(
      within(screen.getByRole("button", { name: "02. Two" })).getByText(
        "Предпросмотр не подготовлен",
      ),
    ).toBeVisible();
    expect(screen.queryByRole("note")).toBeNull();
    expect(screen.queryByText("Заблокировано")).toBeNull();
    expect(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    ).toBeDisabled();
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it("prepares only the selected positions", () => {
    render(
      <PreviewHarness
        open
        publicationRelease={release([
          track("one", "One", 1, "source-one"),
          track("two", "Two", 2, "source-two"),
        ])}
        publicationProvider={provider()}
        selectedIds={new Set(["one"])}
      />,
    );

    fireEvent.click(
      screen.getByRole("button", { name: "Подготовить предпросмотр" }),
    );

    expect(screen.getByRole("button", { name: /One/ })).toBeVisible();
    expect(screen.queryByRole("button", { name: /Two/ })).toBeNull();
    expect(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    ).toBeEnabled();
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it("keeps prepared state across dialog mounts and invalidates it for a changed selection", () => {
    const publicationRelease = release([
      track("one", "One", 1, "source-one"),
      track("two", "Two", 2, "source-two"),
    ]);
    const { rerender } = render(
      <PreviewHarness
        open
        publicationRelease={publicationRelease}
        publicationProvider={provider()}
        selectedIds={new Set(["one"])}
      />,
    );

    fireEvent.click(
      screen.getByRole("button", { name: "Подготовить предпросмотр" }),
    );
    expect(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    ).toBeEnabled();

    rerender(
      <PreviewHarness
        open={false}
        publicationRelease={publicationRelease}
        publicationProvider={provider()}
        selectedIds={new Set(["one"])}
      />,
    );
    expect(
      screen.queryByRole("button", {
        name: "Подготовить предпросмотр",
      }),
    ).toBeNull();

    rerender(
      <PreviewHarness
        open
        publicationRelease={publicationRelease}
        publicationProvider={provider()}
        selectedIds={new Set(["one"])}
      />,
    );
    expect(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    ).toBeEnabled();

    rerender(
      <PreviewHarness
        open
        publicationRelease={publicationRelease}
        publicationProvider={provider()}
        selectedIds={new Set(["two"])}
      />,
    );
    expect(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    ).toBeDisabled();
    expect(
      within(screen.getByRole("button", { name: "02. Two" })).getByText(
        "Предпросмотр не подготовлен",
      ),
    ).toBeVisible();
    expect(screen.queryByRole("note")).toBeNull();
  });

  it("resets a prepared snapshot when the publication mode changes", () => {
    render(
      <PreviewHarness
        open
        publicationRelease={release([track("one", "One", 1, "source-one")])}
        publicationProvider={provider()}
        selectedIds={new Set(["one"])}
      />,
    );

    fireEvent.click(
      screen.getByRole("button", { name: "Подготовить предпросмотр" }),
    );
    expect(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    ).toBeEnabled();

    fireEvent.click(screen.getByRole("radio", { name: "Принудительная" }));

    expect(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    ).toBeDisabled();
    expect(
      within(screen.getByRole("button", { name: "01. One" })).getByText(
        "Предпросмотр не подготовлен",
      ),
    ).toBeVisible();
    expect(screen.queryByRole("note")).toBeNull();
  });

  it("blocks stale prepared outputs at confirmation time", () => {
    const onQueue = vi.fn();
    const publicationRelease = release([track("one", "One", 1, "source-one")]);
    const { rerender } = render(
      <PreviewHarness
        open
        publicationRelease={publicationRelease}
        publicationProvider={provider(catalog(1), onQueue)}
        selectedIds={new Set(["one"])}
      />,
    );

    fireEvent.click(
      screen.getByRole("button", { name: "Подготовить предпросмотр" }),
    );
    rerender(
      <PreviewHarness
        open
        publicationRelease={publicationRelease}
        publicationProvider={provider(catalog(2), onQueue)}
        selectedIds={new Set(["one"])}
      />,
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    );

    expect(onQueue).not.toHaveBeenCalled();
    expect(screen.getAllByText("Заблокировано").length).toBeGreaterThan(0);
    expect(
      screen.getByRole("button", { name: "Подтвердить готовые публикации" }),
    ).toBeDisabled();
  });
});
