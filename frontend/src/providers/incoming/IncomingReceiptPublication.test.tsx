import "@testing-library/jest-dom/vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type {
  LibraryFirstPublicationPreviewResponse,
  OperationResponse,
} from "../../api/generated/client.schemas";
import { I18nProvider } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { MatchingReceiptPublicationOutlet } from "../../ui/features/matching/MatchingReceiptPublicationOutlet";

const api = vi.hoisted(() => ({
  getLibraryFirstPublicationPreview: vi.fn(),
  startLibraryFirstPublication: vi.fn(),
  getOperation: vi.fn(),
  getListCurrentOperationsQueryKey: vi.fn(() => ["current-operations"]),
}));

vi.mock("../../api/generated/client", () => api);

import {
  type IncomingReceiptPublicationPosition,
  incomingReceiptPublicationSource,
} from "./IncomingReceiptPublication";

const releaseId = "release-1";
const waitingPositionId = "position-waiting";
const publishedPositionId = "position-published";

const waitingReceipt = {
  kind: "manual" as const,
  requestId: "request-waiting",
  trackSourceId: "11111111-1111-4111-8111-111111111111",
  mediaVariantId: "22222222-2222-4222-8222-222222222222",
};

const publishedReceipt = {
  kind: waitingReceipt.kind,
  requestId: waitingReceipt.requestId,
  trackSourceId: "33333333-3333-4333-8333-333333333333",
  mediaVariantId: "44444444-4444-4444-8444-444444444444",
};

const positions: readonly IncomingReceiptPublicationPosition[] = [
  {
    id: waitingPositionId,
    label: "1. Waiting",
    sources: [
      { id: "source-waiting", label: "01.flac", receipt: waitingReceipt },
    ],
  },
  {
    id: publishedPositionId,
    label: "2. Published",
    sources: [
      { id: "source-published", label: "02.flac", receipt: publishedReceipt },
    ],
  },
];

function previewFor(
  positionId: string,
  receipt: { mediaVariantId: string },
): LibraryFirstPublicationPreviewResponse {
  const selectedSource = {
    audio_stream_count: 1,
    codec: "FLAC",
    language: "",
    location_id: `location-${positionId}`,
    media_variant_id: receipt.mediaVariantId,
    requires_explicit_stream_selection: false,
    root_id: "root-1",
    stream_index: 0,
    title: "Track",
    unsupported_audio_stream_count: 0,
  };
  return {
    release_id: releaseId,
    position_id: positionId,
    mode: "ordinary",
    epoch: `epoch-${positionId}`,
    context_digest: `${positionId}-digest`,
    native_status: "checked",
    metadata_revisions: {},
    blockers: [],
    warnings: [],
    desired_tags: {},
    selected_source: selectedSource,
    source_candidates: [selectedSource],
    transform: {
      action: "copy",
      bitrate: 0,
      extension: "flac",
      output_container: "flac",
    },
    resolved_path_components: ["Artist", "Release", "01 - Track.flac"],
  } as LibraryFirstPublicationPreviewResponse;
}

const queuedPublication: OperationResponse = {
  id: "operation-published",
  kind: "publish_track_v1",
  state: "queued",
  stage: "queued",
  bytes_completed: 0,
  created_at: "2026-12-02T12:00:00Z",
  updated_at: "2026-12-02T12:00:00Z",
};

const succeededPublication: OperationResponse = {
  ...queuedPublication,
  state: "succeeded",
  stage: "succeeded",
  updated_at: "2026-12-02T12:00:01Z",
};

function harness(
  receiptPositions: readonly IncomingReceiptPublicationPosition[] = positions,
  queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  }),
  open = true,
) {
  return (
    <QueryClientProvider client={queryClient}>
      <I18nProvider>
        {open && (
          <MatchingReceiptPublicationOutlet
            source={incomingReceiptPublicationSource({
              locale: "ru",
              releaseId,
              positions: receiptPositions,
            })}
            locale="ru"
            releaseTitle="Release"
            onBack={() => {}}
          />
        )}
      </I18nProvider>
    </QueryClientProvider>
  );
}

function publicationRequests(positionId: string) {
  return api.startLibraryFirstPublication.mock.calls.filter(
    ([, requestedPosition]) => requestedPosition === positionId,
  );
}

beforeEach(() => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  vi.stubGlobal(
    "EventSource",
    class extends EventTarget {
      close = vi.fn();
    },
  );
});

it("admits only an included position with its explicitly selected matching proof", async () => {
  const alternative = {
    ...waitingReceipt,
    trackSourceId: publishedReceipt.trackSourceId,
    mediaVariantId: publishedReceipt.mediaVariantId,
  };
  const scopedPositions = [
    {
      ...positions[0],
      sources: [
        ...positions[0].sources,
        { id: "alternate", label: "alternate.flac", receipt: alternative },
      ],
    },
    positions[1],
  ];
  api.getLibraryFirstPublicationPreview.mockImplementation(
    async (_releaseId: string, positionId: string) => ({
      status: 200,
      data: previewFor(positionId, alternative),
    }),
  );
  api.startLibraryFirstPublication.mockResolvedValue({
    status: 202,
    data: { publication: queuedPublication },
  });
  api.getOperation.mockResolvedValue({
    status: 200,
    data: queuedPublication,
  });
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const { rerender } = render(harness(scopedPositions, queryClient));
  const confirm = screen.getByRole("button", {
    name: "Опубликовать готовые позиции",
  });
  const exclude = screen.getByRole("checkbox", {
    name: "Включить позицию: 2. Published",
  });
  fireEvent.click(exclude);
  expect(confirm).toBeDisabled();
  expect(
    api.getLibraryFirstPublicationPreview.mock.calls.some(
      ([, position]) => position === waitingPositionId,
    ),
  ).toBe(false);

  fireEvent.click(await screen.findByRole("radio", { name: "alternate.flac" }));
  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(screen.getByRole("radio", { name: "Файл не выбран" }));
  expect(confirm).toBeDisabled();
  fireEvent.click(screen.getByRole("radio", { name: "alternate.flac" }));
  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(confirm);

  await waitFor(() =>
    expect(api.startLibraryFirstPublication).toHaveBeenCalledExactlyOnceWith(
      releaseId,
      waitingPositionId,
      expect.objectContaining({
        receipt: {
          kind: alternative.kind,
          request_id: alternative.requestId,
          track_source_id: alternative.trackSourceId,
        },
        media_variant_id: alternative.mediaVariantId,
      }),
    ),
  );
  expect(screen.getByRole("radio", { name: "alternate.flac" })).toBeDisabled();
  expect(
    screen.getByRole("checkbox", { name: "Включить позицию: 1. Waiting" }),
  ).toBeDisabled();
  rerender(harness(scopedPositions, queryClient, false));
  rerender(harness(scopedPositions, queryClient));
  const frozen = await screen.findByRole("radio", { name: "alternate.flac" });
  expect(frozen).toBeChecked();
  expect(frozen).toBeDisabled();
  expect(api.startLibraryFirstPublication).toHaveBeenCalledTimes(1);
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

it("keeps an actual publication in the batch outcome when a preparing position is retried", async () => {
  api.getLibraryFirstPublicationPreview.mockImplementation(
    async (_releaseId: string, positionId: string) => ({
      status: 200,
      data:
        positionId === waitingPositionId
          ? previewFor(waitingPositionId, waitingReceipt)
          : previewFor(publishedPositionId, publishedReceipt),
    }),
  );
  let waitingRequests = 0;
  api.startLibraryFirstPublication.mockImplementation(
    async (_releaseId: string, positionId: string) => {
      if (positionId !== waitingPositionId) {
        return { status: 202, data: { publication: queuedPublication } };
      }
      waitingRequests += 1;
      return {
        status: 202,
        data: {
          preparation: {
            kind: "artwork",
            state: waitingRequests === 1 ? "pending" : "ready",
          },
        },
      };
    },
  );
  api.getOperation.mockResolvedValue({
    status: 200,
    data: succeededPublication,
  });

  render(harness());

  const confirm = await screen.findByRole("button", {
    name: "Опубликовать готовые позиции",
  });
  await waitFor(() => expect(confirm).toBeEnabled());

  fireEvent.click(confirm);

  // The preparation-only response is not an admission, so its row is reported
  // as an unresolved issue while the queued publication still counts once it
  // succeeds.
  const outcome = () =>
    screen.getByRole("status", { name: "Результаты публикации" });
  await waitFor(() =>
    expect(outcome()).toHaveTextContent(
      /Позиций к публикации: 2\.\s*Опубликовано позиций: 1\./,
    ),
  );
  expect(outcome()).not.toHaveTextContent("Не опубликовано:");
  const unresolved = within(outcome()).getByRole("list", {
    name: "Позиции без подтверждённого результата",
  });
  expect(unresolved).toHaveTextContent(
    "1. Waiting: Данные для публикации ещё готовятся. Попробуйте чуть позже.",
  );
  expect(unresolved).not.toHaveTextContent("2. Published");
  expect(publicationRequests(waitingPositionId)).toHaveLength(1);
  expect(publicationRequests(publishedPositionId)).toHaveLength(1);

  // Retrying only the still-waiting position must not replace the batch with
  // that single row or clear the success it already recorded.
  await waitFor(() => expect(confirm).toBeEnabled());
  fireEvent.click(confirm);

  await waitFor(() =>
    expect(publicationRequests(waitingPositionId)).toHaveLength(2),
  );
  await waitFor(() => {
    expect(
      within(outcome()).getByRole("list", {
        name: "Позиции без подтверждённого результата",
      }),
    ).toHaveTextContent(
      "1. Waiting: Предпросмотр устарел; подготовьте его заново.",
    );
    expect(outcome()).toHaveTextContent(
      /Позиций к публикации: 2\.\s*Опубликовано позиций: 1\./,
    );
  });
  expect(outcome()).not.toHaveTextContent("Не опубликовано:");
  expect(publicationRequests(publishedPositionId)).toHaveLength(1);
});
