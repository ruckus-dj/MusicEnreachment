import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { SourceRootList } from "../../../ui/features/sources/SourceRootList";

it("shows saved inventory independently from directory availability", () => {
  const onScan = vi.fn();
  const lastSuccessfulScanAt = "2026-09-26T10:20:00Z";
  render(
    <SourceRootList
      locale="en"
      onScan={onScan}
      rows={[
        {
          id: "old/archive",
          name: "Archive",
          path: "/mnt/archive",
          mode: "staged",
          availability: "unavailable",
          lastSuccessfulScanAt,
          inventory: {
            count: 12,
            path: "/previous/archive",
            stale: true,
          },
        },
      ]}
    />,
  );
  const grid = within(
    screen.getByRole("grid", { name: "Connected directories" }),
  );
  expect(grid.getByRole("link", { name: "Archive" })).toHaveAttribute(
    "href",
    "#/sources/old%2Farchive",
  );
  expect(grid.getByText("Unavailable")).toBeInTheDocument();
  expect(grid.getByText("12 files")).toBeInTheDocument();
  expect(
    grid.getByText(/inventory belongs to the previous path/i),
  ).toHaveTextContent("/previous/archive");
  const formatted = new Intl.DateTimeFormat("en-US", {
    dateStyle: "short",
    timeStyle: "short",
  }).format(new Date(lastSuccessfulScanAt));
  expect(grid.getByText(formatted)).toHaveAttribute(
    "datetime",
    lastSuccessfulScanAt,
  );
  const scan = grid.getByRole("button", { name: "Scan: Archive" });
  expect(scan).toBeDisabled();
  fireEvent.click(scan);
  expect(onScan).not.toHaveBeenCalled();
});

it("distinguishes loading, empty, and retryable errors", () => {
  const retry = vi.fn();
  const onScan = vi.fn();
  const { rerender } = render(
    <SourceRootList
      locale="en"
      rows={[]}
      state={{ kind: "loading" }}
      onScan={onScan}
    />,
  );
  expect(screen.getByRole("status")).toHaveTextContent("Loading directories");
  rerender(
    <SourceRootList
      locale="en"
      rows={[]}
      onScan={onScan}
      state={{ kind: "error", message: "Unavailable", onRetry: retry }}
    />,
  );
  const alert = within(screen.getByRole("alert"));
  expect(alert.getByText("Unavailable")).toBeInTheDocument();
  fireEvent.click(alert.getByRole("button", { name: "Retry" }));
  expect(retry).toHaveBeenCalledOnce();
  rerender(<SourceRootList locale="en" rows={[]} onScan={onScan} />);
  expect(screen.getByText("No directories registered.")).toBeInTheDocument();
});
