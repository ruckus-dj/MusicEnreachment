import "@testing-library/jest-dom/vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { createRef } from "react";
import { expect, it, vi } from "vitest";
import {
  type ReleaseCoverCandidatesModel,
  ReleaseCoverEditorView,
  type ReleaseCoverEditorViewProps,
} from "./ReleaseCoverEditorView";

function candidates(
  overrides: Partial<ReleaseCoverCandidatesModel> = {},
): ReleaseCoverCandidatesModel {
  return {
    status: "idle",
    items: [],
    onReveal: vi.fn(),
    onRetry: vi.fn(),
    onSelect: vi.fn(),
    ...overrides,
  };
}

function editor(
  overrides: Partial<ReleaseCoverEditorViewProps> = {},
): ReleaseCoverEditorViewProps {
  return {
    locale: "en",
    releaseTitle: "Collected Rooms",
    releaseId: "release-1",
    fileInput: createRef<HTMLInputElement>(),
    busy: false,
    savePendingDisabled: true,
    applyDisabled: true,
    retryDisabled: true,
    onFileChange: vi.fn(),
    onSavePending: vi.fn(),
    onApply: vi.fn(),
    onRetry: vi.fn(),
    onCancel: vi.fn(),
    ...overrides,
  };
}

it("shows available artwork immediately with lazy no-referrer thumbnails", () => {
  const model = candidates({
    status: "loaded",
    items: [
      {
        id: "front",
        front: true,
        back: false,
        types: ["Front", "Booklet"],
        comment: "Front cover",
        thumbnailSrc: "/api/cover/front.jpg",
      },
      {
        id: "back",
        front: false,
        back: true,
        types: ["Back"],
        comment: "",
        thumbnailSrc: "/api/cover/back.jpg",
      },
    ],
  });
  const view = render(
    <ReleaseCoverEditorView {...editor({ candidates: model })} />,
  );

  expect(model.onReveal).toHaveBeenCalledTimes(1);
  expect(
    screen.getAllByRole("button", { name: /Select artwork/ }),
  ).toHaveLength(2);

  const thumbnail = view.container.querySelector("img");
  expect(thumbnail).toHaveAttribute("src", "/api/cover/front.jpg");
  expect(thumbnail).toHaveAttribute("loading", "lazy");
  expect(thumbnail).toHaveAttribute("referrerpolicy", "no-referrer");

  const front = screen.getByRole("button", {
    name: "Select artwork: Front, Booklet, Front cover",
  });
  expect(front).toHaveAttribute("type", "button");
  expect(front).toHaveAttribute("aria-pressed", "false");
  expect(front).not.toBeDisabled();
  fireEvent.click(front);
  expect(model.onSelect).toHaveBeenCalledWith("front");
  expect(
    screen.getByRole("button", { name: "Select artwork: Back" }),
  ).toBeVisible();
  expect(screen.getByLabelText("Choose PNG or JPEG")).toBeVisible();
});

it("marks the staged candidate and keeps Apply explicit", () => {
  const model = candidates({
    status: "loaded",
    items: [
      {
        id: "front",
        front: true,
        back: false,
        types: ["Front"],
        comment: "",
        thumbnailSrc: "/api/cover/front.jpg",
      },
    ],
    stagedId: "front",
  });
  const onApply = vi.fn();
  const onCancel = vi.fn();
  const view = render(
    <ReleaseCoverEditorView
      {...editor({
        candidates: model,
        pending: { imageSrc: "/api/cover/front.jpg" },
        applyDisabled: false,
        retryDisabled: false,
        onApply,
        onCancel,
      })}
    />,
  );

  expect(
    screen.getByRole("button", { name: "Select artwork: Front" }),
  ).toHaveAttribute("aria-pressed", "true");
  expect(screen.getByText("Staged for apply")).toBeVisible();
  expect(screen.getByText("Pending cover — not applied yet")).toBeVisible();

  fireEvent.click(screen.getByRole("button", { name: "Apply" }));
  expect(onApply).toHaveBeenCalledTimes(1);

  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(onCancel).toHaveBeenCalledTimes(1);
  expect(onApply).toHaveBeenCalledTimes(1);

  view.rerender(
    <ReleaseCoverEditorView
      {...editor({
        candidates: model,
        pending: { imageSrc: "/api/cover/front.jpg" },
        applyDisabled: false,
        retryDisabled: false,
        onApply,
        onCancel,
      })}
    />,
  );
  expect(screen.getByRole("region", { name: "Current cover" })).toBeVisible();
});

it("shows a pending artwork state with retry", () => {
  const pending = candidates({ status: "pending" });
  render(<ReleaseCoverEditorView {...editor({ candidates: pending })} />);

  expect(screen.getByRole("status")).toHaveTextContent(
    "Cover Art Archive artwork is still being prepared. Retry in a moment.",
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Retry loading artwork" }),
  );
  expect(pending.onRetry).toHaveBeenCalledTimes(1);
});

it("shows loading, empty, and retryable error states for artwork choices", () => {
  const error = candidates({
    status: "error",
    error: "Could not load Cover Art Archive artwork.",
  });
  const view = render(
    <ReleaseCoverEditorView {...editor({ candidates: error })} />,
  );

  expect(screen.getByRole("alert")).toHaveTextContent(
    "Could not load Cover Art Archive artwork.",
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Retry loading artwork" }),
  );
  expect(error.onRetry).toHaveBeenCalledTimes(1);

  const empty = candidates({ status: "loaded", items: [] });
  view.rerender(<ReleaseCoverEditorView {...editor({ candidates: empty })} />);
  expect(
    screen.getByText(
      "No Cover Art Archive artwork was found for this edition.",
    ),
  ).toBeVisible();
  expect(screen.queryByRole("button", { name: /Select artwork/ })).toBeNull();

  const loading = candidates({ status: "loading" });
  view.rerender(
    <ReleaseCoverEditorView {...editor({ candidates: loading })} />,
  );
  expect(screen.getByRole("status")).toHaveTextContent(
    "Loading Cover Art Archive artwork…",
  );
});

it("localizes the artwork choices and chips", () => {
  const model = candidates({
    status: "loaded",
    items: [
      {
        id: "front",
        front: true,
        back: false,
        types: ["Front"],
        comment: "Обложка",
        thumbnailSrc: "/api/cover/front.jpg",
      },
    ],
  });
  render(
    <ReleaseCoverEditorView
      {...editor({
        locale: "ru",
        releaseTitle: "Collected Rooms",
        candidates: model,
      })}
    />,
  );

  expect(screen.getByRole("heading", { name: "Обложка релиза" })).toBeVisible();
  expect(
    screen.getByRole("button", {
      name: "Выбрать изображение: Лицевая, Обложка",
    }),
  ).toBeVisible();
  expect(screen.getByRole("button", { name: "Применить" })).toBeVisible();
  expect(screen.getByRole("button", { name: "Отмена" })).toBeVisible();
});
