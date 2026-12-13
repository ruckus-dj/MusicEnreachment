import "@testing-library/jest-dom/vitest";
import { fireEvent, render, screen } from "@testing-library/react";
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
    busy: false,
    applyDisabled: true,
    retryDisabled: true,
    stageUpload: vi.fn(),
    onApply: vi.fn(),
    onRetry: vi.fn(),
    onCancel: vi.fn(),
    ...overrides,
  };
}

it("localizes gallery bytes and safe failure reasons without treating missing images as empty", () => {
  const onRetryMissing = vi.fn();
  render(
    <ReleaseCoverEditorView
      {...editor({
        locale: "ru",
        candidates: candidates({
          status: "loaded",
          gallery: {
            status: "partial",
            missing: [
              {
                id: "1",
                number: 1,
                status: "exhausted",
                savedBytes: 1024,
                totalBytes: 2048,
                reason: "request_limit",
              },
              {
                id: "2",
                number: 2,
                status: "exhausted",
                savedBytes: 50,
                reason: "unexpected private upstream URL",
              },
              {
                id: "3",
                number: 3,
                status: "pending",
                savedBytes: 40,
                reason: "claim_expired",
              },
            ],
            onRetryMissing,
          },
        }),
      })}
    />,
  );
  expect(
    screen.getByText("Не все изображения готовы для выбора."),
  ).toBeVisible();
  expect(screen.queryByText(/не найдено обложек/)).toBeNull();
  expect(
    screen.getByText(/Попытки загрузки исчерпаны.*1\s024 из 2\s048/),
  ).toBeVisible();
  expect(screen.getByText(/Загрузка остановилась.*Сохранено 50/)).toBeVisible();
  expect(screen.queryByText(/unexpected private upstream URL/)).toBeNull();
  expect(
    screen.getByText(
      /Ожидает загрузки.*Истекло время ожидания загрузки.*Сохранено 40/,
    ),
  ).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Докачать недостающее" }));
  expect(onRetryMissing).toHaveBeenCalledTimes(1);
});

it("shows a progress read error instead of empty without blocking the picker or upload", () => {
  const onRetry = vi.fn();
  const model = candidates({
    status: "loaded",
    items: [
      {
        id: "front",
        front: true,
        back: false,
        types: [],
        comment: "",
        thumbnailSrc: "/api/cover/front.jpg",
      },
    ],
    onRetry,
    gallery: { status: "loading", missing: [], readFailed: true },
  });
  render(<ReleaseCoverEditorView {...editor({ candidates: model })} />);
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Couldn’t check artwork downloads.",
  );
  expect(
    screen.getByRole("button", { name: "Select artwork: Front" }),
  ).toBeEnabled();
  expect(screen.getByLabelText("Choose PNG or JPEG")).toBeEnabled();
  expect(
    screen.queryByRole("button", { name: "Download missing artwork" }),
  ).toBeNull();
  fireEvent.click(
    screen.getByRole("button", { name: "Check download status" }),
  );
  expect(onRetry).toHaveBeenCalledTimes(1);
});

it("keeps the file choice local and revokes its preview when discarded", () => {
  const create = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:cover");
  const revoke = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
  const file = new File(["cover"], "cover.png", { type: "image/png" });
  const stageUpload = vi.fn();
  const props = editor({ stageUpload });
  const { rerender } = render(<ReleaseCoverEditorView {...props} />);
  try {
    const upload = screen.getByRole("button", { name: /upload/i });
    expect(upload).toBeDisabled();
    fireEvent.change(screen.getByLabelText(/PNG/i), {
      target: { files: [file] },
    });
    expect(stageUpload).not.toHaveBeenCalled();
    expect(upload).toBeEnabled();
    fireEvent.click(upload);
    expect(stageUpload).toHaveBeenCalledExactlyOnceWith(file);
    expect(upload).toBeDisabled();
    rerender(<ReleaseCoverEditorView {...props} pending={{ file }} />);
    expect(create).toHaveBeenCalledWith(file);
    expect(screen.getByRole("img", { name: /pending/i })).toHaveAttribute(
      "src",
      "blob:cover",
    );
    rerender(<ReleaseCoverEditorView {...props} />);
    expect(revoke).toHaveBeenCalledWith("blob:cover");
  } finally {
    create.mockRestore();
    revoke.mockRestore();
  }
});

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
