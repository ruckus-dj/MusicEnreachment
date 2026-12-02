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
      name: "provider-musicbrainz-public",
      busy: 1,
      limit: 1,
      ready: 0,
      running: [
        {
          kind: "provider_release_lookup",
          operationId: "6a3c8e15-5d2b-4a97-9c04-7f1e6b2d8806",
          providerState: "waiting_limit",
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

it("reports pool capacity, provider waits, subprocesses and identifiable runs", () => {
  render(<OperationsPipelinePanel locale="en" pipeline={snapshot} />);
  const region = screen.getByRole("region", {
    name: "Background pipeline",
  });
  const queues = within(region).getByRole("list", { name: "Queues" });
  const scanPool = within(queues).getAllByText("Source scan")[0].closest("li");
  if (!scanPool) throw new Error("Missing source scan pool");
  expect(scanPool).toHaveTextContent("1 / 1 busy");
  expect(scanPool).toHaveTextContent("2 ready");
  expect(scanPool).toHaveTextContent(`Operation ${operationId}`);

  expect(region).toHaveTextContent("Waiting for limit");
  expect(region).toHaveTextContent("2 / 4 in use");
  const runs = within(region).getByRole("list", { name: "Scan runs" });
  expect(runs).toHaveTextContent("Attempt 2");
  expect(runs).toHaveTextContent("18 pending");
  expect(runs).toHaveTextContent("1 error");
  expect(runs).toHaveTextContent("1 manual");
  expect(runs).toHaveTextContent("In progress");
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
  const queue = screen.getByRole("list", { name: "Queues" });
  expect(queue).toHaveTextContent("3 running");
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
  expect(within(region).getByText("Ожидает лимита")).toBeVisible();
  expect(within(region).getByText("Прогоны сканирования")).toBeVisible();
  expect(within(region).getByText("Выполняется")).toBeVisible();
  expect(within(region).getByText("18 в ожидании")).toBeVisible();
});
