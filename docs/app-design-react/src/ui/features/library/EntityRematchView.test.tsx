import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import {
  type EntityRematchModel,
  EntityRematchView,
} from "./EntityRematchView";

it("shows the exact verified candidate before allowing confirmation", () => {
  const model: EntityRematchModel = {
    locale: "ru",
    kind: "recording",
    input: "",
    busy: false,
    onChange: vi.fn(),
    onLoad: vi.fn(),
    onConfirm: vi.fn(),
    onDismiss: vi.fn(),
  };
  const { rerender } = render(<EntityRematchView {...model} />);
  fireEvent.click(screen.getByText("Перепривязать запись"));
  expect(screen.queryByText("Подтвердить замену")).toBeNull();
  rerender(
    <EntityRematchView
      {...model}
      candidate={{ label: "Точное название", mbid: "candidate-mbid" }}
    />,
  );
  expect(screen.getByText("Точное название")).toBeTruthy();
  expect(screen.getByText("candidate-mbid")).toBeTruthy();
  fireEvent.click(screen.getByText("Подтвердить замену"));
  expect(model.onConfirm).toHaveBeenCalledOnce();
});
