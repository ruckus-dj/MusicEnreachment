import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { SourceListPageView } from "./SourceListPageView";
import type {
  SourceRegistrationCommands,
  SourceRegistrationResult,
} from "./SourceRegistrationView";

function renderList(registration?: SourceRegistrationCommands) {
  return render(
    <SourceListPageView
      locale="en"
      rows={[]}
      onScan={vi.fn()}
      loaded
      registration={registration}
    />,
  );
}

function openRegistration() {
  fireEvent.click(screen.getByRole("button", { name: "Add source" }));
  return screen.getByRole("form", { name: "New source" });
}

function fillName(form: HTMLElement) {
  fireEvent.change(within(form).getByRole("textbox", { name: "Source name" }), {
    target: { value: "  Archive  " },
  });
}

beforeEach(() => {
  window.location.hash = "#/sources";
});

it("owns validation, reset, and focus for registration", () => {
  const register = vi.fn();
  renderList({ register, browse: vi.fn() });
  expect(screen.getByRole("heading", { name: "Sources" })).toHaveFocus();
  const form = openRegistration();
  expect(within(form).getByLabelText("Source name")).toHaveFocus();
  fireEvent.submit(form);
  expect(screen.getByRole("alert")).toHaveTextContent("Enter a source name.");
  expect(screen.getByRole("alert")).toHaveFocus();
  fillName(form);
  fireEvent.submit(form);
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Choose a server directory.",
  );
  expect(register).not.toHaveBeenCalled();

  fireEvent.click(within(form).getByRole("button", { name: "Cancel" }));
  expect(screen.getByRole("button", { name: "Add source" })).toHaveFocus();
  const reopened = openRegistration();
  expect(within(reopened).getByLabelText("Source name")).toHaveValue("");
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("exposes no registration without commands and no picker for a fixed path", async () => {
  const view = renderList();
  expect(screen.queryByRole("button", { name: "Add source" })).toBeNull();
  view.unmount();

  const register = vi.fn<SourceRegistrationCommands["register"]>();
  register.mockResolvedValueOnce({ ok: false, error: "pathOverlap" });
  register.mockResolvedValueOnce({ ok: true, id: "new/archive" });
  renderList({ register, initialPath: "/archive" });
  const form = openRegistration();
  expect(within(form).getByLabelText("Server directory")).toHaveAttribute(
    "readonly",
  );
  expect(
    within(form).queryByRole("button", { name: /choose/i }),
  ).not.toBeInTheDocument();
  fillName(form);
  fireEvent.submit(form);
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Choose a processing mode explicitly",
  );
  fireEvent.click(within(form).getByRole("radio", { name: "In place" }));
  await act(async () => fireEvent.submit(form));
  expect(register).toHaveBeenCalledWith({
    name: "Archive",
    path: "/archive",
    mode: "in_place",
  });
  expect(screen.getByRole("alert")).toHaveTextContent("overlaps");
  expect(window.location.hash).toBe("#/sources");
  expect(within(form).getByLabelText("Source name")).toHaveValue("  Archive  ");

  await act(async () => fireEvent.submit(form));
  expect(window.location.hash).toBe("#/sources/new%2Farchive");
  expect(screen.queryByRole("form", { name: "New source" })).toBeNull();
});

it("ignores duplicate submits and does not navigate away from a newer route", async () => {
  let resolve!: (result: SourceRegistrationResult) => void;
  const register = vi.fn(
    () =>
      new Promise<SourceRegistrationResult>((settle) => {
        resolve = settle;
      }),
  );
  renderList({ register, initialPath: "/archive" });
  const form = openRegistration();
  fillName(form);
  fireEvent.click(within(form).getByRole("radio", { name: "In place" }));
  fireEvent.submit(form);
  fireEvent.submit(form);
  expect(register).toHaveBeenCalledOnce();
  expect(within(form).getByRole("button", { name: "Cancel" })).toBeDisabled();

  window.location.hash = "#/operations";
  await act(async () => resolve({ ok: true, id: "archive" }));
  expect(window.location.hash).toBe("#/operations");
});
