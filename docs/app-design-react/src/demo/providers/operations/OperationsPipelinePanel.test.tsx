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
  expect(runs).toHaveTextContent("Recorded pending: 18");
  expect(runs).toHaveTextContent("Recorded errors: 1");
  expect(runs).toHaveTextContent("Recorded manual decisions: 1");
  expect(runs).toHaveTextContent("Automatic completion not confirmed");
});

const zeroWorkload = {
  active: 0,
  ready: 0,
  waitingDependency: 0,
  delayed: 0,
  blocked: 0,
  failed: 0,
};

it("shows an automatic finish without inventing a file generation or marking manual review active", () => {
  const completedAt = "2026-12-08T14:15:00+02:00";
  render(
    <OperationsPipelinePanel
      locale="ru"
      pipeline={{
        status: "ready",
        runs: [
          {
            scanId: "settled-scan",
            attempt: 1,
            automaticCompletedAt: completedAt,
            stages: [
              {
                name: "matching",
                pending: 0,
                errors: 0,
                currentErrors: 0,
                manual: 2,
                currentManual: 1,
                workload: zeroWorkload,
              },
            ],
          },
        ],
      }}
    />,
  );
  const runs = within(
    screen.getByRole("list", { name: "Прогоны сканирования" }),
  );
  expect(runs.getByText(/Автоматическая обработка завершена/)).toBeVisible();
  expect(runs.getByText(/12:15:00 UTC/)).toHaveAttribute(
    "dateTime",
    completedAt,
  );
  expect(runs.getByText("Нерешённых ошибок: 0")).toBeVisible();
  expect(runs.getByText("Требуется ручных решений: 1")).toBeVisible();
  expect(runs.getByText("0 в работе")).toBeVisible();
  expect(runs.queryByText(/нового поколения файлов/)).toBeNull();
});

const workloadFixture: OperationsPipelineSnapshot = {
  ...snapshot,
  runs: [
    {
      scanId: "workload",
      attempt: 1,
      stages: [
        { name: "analysis", pending: 18, errors: 0, manual: 0 },
        {
          name: "scan",
          pending: 12,
          errors: 0,
          manual: 0,
          workload: { ...zeroWorkload, active: 8, partial: true },
        },
        {
          name: "grouping",
          pending: 0,
          errors: 0,
          manual: 0,
          workload: zeroWorkload,
        },
        {
          name: "matching",
          pending: 17,
          errors: 5,
          currentErrors: 5,
          manual: 1,
          currentManual: 1,
          workload: {
            active: 3,
            ready: 4,
            waitingDependency: 7,
            delayed: 2,
            blocked: 6,
            failed: 5,
          },
        },
        {
          name: "publication",
          pending: 0,
          errors: 1,
          currentErrors: 1,
          manual: 0,
          workload: { ...zeroWorkload, active: 6 },
          artworkFailures: [
            {
              reason: "automatic_album_cover_unavailable",
              releaseId: "album-1",
            },
          ],
        },
        {
          name: "dispatch",
          pending: 0,
          errors: 5,
          manual: 0,
          workload: { ...zeroWorkload, failed: 5 },
        },
      ],
    },
  ],
};

it.each([
  {
    locale: "en" as const,
    runs: "Scan runs",
    queue: "Queues",
    stage: "Matching",
    unknownStage: "Analysis",
    zeroStage: "Grouping",
    known: [
      "3 active",
      "4 ready",
      "7 waiting for dependencies",
      "2 delayed",
      "6 blocked",
      "5 failed",
    ],
    zero: [
      "0 active",
      "0 ready",
      "0 waiting for dependencies",
      "0 delayed",
      "0 blocked",
      "0 failed",
    ],
    pending: "Recorded pending: 18",
    supersededPending: "Recorded pending: 17",
    unknown: "Current workload unknown",
    partialStage: "Scan",
    partial: "Partial counts",
    partialActive: "8 active",
    manual: "Manual decisions needed: 1",
    unqualifiedError: "5 errors",
    equalIssueCount: "Unresolved errors: 5",
    publication: "Publication",
    publicationActive: "6 active",
    publicationIssues: "Unresolved errors: 1",
    publicationLink: "Open release album-1",
    historic: "Recorded errors: 5",
  },
  {
    locale: "ru" as const,
    runs: "Прогоны сканирования",
    queue: "Очереди",
    stage: "Сопоставление",
    unknownStage: "Анализ",
    zeroStage: "Группировка",
    known: [
      "3 в работе",
      "4 готово к запуску",
      "7 в ожидании зависимостей",
      "2 отложено",
      "6 заблокировано",
      "5 со сбоем",
    ],
    zero: [
      "0 в работе",
      "0 готово к запуску",
      "0 в ожидании зависимостей",
      "0 отложено",
      "0 заблокировано",
      "0 со сбоем",
    ],
    pending: "В ожидании по журналу: 18",
    supersededPending: "В ожидании по журналу: 17",
    unknown: "Текущая нагрузка неизвестна",
    partialStage: "Сканирование",
    partial: "Неполные данные",
    partialActive: "8 в работе",
    manual: "Требуется ручных решений: 1",
    unqualifiedError: "5 ошибок",
    equalIssueCount: "Нерешённых ошибок: 5",
    publication: "Публикация",
    publicationActive: "6 в работе",
    publicationIssues: "Нерешённых ошибок: 1",
    publicationLink: "Открыть релиз album-1",
    historic: "Ошибок по журналу: 5",
  },
])("separates mixed, zero and unknown stage workloads in $locale", (copy) => {
  render(
    <OperationsPipelinePanel locale={copy.locale} pipeline={workloadFixture} />,
  );
  const runs = within(screen.getByRole("list", { name: copy.runs }));
  const queue = within(screen.getByRole("table", { name: copy.queue }));
  const stage = (label: string) => {
    const row = runs.getByText(label).closest("li");
    if (!row) throw new Error(`Missing stage ${label}`);
    return within(row);
  };
  const mixed = stage(copy.stage);
  const zero = stage(copy.zeroStage);
  const unknown = stage(copy.unknownStage);
  const partial = stage(copy.partialStage);
  const publication = stage(copy.publication);
  for (const label of copy.known) {
    expect(mixed.getByText(label)).toBeVisible();
    expect(queue.queryByText(label)).not.toBeInTheDocument();
  }
  for (const label of copy.zero) {
    expect(zero.getByText(label)).toBeVisible();
    expect(unknown.queryByText(label)).not.toBeInTheDocument();
    expect(partial.queryByText(label)).not.toBeInTheDocument();
  }
  expect(unknown.getByText(copy.pending)).toBeVisible();
  expect(unknown.getByText(copy.unknown)).toBeVisible();
  expect(partial.getByText(copy.partial)).toBeVisible();
  expect(partial.getByText(copy.partialActive)).toBeVisible();
  expect(partial.queryByText(copy.unknown)).not.toBeInTheDocument();
  expect(zero.queryByText(copy.partial)).not.toBeInTheDocument();
  expect(zero.queryByText(copy.unknown)).not.toBeInTheDocument();
  expect(mixed.queryByText(copy.supersededPending)).not.toBeInTheDocument();
  expect(mixed.queryByText(copy.unqualifiedError)).not.toBeInTheDocument();
  expect(mixed.getByText(copy.equalIssueCount)).toBeVisible();
  expect(mixed.getByText(copy.manual)).toBeVisible();
  expect(publication.getByText(copy.publicationActive)).toBeVisible();
  expect(publication.getByText(copy.zero[5])).toBeVisible();
  expect(publication.getByText(copy.publicationIssues)).toBeVisible();
  expect(
    publication.getByRole("link", { name: copy.publicationLink }),
  ).toHaveAttribute("href", "#/library/releases/album-1");
  expect(runs.getByText(copy.historic)).toBeVisible();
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
  expect(
    within(region).getByText(
      "Завершение автоматической обработки не подтверждено",
    ),
  ).toBeVisible();
  expect(within(region).getByText("В ожидании по журналу: 18")).toBeVisible();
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
