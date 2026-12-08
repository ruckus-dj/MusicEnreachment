import { render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { OperationProgressView } from "./OperationProgressView";

it("focuses a new failure, not a relabeling of the same failure", () => {
  const onRetry = vi.fn();
  function view(message: string, focusKey: number) {
    return (
      <OperationProgressView
        locale="en"
        statusRead={{ message, focusKey, pending: false, onRetry }}
      />
    );
  }
  const { rerender } = render(view("Cannot read status", 1));
  expect(screen.getByRole("alert")).toHaveFocus();

  const retry = screen.getByRole("button", { name: "Retry status read" });
  retry.focus();
  rerender(view("Status unavailable", 1));
  expect(retry).toHaveFocus();

  rerender(view("Status unavailable", 2));
  expect(screen.getByRole("alert")).toHaveFocus();
});
