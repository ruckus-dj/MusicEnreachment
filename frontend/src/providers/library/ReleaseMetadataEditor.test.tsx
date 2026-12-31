import "@testing-library/jest-dom/vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { type ReactNode, useState } from "react";
import { afterEach, expect, it, vi } from "vitest";
import type { LibraryMetadataGetResponse } from "../../api/generated/client.schemas";
import { I18nProvider } from "../../app/i18n/host";
import { createMemoryStorage } from "../../test/memoryStorage";
import { server } from "../../test/server";
import { LibraryPositionMetadataEditorOutlet } from "../../ui/features/library/metadata/LibraryPositionMetadataEditorOutlet";
import { ReleaseMetadataEditorOutlet } from "../../ui/features/library/metadata/ReleaseMetadataEditorOutlet";
import {
  useReleaseMetadataEditorModel,
  useScopedLibraryMetadataEditorModel,
} from "./ReleaseMetadataEditor";

const releaseId = "release-metadata-editor-test";
const metadata = (
  revision: number,
  scope = "release",
): LibraryMetadataGetResponse => ({
  artist_credit_baseline: [],
  effective_artist_credit: {
    credits: [],
    origin: "release",
    state: "value",
    status: "resolved",
  },
  envelope: {
    scope,
    version: 1,
    desired: {
      title: {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: "Original title",
      },
      release_date: {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: "2020",
      },
      label: {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: ["First label", "Second label"],
      },
      catalog_number: {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: "CAT-1",
      },
    },
  },
  publication_applied: false,
  revision,
});

function metadataWithDuplicateCredits(
  revision: number,
): LibraryMetadataGetResponse {
  const result = metadata(revision);
  return {
    ...result,
    envelope: {
      ...result.envelope,
      desired: {
        ...result.envelope.desired,
        artist_credit: {
          authority: "local",
          provenance: { kind: "manual" },
          state: "value",
          value: [
            {
              artist_id: "123e4567-e89b-42d3-a456-426614174000",
              artist_name: "Same local artist",
              credit_name: "First credit",
              join_phrase: " feat. ",
              role: "performer",
            },
            {
              artist_id: "123e4567-e89b-42d3-a456-426614174000",
              artist_name: "Same local artist",
              credit_name: "Second credit",
              join_phrase: " & ",
              role: "legacy-role-value",
            },
          ],
        },
      },
    },
  };
}

function openGroup(region: HTMLElement, label: string) {
  const summary = within(region).getByText(
    (text) => text === label || text.startsWith(`${label} · `),
    { selector: "summary" },
  );
  fireEvent.click(summary);
  return summary;
}

function renderMetadataEditor(children: ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>
      <I18nProvider>{children}</I18nProvider>
    </QueryClientProvider>,
  );
}

function ReleaseMetadataEditorHarness({
  releaseId,
  visible,
}: {
  releaseId: string;
  visible?: boolean;
}) {
  return (
    <ReleaseMetadataEditorOutlet
      visible={visible}
      source={{
        key: releaseId,
        useModel(editing) {
          return useReleaseMetadataEditorModel({ releaseId }, editing);
        },
      }}
    />
  );
}

function ScopedLibraryMetadataEditor(
  props: Parameters<typeof useScopedLibraryMetadataEditorModel>[0],
) {
  return (
    <LibraryPositionMetadataEditorOutlet
      source={{
        key: `${props.scope}:${props.releaseId ?? ""}:${props.ownerId}`,
        useModel(editing) {
          return useScopedLibraryMetadataEditorModel(props, editing);
        },
      }}
    />
  );
}

it("keeps release basics visible and editable outside closed metadata groups", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  server.use(
    http.get(`*/api/library/releases/${releaseId}/metadata`, () =>
      HttpResponse.json({
        ...metadata(3),
        provider_links: [
          {
            provider_code: "musicbrainz",
            provider_key: "exact-edition-key",
            method: "automatic",
          },
        ],
      }),
    ),
  );

  renderMetadataEditor(<ReleaseMetadataEditorHarness releaseId={releaseId} />);

  const release = screen.getByRole("region", { name: "Метаданные релиза" });
  const editButton = within(release).getByRole("button", { name: "Изменить" });
  await waitFor(() => expect(editButton).toBeEnabled());
  expect(within(release).getByText("Original title")).toBeInTheDocument();
  expect(
    within(release).getByText("Данные о жанрах MusicBrainz недоступны."),
  ).toBeInTheDocument();
  expect(within(release).getByText("2020")).toBeInTheDocument();
  const titleLabel = within(release).getByText("Название", { selector: "dt" });
  expect(titleLabel.closest("details")).toBeNull();
  const additionalGroup = within(release)
    .getByText("Дополнительные метаданные · Не заполнено", {
      selector: "summary",
    })
    .closest("details");
  expect(additionalGroup).not.toBeNull();
  if (!additionalGroup) throw new Error("Missing additional metadata group");
  expect(additionalGroup).not.toHaveAttribute("open");
  const providerLinks = openGroup(document.body, "Связи с провайдером").closest(
    "details",
  );
  if (!providerLinks) throw new Error("Missing provider links");
  expect(within(providerLinks).getByText("exact-edition-key")).toBeVisible();

  fireEvent.click(editButton);
  expect(within(providerLinks).queryByRole("textbox")).not.toBeInTheDocument();
  fireEvent.change(within(release).getByRole("textbox", { name: "Название" }), {
    target: { value: "Edited title" },
  });
  expect(
    within(release).getByRole("textbox", { name: "Название" }),
  ).toHaveValue("Edited title");
  expect(additionalGroup).not.toHaveAttribute("open");
  const titleField = within(release).getByRole("textbox", { name: "Название" });
  titleField.focus();
  expect(titleField).toHaveFocus();
  fireEvent.click(within(release).getByRole("button", { name: "Отмена" }));
  await waitFor(() => expect(editButton).toHaveFocus());
});

it("keeps an unsaved release draft when the outlet is hidden and shown", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  server.use(
    http.get(`*/api/library/releases/${releaseId}/metadata`, () =>
      HttpResponse.json(metadata(3)),
    ),
  );
  function ToggleEditor() {
    const [visible, setVisible] = useState(true);
    return (
      <>
        <button type="button" onClick={() => setVisible((value) => !value)}>
          Toggle editor
        </button>
        <ReleaseMetadataEditorHarness releaseId={releaseId} visible={visible} />
      </>
    );
  }
  renderMetadataEditor(<ToggleEditor />);
  const edit = screen.getByRole("button", { name: "Изменить" });
  await waitFor(() => expect(edit).toBeEnabled());
  fireEvent.click(edit);
  const title = () => screen.getByRole("textbox", { name: "Название" });
  fireEvent.change(title(), { target: { value: "Unsaved title" } });
  fireEvent.change(screen.getByRole("textbox", { name: "Дата выпуска" }), {
    target: { value: "2024-13" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Сохранить" }));
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Введите корректную дату",
  );

  const toggle = screen.getByRole("button", { name: "Toggle editor" });
  fireEvent.click(toggle);
  expect(screen.queryByRole("textbox", { name: "Название" })).toBeNull();
  toggle.focus();
  fireEvent.click(toggle);
  expect(title()).toHaveValue("Unsaved title");
  expect(screen.getByRole("textbox", { name: "Дата выпуска" })).toHaveValue(
    "2024-13",
  );
  await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
  expect(toggle).toHaveFocus();
});

it("reads the genre catalog only after opening the draft genre picker", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  const readCatalog = vi.fn();
  server.use(
    http.get(`*/api/library/releases/${releaseId}/metadata`, () =>
      HttpResponse.json(metadata(3)),
    ),
    http.get("*/api/genres/catalog", () => {
      readCatalog();
      return HttpResponse.json({ count: 0 });
    }),
  );
  renderMetadataEditor(<ReleaseMetadataEditorHarness releaseId={releaseId} />);
  const edit = screen.getByRole("button", { name: "Изменить" });
  await waitFor(() => expect(edit).toBeEnabled());
  expect(readCatalog).not.toHaveBeenCalled();

  fireEvent.click(edit);
  const genres = screen.getByRole("button", { name: /Жанры релиза/ });
  expect(readCatalog).not.toHaveBeenCalled();
  fireEvent.click(genres);
  await waitFor(() => expect(readCatalog).toHaveBeenCalledTimes(1));
});

it("saves recording and position title overrides through their own scopes", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  const releaseId = "position-metadata-release-test";
  const recordingId = "recording-metadata-test";
  const positionId = "position-metadata-test";
  const patchBodies = new Map<string, unknown>();
  const positionMetadata = (revision: number) => {
    const result = metadata(revision, "position");
    result.effective_key = {
      field: {
        authority: "automatic",
        provenance: { kind: "source_metadata", source_field: "KEY" },
        state: "value",
        value: "D♭ minor",
      },
      scope: "recording",
      present: true,
    };
    result.envelope.desired.contributors = {
      authority: "local",
      provenance: { kind: "manual" },
      state: "value",
      value: [
        {
          name: "A, (B)",
          role: "performer",
          instrument: "Piano",
          artist_id: "123e4567-e89b-42d3-a456-426614174000",
          mbid: "223e4567-e89b-42d3-a456-426614174000",
        },
        {
          name: "Added MBID",
          role: "composer",
          artist_id: "323e4567-e89b-42d3-a456-426614174000",
        },
        {
          name: "Cleared MBID",
          role: "performer",
          artist_id: "423e4567-e89b-42d3-a456-426614174000",
          mbid: "523e4567-e89b-42d3-a456-426614174000",
        },
      ],
    };
    return result;
  };
  server.use(
    http.get(`*/api/library/recordings/${recordingId}/metadata`, () =>
      HttpResponse.json({
        ...metadata(3, "recording"),
        provider_links: [
          { provider_code: "musicbrainz", provider_key: "exact-recording" },
        ],
      }),
    ),
    http.get(
      `*/api/library/releases/${releaseId}/positions/${positionId}/metadata`,
      () =>
        HttpResponse.json({
          ...positionMetadata(5),
          provider_links: [
            { provider_code: "musicbrainz", provider_key: "exact-position" },
          ],
        }),
    ),
    http.patch(
      `*/api/library/recordings/${recordingId}/metadata`,
      async ({ request }) => {
        patchBodies.set("recording", await request.json());
        return HttpResponse.json(metadata(4, "recording"));
      },
    ),
    http.patch(
      `*/api/library/releases/${releaseId}/positions/${positionId}/metadata`,
      async ({ request }) => {
        patchBodies.set("position", await request.json());
        return HttpResponse.json(positionMetadata(6));
      },
    ),
  );

  renderMetadataEditor(
    <>
      <ScopedLibraryMetadataEditor scope="recording" ownerId={recordingId} />
      <ScopedLibraryMetadataEditor
        scope="position"
        ownerId={positionId}
        releaseId={releaseId}
      />
    </>,
  );

  const recording = screen.getByRole("region", {
    name: "Метаданные записи",
  });
  const position = screen.getByRole("region", {
    name: "Метаданные позиции",
  });
  const recordingEdit = within(recording).getByRole("button", {
    name: "Изменить",
  });
  const positionEdit = within(position).getByRole("button", {
    name: "Изменить",
  });
  await waitFor(() => {
    expect(recordingEdit).toBeEnabled();
    expect(positionEdit).toBeEnabled();
  });
  const recordingLinks = openGroup(recording, "Связи с провайдером").closest(
    "details",
  );
  const positionLinks = openGroup(position, "Связи с провайдером").closest(
    "details",
  );
  if (!recordingLinks || !positionLinks)
    throw new Error("Missing scoped provider links");
  expect(within(recordingLinks).getByText("exact-recording")).toBeVisible();
  expect(within(positionLinks).getByText("exact-position")).toBeVisible();
  expect(within(recordingLinks).queryByText("exact-position")).toBeNull();
  expect(within(positionLinks).queryByText("exact-recording")).toBeNull();
  openGroup(position, "Названия");
  openGroup(position, "Сведения о записи");
  expect(within(position).getByText("D♭ minor")).toBeInTheDocument();
  expect(
    within(position).getByText("Унаследовано от записи"),
  ).toBeInTheDocument();
  fireEvent.click(recordingEdit);
  fireEvent.change(
    within(recording).getByRole("textbox", { name: "Название" }),
    {
      target: { value: "Recording title" },
    },
  );
  fireEvent.click(within(position).getByRole("button", { name: "Изменить" }));
  fireEvent.change(
    within(position).getByRole("combobox", {
      name: "Сортировочное название — Состояние переопределения",
    }),
    { target: { value: "value" } },
  );
  fireEvent.change(
    within(position).getByRole("textbox", { name: "Сортировочное название" }),
    {
      target: { value: "Position sort title" },
    },
  );
  fireEvent.change(
    within(position).getByRole("combobox", {
      name: "Название — Состояние переопределения",
    }),
    { target: { value: "explicit_empty" } },
  );
  openGroup(position, "Участники");
  expect(
    within(position).getByRole("heading", {
      name: "Исполнитель / инструмент",
    }),
  ).toBeVisible();
  expect(
    within(position).getByRole("heading", { name: "Композитор" }),
  ).toBeVisible();
  const contributorNames = () =>
    within(position).getAllByRole("textbox", { name: "Имя участника" });
  const originalFirstContributor = contributorNames()[1];
  expect(
    within(position).getByRole("button", { name: "Выше: Композитор 1" }),
  ).toBeDisabled();
  expect(
    within(position).getByRole("button", { name: "Ниже: Композитор 1" }),
  ).toBeDisabled();
  expect(
    within(position).getByRole("button", {
      name: "Выше: Исполнитель / инструмент 1",
    }),
  ).toBeDisabled();
  expect(
    within(position).getByRole("button", {
      name: "Ниже: Исполнитель / инструмент 1",
    }),
  ).toBeEnabled();
  expect(
    within(position).getByRole("button", {
      name: "Выше: Исполнитель / инструмент 2",
    }),
  ).toBeEnabled();
  expect(
    within(position).getByRole("button", {
      name: "Ниже: Исполнитель / инструмент 2",
    }),
  ).toBeDisabled();
  fireEvent.click(
    within(position).getByRole("button", {
      name: "Ниже: Исполнитель / инструмент 1",
    }),
  );
  expect(contributorNames()[2]).toBe(originalFirstContributor);
  fireEvent.change(
    within(position).getAllByRole("textbox", {
      name: "MusicBrainz ID участника",
    })[0],
    { target: { value: "723e4567-e89b-42d3-a456-426614174000" } },
  );
  fireEvent.change(contributorNames()[2], {
    target: { value: "Doe, Jane (live)" },
  });
  const oldRole = within(position).getByRole("combobox", { name: "Роль 3" });
  oldRole.focus();
  fireEvent.change(oldRole, {
    target: { value: "composer" },
  });
  await waitFor(() =>
    expect(
      within(position).getByRole("combobox", { name: "Роль 3" }),
    ).toHaveFocus(),
  );
  expect(
    within(position)
      .getAllByRole("textbox", { name: "Инструмент" })
      .some((input) => (input as HTMLInputElement).value === "Piano"),
  ).toBe(true);
  fireEvent.change(within(position).getByRole("combobox", { name: "Роль 3" }), {
    target: { value: "performer" },
  });
  fireEvent.change(
    within(position).getByDisplayValue("223e4567-e89b-42d3-a456-426614174000"),
    { target: { value: "623e4567-e89b-42d3-a456-426614174000" } },
  );
  fireEvent.change(
    within(position).getByDisplayValue("523e4567-e89b-42d3-a456-426614174000"),
    { target: { value: "" } },
  );
  expect(
    within(position)
      .getAllByRole("textbox", { name: "Инструмент" })
      .some((input) => (input as HTMLInputElement).value === "Piano"),
  ).toBe(true);
  expect(
    within(position).queryByDisplayValue(
      "523e4567-e89b-42d3-a456-426614174000",
    ),
  ).not.toBeInTheDocument();
  expect(
    within(position).queryByDisplayValue(
      "223e4567-e89b-42d3-a456-426614174000",
    ),
  ).not.toBeInTheDocument();
  expect(
    within(position).getAllByText("Связь с локальным артистом сохранена"),
  ).toHaveLength(3);
  fireEvent.click(within(recording).getByRole("button", { name: "Сохранить" }));
  fireEvent.click(within(position).getByRole("button", { name: "Сохранить" }));

  await waitFor(() => {
    expect(patchBodies.get("recording")).toEqual({
      expected_revision: 3,
      changes: { title: { state: "value", value: "Recording title" } },
    });
    expect(patchBodies.get("position")).toEqual({
      expected_revision: 5,
      changes: {
        sort_title: { state: "value", value: "Position sort title" },
        title: { state: "explicit_empty" },
        contributors: {
          state: "value",
          value: [
            {
              name: "Cleared MBID",
              role: "performer",
              artist_id: "423e4567-e89b-42d3-a456-426614174000",
            },
            {
              name: "Added MBID",
              role: "composer",
              artist_id: "323e4567-e89b-42d3-a456-426614174000",
              mbid: "723e4567-e89b-42d3-a456-426614174000",
            },
            {
              name: "Doe, Jane (live)",
              role: "performer",
              instrument: "Piano",
              artist_id: "123e4567-e89b-42d3-a456-426614174000",
              mbid: "623e4567-e89b-42d3-a456-426614174000",
            },
          ],
        },
      },
    });
    expect(patchBodies.get("position")).not.toHaveProperty("changes.key");
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

it("sends exact typed states at the loaded revision and retains the draft on conflict", async () => {
  vi.stubGlobal("crypto", {
    getRandomValues: crypto.getRandomValues.bind(crypto),
  });
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  let patchBody: unknown;
  let finishReload = () => {};
  const reload = new Promise<void>((resolve) => {
    finishReload = resolve;
  });
  let holdReload = false;
  const loaded = metadataWithDuplicateCredits(7);
  loaded.envelope.desired.asin = {
    authority: "local",
    provenance: { kind: "manual" },
    state: "absent",
  };
  loaded.provider_release_identifier_baseline = {
    asin: "B001234567",
    digest: "release-identifiers-digest",
    evidence: {
      asin: { authority: 4, fetch_order: 11 },
      "text-representation": { authority: 4, fetch_order: 12 },
    },
    provider_code: "musicbrainz",
    provider_key: "release-provider-key",
    provider_source_id: "provider-source-id",
    script: "Latn",
  };
  server.use(
    http.get(`*/api/library/releases/${releaseId}/metadata`, async () => {
      if (holdReload) await reload;
      return HttpResponse.json(loaded);
    }),
    http.patch(
      `*/api/library/releases/${releaseId}/metadata`,
      async ({ request }) => {
        patchBody = await request.json();
        return HttpResponse.json(
          { detail: "revision conflict" },
          { status: 409 },
        );
      },
    ),
  );

  renderMetadataEditor(<ReleaseMetadataEditorHarness releaseId={releaseId} />);

  const editButton = screen.getByRole("button", { name: "Изменить" });
  await waitFor(() => expect(editButton).toBeEnabled());
  const release = screen.getByRole("region", { name: "Метаданные релиза" });
  expect(openGroup(release, "Сведения о релизе")).toHaveTextContent(
    "Сведения о релизе · 1 заполнено",
  );
  expect(within(release).getByText("Latn")).toBeInTheDocument();
  expect(
    within(release).getByText("Эффективное значение MusicBrainz"),
  ).toBeInTheDocument();
  const asinField = within(release).getByText("ASIN", {
    selector: "dt",
  }).parentElement;
  expect(asinField).not.toBeNull();
  expect(
    within(asinField as HTMLElement).queryByText("B001234567"),
  ).not.toBeInTheDocument();
  expect(
    within(asinField as HTMLElement).queryByText(
      "Эффективное значение MusicBrainz",
    ),
  ).not.toBeInTheDocument();
  fireEvent.click(editButton);
  fireEvent.change(screen.getByRole("textbox", { name: "Название" }), {
    target: { value: "  New title  " },
  });
  fireEvent.change(
    screen.getByRole("combobox", {
      name: "Дата выпуска — Состояние переопределения",
    }),
    { target: { value: "explicit_empty" } },
  );
  fireEvent.change(within(release).getByRole("textbox", { name: "Лейбл 1" }), {
    target: { value: "South" },
  });
  fireEvent.change(within(release).getByRole("textbox", { name: "Лейбл 2" }), {
    target: { value: "North" },
  });
  fireEvent.click(
    within(release).getByRole("button", { name: "Выше: Лейбл 2" }),
  );
  fireEvent.change(
    screen.getByRole("combobox", {
      name: "Номер каталога — Состояние переопределения",
    }),
    { target: { value: "absent" } },
  );
  const creditDisclosure = within(release).getByText("Исполнители", {
    selector: "summary",
  });
  fireEvent.click(creditDisclosure);
  const credits = within(release).getByRole("region", {
    name: "Исполнители",
  });
  expect(
    within(credits).queryByRole("option", {
      name: "Локальное переопределение не задано",
    }),
  ).not.toBeInTheDocument();
  fireEvent.click(
    within(credits).getByRole("button", {
      name: "Изменить порядок исполнителей: Выше — Исполнитель 2",
    }),
  );
  fireEvent.change(
    within(credits).getAllByRole("textbox", {
      name: "Текст после этого исполнителя",
    })[0],
    { target: { value: "" } },
  );
  fireEvent.click(screen.getByRole("button", { name: "Сохранить" }));

  await waitFor(() => expect(patchBody).toBeDefined());
  expect(patchBody).toEqual({
    expected_revision: 7,
    changes: {
      title: { state: "value", value: "  New title  " },
      release_date: { state: "explicit_empty" },
      label: { state: "value", value: ["North", "South"] },
      catalog_number: { state: "absent" },
      artist_credit: {
        state: "value",
        value: [
          {
            artist_id: "123e4567-e89b-42d3-a456-426614174000",
            artist_name: "Same local artist",
            credit_name: "Second credit",
            join_phrase: "",
            role: "legacy-role-value",
          },
          {
            artist_id: "123e4567-e89b-42d3-a456-426614174000",
            artist_name: "Same local artist",
            credit_name: "First credit",
            join_phrase: " feat. ",
            role: "performer",
          },
        ],
      },
    },
  });
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Метаданные изменились во время редактирования",
  );
  expect(screen.getByRole("textbox", { name: "Название" })).toHaveValue(
    "  New title  ",
  );
  expect(
    within(credits).getAllByRole("textbox", {
      name: "Имя в списке исполнителей",
    }),
  ).toHaveLength(2);
  expect(
    within(credits).getAllByRole("textbox", {
      name: "Имя в списке исполнителей",
    })[0],
  ).toHaveValue("Second credit");
  expect(
    within(credits).getAllByRole("textbox", {
      name: "Текст после этого исполнителя",
    })[0],
  ).toHaveValue("");
  holdReload = true;
  fireEvent.click(within(release).getByRole("button", { name: "Отмена" }));
  try {
    expect(editButton).toBeDisabled();
    await waitFor(() => expect(release).toHaveFocus());
  } finally {
    finishReload();
  }
  await waitFor(() => expect(editButton).toBeEnabled());
});

it("round-trips boolean, decimal, integer, and advisory values by scope", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  const releaseId = "typed-metadata-release";
  const recordingId = "typed-metadata-recording";
  const positionId = "typed-metadata-position";
  const typed = (
    revision: number,
    scope: string,
    overrides: {
      compilation?: boolean;
      content_advisory?: string;
      bpm?: number;
      track_number?: number;
    } = {},
  ) => {
    const result = metadata(revision, scope);
    if (scope === "release") {
      result.envelope.desired.compilation = {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: overrides.compilation ?? false,
      };
      result.envelope.desired.content_advisory = {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: overrides.content_advisory ?? "explicit",
      };
    } else {
      result.envelope.desired.bpm = {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: overrides.bpm ?? 123.45,
      };
      result.envelope.desired.content_advisory = {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: "explicit",
      };
      if (scope === "position")
        result.envelope.desired.track_number = {
          authority: "local",
          provenance: { kind: "manual" },
          state: "value",
          value: overrides.track_number ?? 2,
        };
      result.envelope.desired.works = {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value:
          scope === "recording"
            ? [
                {
                  name: "Recording work",
                  mbid: "11111111-1111-4111-8111-111111111111",
                },
                {
                  name: "Second work",
                  mbid: "33333333-3333-4333-8333-333333333333",
                },
              ]
            : [
                {
                  name: "Position work",
                  mbid: "22222222-2222-4222-8222-222222222222",
                },
              ],
      };
      result.envelope.desired.movement = {
        authority: "local",
        provenance: { kind: "manual" },
        state: "value",
        value: { name: "Opening", number: 1, count: 4 },
      };
    }
    return result;
  };
  const patchBodies = new Map<string, unknown>();
  let releaseResponse = typed(3, "release");
  let recordingResponse = typed(5, "recording");
  let positionResponse = typed(7, "position");
  server.use(
    http.get(`*/api/library/releases/${releaseId}/metadata`, () =>
      HttpResponse.json(releaseResponse),
    ),
    http.get(`*/api/library/recordings/${recordingId}/metadata`, () =>
      HttpResponse.json(recordingResponse),
    ),
    http.get(
      `*/api/library/releases/${releaseId}/positions/${positionId}/metadata`,
      () => HttpResponse.json(positionResponse),
    ),
    http.patch(
      `*/api/library/releases/${releaseId}/metadata`,
      async ({ request }) => {
        patchBodies.set("release", await request.json());
        releaseResponse = typed(4, "release", {
          compilation: true,
          content_advisory: "clean",
        });
        return HttpResponse.json(releaseResponse);
      },
    ),
    http.patch(
      `*/api/library/recordings/${recordingId}/metadata`,
      async ({ request }) => {
        patchBodies.set("recording", await request.json());
        recordingResponse = typed(6, "recording", { bpm: 128.75 });
        return HttpResponse.json(recordingResponse);
      },
    ),
    http.patch(
      `*/api/library/releases/${releaseId}/positions/${positionId}/metadata`,
      async ({ request }) => {
        patchBodies.set("position", await request.json());
        positionResponse = typed(8, "position", { track_number: 3 });
        return HttpResponse.json(positionResponse);
      },
    ),
  );

  renderMetadataEditor(
    <>
      <ReleaseMetadataEditorHarness releaseId={releaseId} />
      <ScopedLibraryMetadataEditor scope="recording" ownerId={recordingId} />
      <ScopedLibraryMetadataEditor
        scope="position"
        ownerId={positionId}
        releaseId={releaseId}
      />
    </>,
  );

  const release = screen.getByRole("region", { name: "Метаданные релиза" });
  const recording = screen.getByRole("region", { name: "Метаданные записи" });
  const position = screen.getByRole("region", { name: "Метаданные позиции" });
  await waitFor(() => {
    expect(
      within(release).getByRole("button", { name: "Изменить" }),
    ).toBeEnabled();
    expect(
      within(recording).getByRole("button", { name: "Изменить" }),
    ).toBeEnabled();
    expect(
      within(position).getByRole("button", { name: "Изменить" }),
    ).toBeEnabled();
  });
  openGroup(release, "Сведения о релизе");
  openGroup(recording, "Сведения о записи");
  openGroup(position, "Сведения о позиции");
  openGroup(position, "Дополнительные метаданные");
  const worksSummary = openGroup(recording, "Произведения и части");
  openGroup(position, "Произведения и части");
  fireEvent.click(within(release).getByRole("button", { name: "Изменить" }));
  fireEvent.click(within(recording).getByRole("button", { name: "Изменить" }));
  fireEvent.click(within(position).getByRole("button", { name: "Изменить" }));
  fireEvent.change(within(release).getByRole("combobox", { name: "Сборник" }), {
    target: { value: "true" },
  });
  fireEvent.change(
    within(release).getByRole("combobox", {
      name: "Предупреждение о содержании",
    }),
    { target: { value: "clean" } },
  );
  fireEvent.change(
    within(release).getByRole("textbox", { name: "Дата выпуска" }),
    {
      target: { value: "2024-13" },
    },
  );
  fireEvent.change(
    within(recording).getByRole("textbox", { name: "Темп (BPM)" }),
    {
      target: { value: "-4" },
    },
  );
  fireEvent.change(
    within(position).getByRole("textbox", { name: "Номер дорожки" }),
    { target: { value: "3" } },
  );
  fireEvent.click(within(release).getByRole("button", { name: "Сохранить" }));
  expect(await within(release).findByRole("alert")).toHaveTextContent(
    "Введите корректную дату",
  );
  expect(patchBodies.has("release")).toBe(false);
  expect(
    within(release).getByRole("textbox", { name: "Дата выпуска" }),
  ).toHaveValue("2024-13");
  await waitFor(() =>
    expect(
      within(release).getByRole("textbox", { name: "Дата выпуска" }),
    ).toHaveFocus(),
  );
  fireEvent.change(
    within(release).getByRole("textbox", { name: "Дата выпуска" }),
    {
      target: { value: "2024-02" },
    },
  );
  fireEvent.change(
    within(release).getByRole("combobox", {
      name: "Версия релиза — Состояние переопределения",
    }),
    { target: { value: "value" } },
  );
  fireEvent.change(
    within(release).getByRole("textbox", { name: "Версия релиза" }),
    { target: { value: "Deluxe Edition" } },
  );
  fireEvent.change(
    within(recording).getByRole("combobox", {
      name: "Дата записи — Состояние переопределения",
    }),
    { target: { value: "value" } },
  );
  fireEvent.change(
    within(recording).getByRole("textbox", { name: "Дата записи" }),
    { target: { value: "1999-03-04" } },
  );
  fireEvent.change(
    within(position).getByRole("combobox", {
      name: "Подзаголовок трека — Состояние переопределения",
    }),
    { target: { value: "value" } },
  );
  fireEvent.change(
    within(position).getByRole("textbox", { name: "Подзаголовок трека" }),
    { target: { value: "Live at the Forum" } },
  );
  fireEvent.change(
    within(recording).getByRole("textbox", { name: "Название произведения 1" }),
    { target: { value: "Recording work edited" } },
  );
  fireEvent.click(worksSummary);
  expect(worksSummary.parentElement).not.toHaveAttribute("open");
  fireEvent.click(worksSummary);
  expect(
    within(recording).getByRole("textbox", { name: "Название произведения 1" }),
  ).toHaveValue("Recording work edited");
  fireEvent.click(
    within(recording).getByRole("button", {
      name: "Переместить произведение вниз 1",
    }),
  );
  expect(
    within(recording).getByRole("textbox", { name: "Название произведения 1" }),
  ).toHaveValue("Second work");
  expect(
    within(recording).getByRole("textbox", { name: "Название произведения 2" }),
  ).toHaveFocus();
  fireEvent.change(
    within(position).getByRole("textbox", { name: "Название произведения 1" }),
    { target: { value: "Position work edited" } },
  );
  fireEvent.change(
    within(recording).getByRole("textbox", { name: "Название части" }),
    { target: { value: "Finale" } },
  );
  fireEvent.change(
    within(recording).getByRole("textbox", { name: "Номер части" }),
    { target: { value: "2" } },
  );
  fireEvent.change(
    within(recording).getByRole("textbox", { name: "Всего частей" }),
    { target: { value: "6" } },
  );
  fireEvent.change(
    within(position).getByRole("textbox", { name: "Название части" }),
    { target: { value: "Coda" } },
  );
  fireEvent.change(
    within(position).getByRole("textbox", { name: "Номер части" }),
    { target: { value: "3" } },
  );
  fireEvent.change(
    within(position).getByRole("textbox", { name: "Всего частей" }),
    { target: { value: "7" } },
  );
  expect(
    within(recording).getByText("11111111-1111-4111-8111-111111111111"),
  ).toBeInTheDocument();
  expect(
    within(recording).queryByRole("textbox", {
      name: "MusicBrainz ID произведения",
    }),
  ).not.toBeInTheDocument();
  fireEvent.click(within(recording).getByRole("button", { name: "Сохранить" }));
  expect(await within(recording).findByRole("alert")).toHaveTextContent(
    "Введите положительное конечное число",
  );
  expect(patchBodies.has("recording")).toBe(false);
  expect(
    within(recording).getByRole("textbox", { name: "Темп (BPM)" }),
  ).toHaveValue("-4");
  fireEvent.change(
    within(recording).getByRole("textbox", { name: "Темп (BPM)" }),
    {
      target: { value: "128.75" },
    },
  );
  fireEvent.click(within(release).getByRole("button", { name: "Сохранить" }));
  fireEvent.click(within(recording).getByRole("button", { name: "Сохранить" }));
  fireEvent.click(within(position).getByRole("button", { name: "Сохранить" }));

  await waitFor(() => {
    expect(patchBodies.get("release")).toEqual({
      expected_revision: 3,
      changes: {
        compilation: { state: "value", value: true },
        content_advisory: { state: "value", value: "clean" },
        release_date: { state: "value", value: "2024-02" },
        release_version: { state: "value", value: "Deluxe Edition" },
      },
    });
    expect(patchBodies.get("recording")).toEqual({
      expected_revision: 5,
      changes: {
        bpm: { state: "value", value: 128.75 },
        recording_date: { state: "value", value: "1999-03-04" },
        works: {
          state: "value",
          value: [
            {
              name: "Second work",
              mbid: "33333333-3333-4333-8333-333333333333",
            },
            {
              name: "Recording work edited",
              mbid: "11111111-1111-4111-8111-111111111111",
            },
          ],
        },
        movement: {
          state: "value",
          value: { name: "Finale", number: 2, count: 6 },
        },
      },
    });
    expect(patchBodies.get("position")).toEqual({
      expected_revision: 7,
      changes: {
        track_number: { state: "value", value: 3 },
        subtitle: { state: "value", value: "Live at the Forum" },
        works: {
          state: "value",
          value: [
            {
              name: "Position work edited",
              mbid: "22222222-2222-4222-8222-222222222222",
            },
          ],
        },
        movement: {
          state: "value",
          value: { name: "Coda", number: 3, count: 7 },
        },
      },
    });
  });
  await waitFor(() => {
    expect(within(release).getByText("true")).toBeInTheDocument();
    expect(within(release).getByText("clean")).toBeInTheDocument();
    expect(within(recording).getByText("128.75")).toBeInTheDocument();
    expect(within(position).getByText("3")).toBeInTheDocument();
  });
});

it("requires a name for a newly added contributor before saving that draft", async () => {
  const storage = createMemoryStorage();
  storage.setItem("melotrove-language", "ru");
  vi.stubGlobal("localStorage", storage);
  const releaseId = "contributor-required-release";
  const positionId = "contributor-required-position";
  const patchBodies: unknown[] = [];
  let current = metadata(3, "position");
  server.use(
    http.get(
      `*/api/library/releases/${releaseId}/positions/${positionId}/metadata`,
      () => HttpResponse.json(current),
    ),
    http.patch(
      `*/api/library/releases/${releaseId}/positions/${positionId}/metadata`,
      async ({ request }) => {
        patchBodies.push(await request.json());
        current = metadata(3 + patchBodies.length, "position");
        return HttpResponse.json(current);
      },
    ),
  );

  renderMetadataEditor(
    <ScopedLibraryMetadataEditor
      scope="position"
      ownerId={positionId}
      releaseId={releaseId}
    />,
  );

  const position = screen.getByRole("region", { name: "Метаданные позиции" });
  const edit = within(position).getByRole("button", { name: "Изменить" });
  await waitFor(() => expect(edit).toBeEnabled());
  fireEvent.click(edit);
  const contributors = openGroup(position, "Участники");

  fireEvent.change(
    within(position).getByRole("combobox", { name: "Добавить роль" }),
    { target: { value: "composer" } },
  );

  const name = await within(position).findByRole("textbox", {
    name: "Имя участника",
  });
  await waitFor(() => expect(name).toHaveFocus());
  expect(name).toBeRequired();
  expect(name).toHaveAccessibleDescription("Укажите имя участника.");
  expect(
    within(position).getByText("Укажите имя участника."),
  ).toBeInTheDocument();

  fireEvent.click(contributors);
  const save = within(position).getByRole("button", { name: "Сохранить" });
  save.focus();
  fireEvent.click(save);
  expect(patchBodies).toHaveLength(0);
  await waitFor(() => expect(name).toHaveFocus());
  expect(contributors.parentElement).toHaveAttribute("open");
  expect(
    (await within(position).findAllByRole("alert")).some((alert) =>
      alert.textContent?.includes("Укажите имя участника."),
    ),
  ).toBe(true);

  fireEvent.click(
    within(position).getByRole("button", { name: "Убрать Композитор 1" }),
  );
  expect(
    within(position).queryByRole("textbox", { name: "Имя участника" }),
  ).not.toBeInTheDocument();
  fireEvent.change(
    within(position).getByRole("combobox", {
      name: "Номер дорожки — Состояние переопределения",
    }),
    { target: { value: "value" } },
  );
  fireEvent.change(
    within(position).getByRole("textbox", { name: "Номер дорожки" }),
    { target: { value: "4" } },
  );
  fireEvent.click(within(position).getByRole("button", { name: "Сохранить" }));

  await waitFor(() => {
    expect(patchBodies).toEqual([
      {
        expected_revision: 3,
        changes: { track_number: { state: "value", value: 4 } },
      },
    ]);
  });

  await waitFor(() => expect(edit).toBeEnabled());
  fireEvent.click(edit);
  const rolesSummary = within(position).getByText(
    (value) => value.startsWith("Участники · "),
    { selector: "summary" },
  );
  if (!rolesSummary.parentElement?.hasAttribute("open"))
    fireEvent.click(rolesSummary);
  fireEvent.change(
    within(position).getByRole("combobox", { name: "Добавить роль" }),
    { target: { value: "composer" } },
  );
  fireEvent.change(
    await within(position).findByRole("textbox", { name: "Имя участника" }),
    { target: { value: "New composer" } },
  );
  fireEvent.click(within(position).getByRole("button", { name: "Сохранить" }));

  await waitFor(() => {
    expect(patchBodies).toEqual([
      {
        expected_revision: 3,
        changes: { track_number: { state: "value", value: 4 } },
      },
      {
        expected_revision: 4,
        changes: {
          contributors: {
            state: "value",
            value: [{ name: "New composer", role: "composer" }],
          },
        },
      },
    ]);
  });
});
