import { render, screen } from "@testing-library/react";
import { useEffect } from "react";
import { expect, it, vi } from "vitest";
import type { SourceCleanupModel } from "../../../ui/features/sources/SourceCleanupOutlet";
import type { SourceInventoryModel } from "../../../ui/features/sources/SourceInventoryOutlet";
import {
  SourcesContent,
  type SourcesPage,
} from "../../../ui/features/sources/SourcesRouteOutlet";

function SourcePanels({ page }: { page: SourcesPage }) {
  const usePage = () => page;
  return (
    <SourcesContent
      route={
        page.view === "list"
          ? { view: "list" }
          : { view: "detail", id: "fixture" }
      }
      useReaders={() => ({
        useList: usePage,
        useRoot: usePage,
        useLocation: usePage,
      })}
    />
  );
}

it("mounts the inventory reader only on detail and rebinds it without remounting", () => {
  const mount = vi.fn();
  const unmount = vi.fn();
  function useInventory({ path }: { path: string }): SourceInventoryModel {
    useEffect(() => {
      mount();
      return () => unmount();
    }, []);
    return { rows: [{ id: path, path, status: "not_analyzed" }] };
  }
  const missing = {
    view: "detail",
    detail: "missing",
    title: "Not found",
    id: "missing",
    back: { href: "#/sources", label: "Back" },
  } satisfies SourcesPage;
  const detail = (path?: string): SourcesPage => ({
    view: "detail",
    detail: "root",
    locale: "en",
    headingId: "source-title",
    heading: {
      headingId: "source-title",
      title: "Source",
      sourcesHref: "#/sources",
    },
    inventory: path
      ? { useModel: useInventory.bind(null, { path }), props: {} }
      : undefined,
  });

  const { rerender } = render(<SourcePanels page={missing} />);
  rerender(<SourcePanels page={detail()} />);
  expect(mount).not.toHaveBeenCalled();
  rerender(<SourcePanels page={detail("first.flac")} />);
  expect(screen.getByText("first.flac")).toBeInTheDocument();
  expect(mount).toHaveBeenCalledOnce();
  rerender(<SourcePanels page={detail("second.flac")} />);
  expect(screen.getByText("second.flac")).toBeInTheDocument();
  expect(mount).toHaveBeenCalledOnce();
  expect(unmount).not.toHaveBeenCalled();
  rerender(<SourcePanels page={missing} />);
  expect(screen.queryByText("second.flac")).not.toBeInTheDocument();
  expect(unmount).toHaveBeenCalledOnce();
});

it("mounts the cleanup reader only while the list is loaded", () => {
  const mount = vi.fn();
  const unmount = vi.fn();
  function useCleanup(): SourceCleanupModel {
    useEffect(() => {
      mount();
      return () => unmount();
    }, []);
    return {
      locale: "en",
      candidates: [],
      submitted: [],
      loading: false,
      busy: false,
      isPending: false,
      onLoad: vi.fn(),
      start: vi.fn(),
    };
  }
  const list = (loaded: boolean): SourcesPage => ({
    view: "list",
    locale: "en",
    rows: [],
    onScan: vi.fn(),
    loaded,
    cleanup: { useModel: useCleanup },
  });

  const { rerender } = render(<SourcePanels page={list(false)} />);
  expect(mount).not.toHaveBeenCalled();
  rerender(<SourcePanels page={list(true)} />);
  expect(
    screen.getByRole("heading", { name: "Temporary analysis copies" }),
  ).toBeInTheDocument();
  expect(mount).toHaveBeenCalledOnce();
  rerender(<SourcePanels page={list(false)} />);
  expect(unmount).toHaveBeenCalledOnce();
});
