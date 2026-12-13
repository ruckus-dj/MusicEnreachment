import { render, screen, within } from "@testing-library/react";
import { expect, it } from "vitest";
import { OperationsPipelinePanel } from "../../../ui/features/operations/OperationsPipelinePanel";
import type { OperationsPipelineSnapshot } from "../../../ui/features/operations/pipelineSnapshot";

const operationId = "0b6e4a11-6f7d-4a2c-9f3e-8d1c5b7a2201";

const snapshot: OperationsPipelineSnapshot = {
  status: "ready",
  pools: [
    {
      name: "source-scan",
      busy: 1,
      limit: 1,
      ready: 2,
      running: [{ kind: "scan_source", operationId }],
    },
    {
      name: "provider-musicbrainz",
      busy: 1,
      limit: 1,
      ready: 0,
      running: [
        {
          kind: "provider_release_lookup",
          operationId: "6a3c8e15-5d2b-4a97-9c04-7f1e6b2d8806",
          providerState: "waiting_http_slot",
        },
      ],
    },
  ],
  subprocesses: { busy: 2, limit: 4 },
  runs: [
    {
      scanId: "5f1c2b7a-9d34-4c8e-8f0a-6b2d1e3c4a55",
      attempt: 2,
      target: "Inbox",
      stages: [
        { name: "analysis", pending: 18, errors: 0, manual: 0 },
        { name: "matching", pending: 5, errors: 1, manual: 1 },
      ],
    },
  ],
};

it("keeps list loading and error roles out of the background summary", () => {
  const { container, rerender } = render(
    <OperationsPipelinePanel locale="en" pipeline={{ status: "loading" }} />,
  );
  const region = screen.getByRole("region", {
    name: "Background pipeline",
  });
  expect(region).toHaveAttribute("aria-busy", "true");
  expect(within(region).getByText("Loading pipeline state…")).toBeVisible();
  expect(container.querySelector('[role="status"]')).toBeNull();
  expect(container.querySelector('[role="alert"]')).toBeNull();

  rerender(
    <OperationsPipelinePanel locale="en" pipeline={{ status: "error" }} />,
  );
  expect(
    within(region).getByText("Could not load pipeline state."),
  ).toBeVisible();
  expect(container.querySelector('[role="status"]')).toBeNull();
  expect(container.querySelector('[role="alert"]')).toBeNull();
});

it("reports pool capacity, provider steps, subprocesses and identifiable runs", () => {
  render(<OperationsPipelinePanel locale="en" pipeline={snapshot} />);
  const region = screen.getByRole("region", {
    name: "Background pipeline",
  });
  const queues = within(region).getByRole("table", { name: "Queues" });
  const scanPool = within(queues).getAllByText("Source scan")[0].closest("tr");
  if (!scanPool) throw new Error("Missing source scan pool");
  expect(scanPool).toHaveTextContent("1 / 1 busy");
  expect(scanPool).toHaveTextContent("2 ready");
  expect(scanPool).toHaveTextContent(`Operation ${operationId}`);

  expect(region).toHaveTextContent("Waiting for an HTTP slot");
  expect(region).toHaveTextContent("2 / 4 in use");
  const runs = within(region).getByRole("list", { name: "Scan runs" });
  expect(runs).toHaveTextContent("Attempt 2");
  expect(runs).toHaveTextContent("18 pending");
  expect(runs).toHaveTextContent("1 error");
  expect(runs).toHaveTextContent("1 manual");
  expect(runs).toHaveTextContent("In progress");
});

it("shows detached retries and failures outside the running queue", () => {
  const at = "2026-11-30T19:44:00Z";
  render(
    <OperationsPipelinePanel
      locale="en"
      pipeline={{
        ...snapshot,
        scheduledRetries: [
          {
            id: 8,
            kind: "library_edition_artwork_v1",
            riverAttempt: 2,
            deliveryReason: "http_status",
            deliveryHTTPStatus: 503,
            at,
          },
        ],
        recentDeliveryFailures: [
          {
            id: 5,
            kind: "library_artist_photo_v1",
            riverAttempt: 5,
            deliveryReason: "untrusted-string",
            at,
          },
        ],
      }}
    />,
  );
  const retries = screen.getByText("Scheduled retries (1)").closest("details");
  expect(retries).toHaveTextContent("Edition artwork");
  expect(retries).toHaveTextContent("River attempt 2");
  expect(retries).toHaveTextContent("Provider returned HTTP 503");
  expect(retries?.querySelector("time")).toHaveAttribute("datetime", at);
  const failures = screen
    .getByText("Recent background failures (1)")
    .closest("details");
  expect(failures).toHaveTextContent("Artist photo");
  expect(failures).toHaveTextContent("River attempt 5");
  expect(failures).toHaveTextContent("Reason not established");
  expect(failures).not.toHaveTextContent("untrusted-string");
  expect(screen.getByRole("table", { name: "Queues" })).not.toHaveTextContent(
    "HTTP 503",
  );
});

it("keeps claims awaiting settlement distinct from the worker limit", () => {
  render(
    <OperationsPipelinePanel
      locale="en"
      pipeline={{
        status: "ready",
        pools: [
          { name: "matching-local", busy: 5, limit: 4, ready: 2, running: [] },
        ],
      }}
    />,
  );
  const row = screen.getByRole("row", { name: /^Local matching/ });
  expect(row).toHaveTextContent("5 claimed · limit 4");
  expect(row).toHaveTextContent("2 ready");
});

it("groups repeat deliveries that have no operation identity", () => {
  render(
    <OperationsPipelinePanel
      locale="en"
      pipeline={{
        status: "ready",
        pools: [
          {
            name: "source_analysis",
            busy: 3,
            limit: 4,
            ready: 0,
            running: [
              { kind: "analyze_source" },
              { kind: "analyze_source" },
              { kind: "analyze_source", operationId },
            ],
          },
        ],
      }}
    />,
  );
  const queue = screen.getByRole("table", { name: "Queues" });
  expect(queue).toHaveTextContent("3 / 4 busy");
  expect(queue).toHaveTextContent("2 running");
  expect(within(queue).getAllByText("Source analysis")).toHaveLength(3);
  expect(queue).toHaveTextContent(`Operation ${operationId}`);
});

it("uses Russian product copy for headings, waits and runs", () => {
  render(<OperationsPipelinePanel locale="ru" pipeline={snapshot} />);
  const region = screen.getByRole("region", { name: "Фоновая обработка" });
  expect(within(region).getByText("Очереди")).toBeVisible();
  expect(within(region).getByText("Тяжёлые подпроцессы")).toBeVisible();
  expect(within(region).getByText("2 / 4 используется")).toBeVisible();
  expect(within(region).getByText("Ожидание слота HTTP")).toBeVisible();
  expect(within(region).getByText("Прогоны сканирования")).toBeVisible();
  expect(within(region).getByText("Выполняется")).toBeVisible();
  expect(within(region).getByText("18 в ожидании")).toBeVisible();
});

it("shows a cover failure next to Publication and links to the affected edition", () => {
  render(
    <OperationsPipelinePanel
      locale="ru"
      pipeline={{
        status: "ready",
        runs: [
          {
            scanId: "scan",
            attempt: 1,
            stages: [
              {
                name: "publication",
                pending: 0,
                errors: 11,
                manual: 0,
                artworkFailures: [
                  {
                    reason: "automatic_album_cover_unavailable",
                    releaseId: operationId,
                  },
                ],
                artworkFailuresTruncated: true,
              },
            ],
          },
        ],
      }}
    />,
  );
  expect(
    screen.getByText(
      "Не удалось подготовить обложку альбома для автоматической публикации.",
    ),
  ).toBeVisible();
  expect(
    screen.getByText("Обновите обложку и опубликуйте релиз вручную."),
  ).toBeVisible();
  expect(
    screen.getByRole("link", { name: "Открыть релиз 0b6e4a11…" }),
  ).toHaveAttribute("href", `#/library/releases/${operationId}`);
  expect(
    screen.getByText("Не удалось подготовить обложки и для других релизов."),
  ).toBeVisible();
});

it("only shows contract queues, including furnished provider limits", () => {
  render(
    <OperationsPipelinePanel
      locale="en"
      pipeline={{
        status: "ready",
        pools: [
          { name: "provider-lrclib", busy: 1, limit: 1, ready: 2, running: [] },
          {
            name: "provider-cover-art-archive",
            busy: 0,
            limit: 1,
            ready: 0,
            running: [],
          },
          {
            name: "pipeline-dispatch",
            busy: 0,
            limit: 99,
            ready: 0,
            running: [],
          },
          {
            name: "unknown-technical",
            busy: 0,
            limit: 99,
            ready: 0,
            running: [],
          },
        ],
      }}
    />,
  );
  const table = screen.getByRole("table", { name: "Queues" });
  expect(table).toHaveTextContent("LRCLIB requests");
  expect(table).toHaveTextContent("1 / 1 busy");
  expect(table).toHaveTextContent("Cover Art Archive requests");
  expect(table).not.toHaveTextContent("pipeline-dispatch");
  expect(table).not.toHaveTextContent("unknown-technical");
});
