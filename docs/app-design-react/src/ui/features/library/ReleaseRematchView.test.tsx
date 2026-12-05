import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { ReleaseRematchModel } from "./ReleaseRematchView";
import { TrackProviderRefreshView } from "./TrackScreenView";

function model(): ReleaseRematchModel {
  return {
    locale: "en",
    candidate: "candidate",
    positions: [
      {
        id: "local",
        label: "Disc 1 · Track 1",
        choices: [{ id: "target", label: "Disc 2 · Track 3" }],
      },
    ],
    preview: null,
    busy: false,
    onCandidateChange: vi.fn(),
    onLoad: vi.fn(),
    onSelect: vi.fn(),
    onPreview: vi.fn(),
    onConfirm: vi.fn(),
    onDismiss: vi.fn(),
  };
}

it("offers rematch only with an issue and requires an explicit compatible position before preview", () => {
  const data = model();
  const position = data.positions?.[0];
  if (!position) throw new Error("missing position");
  const { rerender } = render(<TrackProviderRefreshView rematch={data} />);
  expect(
    screen.queryByRole("button", { name: "Rematch release" }),
  ).not.toBeInTheDocument();
  rerender(<TrackProviderRefreshView issue="Not found" rematch={data} />);
  fireEvent.click(screen.getByRole("button", { name: "Rematch release" }));
  expect(screen.getByRole("dialog", { name: "Rematch release" })).toBeVisible();
  expect(
    screen.getByRole("button", { name: "Preview replacement" }),
  ).toBeDisabled();
  fireEvent.change(screen.getByRole("combobox", { name: "Disc 1 · Track 1" }), {
    target: { value: "target" },
  });
  expect(data.onSelect).toHaveBeenCalledWith("local", "target");
  rerender(
    <TrackProviderRefreshView
      issue="Not found"
      rematch={{
        ...data,
        positions: [{ ...position, selectedTargetId: "target" }],
      }}
    />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Preview replacement" }));
  expect(data.onPreview).toHaveBeenCalledOnce();
  expect(
    screen.queryByRole("button", { name: "Confirm replacement" }),
  ).not.toBeInTheDocument();
  rerender(
    <TrackProviderRefreshView
      issue="Not found"
      rematch={{
        ...data,
        positions: [{ ...position, selectedTargetId: "target" }],
        preview: { summary: "Replacement edition" },
      }}
    />,
  );
  expect(screen.getByText(/Local files, CURRENT/)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Confirm replacement" }));
  expect(data.onConfirm).toHaveBeenCalledOnce();
});

it("shows localized progress and prevents dismissal while busy", () => {
  const data = { ...model(), locale: "ru" as const };
  const { rerender } = render(
    <TrackProviderRefreshView issue="Проблема" rematch={data} />,
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Перепривязать издание" }),
  );
  rerender(
    <TrackProviderRefreshView
      issue="Проблема"
      rematch={{ ...data, busy: true }}
    />,
  );
  expect(screen.getByRole("status")).toHaveTextContent("Выполняется");
  expect(screen.getByRole("button", { name: "Отмена" })).toBeDisabled();
});
