import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { afterEach, beforeEach, expect, it, onTestFinished, vi } from "vitest";
import { subscribeToOperation } from "../../api/client/operations";
import type { ManualReleaseSelectionBody } from "../../api/generated/client.schemas";
import { I18nProvider, useI18n } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import { ManualReleasePreparationOutlet } from "../../ui/features/matching/ManualReleasePreparationOutlet";
import { useManualReleasePicker } from "./ManualReleasePicker";

const { unsubscribe } = vi.hoisted(() => ({ unsubscribe: vi.fn() }));

vi.mock("../../api/client/operations", () => ({
  subscribeToOperation: vi.fn(
    (operationId: string) => () => unsubscribe(operationId),
  ),
}));

const releaseMBID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const officialURL = `https://musicbrainz.org/release/${releaseMBID}`;

function LocaleToggle() {
  const { locale, setPreference } = useI18n();
  return (
    <button
      type="button"
      onClick={() => setPreference(locale === "ru" ? "en" : "ru")}
    >
      Switch locale
    </button>
  );
}

function PreparationMount(props: Parameters<typeof useManualReleasePicker>[0]) {
  const { locale } = useI18n();
  const model = useManualReleasePicker(props);
  return <ManualReleasePreparationOutlet locale={locale} source={model} />;
}

function renderPicker(onPrepared = vi.fn()) {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <LocaleToggle />
        <PreparationMount
          groupId="group-1"
          groupRevision="revision-1"
          evaluationRevision="evaluation-1"
          onPrepared={onPrepared}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );
  return { onPrepared, queryClient };
}

async function prepareRelease(value?: string) {
  if (value) {
    const input = screen.getByRole("textbox", {
      name: "Release MBID or official URL",
    });
    await waitFor(() => expect(input).toBeEnabled());
    fireEvent.change(input, { target: { value } });
  }
  const button = screen.getByRole("button", { name: "Prepare release" });
  await waitFor(() => expect(button).toBeEnabled());
  fireEvent.click(button);
}

beforeEach(() => {
  server.use(
    http.get("/api/settings/catalogs", () =>
      HttpResponse.json([{ code: "musicbrainz", enabled: true, priority: 10 }]),
    ),
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.mocked(subscribeToOperation).mockClear();
  unsubscribe.mockClear();
});

it("prepares an explicitly entered release and reports only its canonical MBID", async () => {
  const bodies: ManualReleaseSelectionBody[] = [];
  const operationReads: string[] = [];
  server.use(
    http.post(
      "/api/incoming-groups/group-1/matching/manual-release",
      async ({ request }) => {
        bodies.push((await request.json()) as ManualReleaseSelectionBody);
        return HttpResponse.json(
          { operation_id: "operation-1", release_id: releaseMBID },
          { status: 202 },
        );
      },
    ),
    http.get("/api/operations/:operationId", ({ params }) => {
      operationReads.push(String(params.operationId));
      return HttpResponse.json({
        id: params.operationId,
        kind: "provider_fetch",
        state: "succeeded",
        stage: "complete",
        bytes_completed: 0,
        created_at: "2026-11-14T00:00:00Z",
        updated_at: "2026-11-14T00:00:01Z",
      });
    }),
  );
  const { onPrepared, queryClient } = renderPicker();

  await prepareRelease(officialURL);
  await screen.findByText("Release prepared.");

  expect(onPrepared).toHaveBeenCalledWith(releaseMBID);
  expect(bodies).toHaveLength(1);
  expect(bodies[0]).toMatchObject({
    expected_group_revision: "revision-1",
    expected_evaluation_revision: "evaluation-1",
    selected_release: officialURL,
  });
  expect(bodies[0].request_id).toEqual(expect.any(String));
  expect(operationReads).toEqual(["operation-1"]);
  expect(vi.mocked(subscribeToOperation)).toHaveBeenCalledTimes(1);
  expect(unsubscribe).toHaveBeenCalledTimes(1);

  fireEvent.click(screen.getByRole("button", { name: "Switch locale" }));
  expect(
    await screen.findByRole("heading", {
      name: "Выбрать издание по MBID или ссылке",
    }),
  ).toBeInTheDocument();
  expect(
    screen.getByRole("textbox", {
      name: "MBID или официальная ссылка на издание",
    }),
  ).toHaveValue(officialURL);
  expect(
    screen.getByRole("button", { name: "Подготовить издание" }),
  ).toBeInTheDocument();
  expect(screen.getByText("Издание подготовлено.")).toBeInTheDocument();
  expect(bodies).toHaveLength(1);
  expect(operationReads).toEqual(["operation-1"]);

  queryClient.clear();
});

it("retains the admitted request for retry and falls back to safe operation errors", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  const bodies: ManualReleaseSelectionBody[] = [];
  let starts = 0;
  server.use(
    http.post(
      "/api/incoming-groups/group-1/matching/manual-release",
      async ({ request }) => {
        starts += 1;
        bodies.push((await request.json()) as ManualReleaseSelectionBody);
        if (starts === 1)
          return HttpResponse.json(
            { title: "Service Unavailable" },
            { status: 503 },
          );
        return HttpResponse.json(
          { operation_id: "operation-2", release_id: releaseMBID },
          { status: 202 },
        );
      },
    ),
    http.get("/api/operations/operation-2", () =>
      HttpResponse.json({
        id: "operation-2",
        kind: "provider_fetch",
        state: "failed",
        stage: "complete",
        bytes_completed: 0,
        safe_error: "MusicBrainz release was not found.",
        created_at: "2026-11-14T00:00:00Z",
        updated_at: "2026-11-14T00:00:01Z",
      }),
    ),
  );
  const { onPrepared, queryClient } = renderPicker();

  await prepareRelease(releaseMBID);
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Could not prepare the release (HTTP 503).",
  );

  await prepareRelease();
  expect(
    await screen.findByText("MusicBrainz release was not found."),
  ).toBeInTheDocument();
  expect(starts).toBe(2);
  expect(bodies[0].request_id).toMatch(
    /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
  );
  expect(bodies[0].request_id).toBe(bodies[1].request_id);
  expect(bodies[1].selected_release).toBe(releaseMBID);
  expect(onPrepared).not.toHaveBeenCalled();
  expect(screen.queryByText("Release prepared.")).toBeNull();

  queryClient.clear();
});

it("does not identify an uncertain URL by its final segment", async () => {
  const otherMBID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
  const bodies: ManualReleaseSelectionBody[] = [];
  let starts = 0;
  server.use(
    http.post(
      "/api/incoming-groups/group-1/matching/manual-release",
      async ({ request }) => {
        starts += 1;
        bodies.push((await request.json()) as ManualReleaseSelectionBody);
        if (starts === 1)
          return HttpResponse.json(
            { title: "Service Unavailable" },
            { status: 503 },
          );
        return HttpResponse.json(
          { operation_id: "operation-2", release_id: otherMBID },
          { status: 202 },
        );
      },
    ),
    http.get("/api/operations/operation-2", () =>
      HttpResponse.json({
        id: "operation-2",
        kind: "provider_fetch",
        state: "succeeded",
        stage: "complete",
        bytes_completed: 0,
        created_at: "2026-11-14T00:00:00Z",
        updated_at: "2026-11-14T00:00:01Z",
      }),
    ),
  );
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const onPrepared = vi.fn();
  const { rerender } = render(
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <PreparationMount
          groupId="group-1"
          groupRevision="revision-1"
          evaluationRevision="evaluation-1"
          searchRelease={`https://foreign.invalid/release/${otherMBID}`}
          onPrepared={onPrepared}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await prepareRelease();
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Could not prepare the release (HTTP 503).",
  );

  rerender(
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <PreparationMount
          groupId="group-1"
          groupRevision="revision-1"
          evaluationRevision="evaluation-1"
          searchRelease={otherMBID}
          onPrepared={onPrepared}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );
  await waitFor(() =>
    expect(
      screen.getByRole("textbox", { name: "Release MBID or official URL" }),
    ).toHaveValue(otherMBID),
  );

  await prepareRelease();
  await screen.findByText("Release prepared.");

  expect(onPrepared).toHaveBeenCalledWith(otherMBID);
  expect(bodies).toHaveLength(2);
  expect(bodies[1].selected_release).toBe(otherMBID);
  expect(bodies[1].request_id).not.toBe(bodies[0].request_id);

  queryClient.clear();
});

it("keeps an in-flight result from the previous selection off the new input", async () => {
  const otherMBID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
  const bodies: ManualReleaseSelectionBody[] = [];
  let starts = 0;
  let releaseRead = () => {};
  const readGate = new Promise<void>((resolve) => {
    releaseRead = resolve;
  });
  server.use(
    http.post(
      "/api/incoming-groups/group-1/matching/manual-release",
      async ({ request }) => {
        starts += 1;
        bodies.push((await request.json()) as ManualReleaseSelectionBody);
        return HttpResponse.json(
          {
            operation_id: starts === 1 ? "operation-3" : "operation-4",
            release_id: starts === 1 ? releaseMBID : otherMBID,
          },
          { status: 202 },
        );
      },
    ),
    http.get("/api/operations/operation-3", async () => {
      await readGate;
      return HttpResponse.json({
        id: "operation-3",
        kind: "provider_fetch",
        state: "succeeded",
        stage: "complete",
        bytes_completed: 0,
        created_at: "2026-11-14T00:00:00Z",
        updated_at: "2026-11-14T00:00:01Z",
      });
    }),
    http.get("/api/operations/operation-4", () =>
      HttpResponse.json({
        id: "operation-4",
        kind: "provider_fetch",
        state: "succeeded",
        stage: "complete",
        bytes_completed: 0,
        created_at: "2026-11-14T00:00:02Z",
        updated_at: "2026-11-14T00:00:03Z",
      }),
    ),
  );
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const onPrepared = vi.fn();
  const props = {
    groupId: "group-1",
    groupRevision: "revision-1",
    evaluationRevision: "evaluation-1",
    onPrepared,
  };
  const { rerender } = render(
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <PreparationMount {...props} searchRelease={officialURL} />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await prepareRelease();
  expect(await screen.findByText("Preparing release…")).toBeInTheDocument();

  rerender(
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <PreparationMount {...props} searchRelease={otherMBID} />
      </QueryClientProvider>
    </I18nProvider>,
  );
  await waitFor(() =>
    expect(
      screen.getByRole("textbox", { name: "Release MBID or official URL" }),
    ).toHaveValue(otherMBID),
  );

  releaseRead();
  await waitFor(() =>
    expect(screen.queryByText("Preparing release…")).toBeNull(),
  );
  expect(screen.queryByText("Release prepared.")).toBeNull();
  expect(onPrepared).not.toHaveBeenCalled();

  await waitFor(() => expect(unsubscribe).toHaveBeenCalledWith("operation-3"));
  await prepareRelease();
  await screen.findByText("Release prepared.");

  expect(onPrepared).toHaveBeenCalledWith(otherMBID);
  expect(bodies).toHaveLength(2);

  await waitFor(() => expect(unsubscribe).toHaveBeenCalledWith("operation-4"));
  queryClient.clear();
});

it("prefills the explicit selection from the release search without preparing it", async () => {
  const request = vi.spyOn(globalThis, "fetch");
  onTestFinished(() => {
    request.mockRestore();
  });
  const onPrepared = vi.fn();
  server.use(
    http.post("/api/incoming-groups/prefill/matching/manual-release", () => {
      return HttpResponse.json(
        { operation_id: "prefill-operation", release_id: releaseMBID },
        { status: 202 },
      );
    }),
  );
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "en");
  vi.stubGlobal("localStorage", storage);
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <I18nProvider>
      <QueryClientProvider client={queryClient}>
        <PreparationMount
          groupId="prefill"
          groupRevision="revision-1"
          searchRelease={releaseMBID}
          onPrepared={onPrepared}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await waitFor(() =>
    expect(
      screen.getByRole("textbox", { name: "Release MBID or official URL" }),
    ).toHaveValue(releaseMBID),
  );
  expect(request).not.toHaveBeenCalledWith(
    "/api/incoming-groups/prefill/matching/manual-release",
    expect.objectContaining({ method: "POST" }),
  );
  expect(onPrepared).not.toHaveBeenCalled();
  expect(
    vi.mocked(subscribeToOperation).mock.calls.map(([id]) => id),
  ).not.toContain("prefill-operation");

  queryClient.clear();
});
