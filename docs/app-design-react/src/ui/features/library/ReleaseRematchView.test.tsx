import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { AlbumReviewModel } from "./AlbumReviewView";
import { CommandReceipt } from "./CommandReceipt";
import type { MetadataSourceData } from "./MetadataSource";
import { ReleaseOverviewView } from "./ReleaseOverviewView";
import type { PairImpact, ReleaseRematchModel } from "./ReleaseRematchView";
import { TrackProviderRefreshView } from "./TrackScreenView";

function model(): ReleaseRematchModel {
  return {
    locale: "en",
    candidate: "candidate",
    positions: [
      {
        id: "local",
        label: "Disc 1 · Track 1",
        choices: [{ id: "target", label: "Disc 2 · Track 3" }],
      },
    ],
    preview: null,
    busy: false,
    onCandidateChange: vi.fn(),
    onLoad: vi.fn(),
    onSelect: vi.fn(),
    onPreview: vi.fn(),
    onConfirm: vi.fn(),
    onDismiss: vi.fn(),
  };
}

it("offers rematch with or without an issue and previews only complete distinct pairs", () => {
  const data = model();
  const position = data.positions?.[0];
  if (!position) throw new Error("missing position");
  const { rerender } = render(<TrackProviderRefreshView rematch={data} />);
  expect(
    screen.queryByRole("button", { name: "Rematch release" }),
  ).toBeVisible();
  rerender(<TrackProviderRefreshView issue="Not found" rematch={data} />);
  fireEvent.click(screen.getByRole("button", { name: "Rematch release" }));
  expect(screen.getByRole("dialog", { name: "Rematch release" })).toBeVisible();
  expect(
    screen.getByRole("button", { name: "Preview replacement" }),
  ).toBeDisabled();
  fireEvent.change(screen.getByRole("combobox", { name: "Disc 1 · Track 1" }), {
    target: { value: "target" },
  });
  expect(data.onSelect).toHaveBeenCalledWith("local", "target");
  const assigned = { ...position, selectedTargetId: "target" };
  for (const positions of [[], [assigned, { ...assigned, id: "second" }]]) {
    rerender(
      <TrackProviderRefreshView
        rematch={{ ...data, positions, preview: { summary: "Invalid" } }}
      />,
    );
    expect(screen.getByText("Preview replacement")).toBeDisabled();
    expect(screen.queryByText("Confirm replacement")).toBeNull();
  }
  rerender(
    <TrackProviderRefreshView
      issue="Not found"
      rematch={{
        ...data,
        positions: [{ ...position, selectedTargetId: "target" }],
      }}
    />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Preview replacement" }));
  expect(data.onPreview).toHaveBeenCalledOnce();
  expect(
    screen.queryByRole("button", { name: "Confirm replacement" }),
  ).not.toBeInTheDocument();
  const impact: PairImpact = {
    id: assigned.id,
    label: "Track 1 → Track 3",
    before: null,
    after: "target",
    assignmentBefore: null,
    assignmentAfter: "manual",
    album: "Accepted edition",
    recording_id: "71762430-3fce-4dd1-8046-ccde143bba7f",
    pending: false,
    pending_source: null,
    pending_proven: false,
    weak: false,
    needsApproval: false,
    recordingBound: false,
    comparison: "unknown",
    originUnknown: true,
    path: "/music/one.flac",
    effects: { tags: "unchanged", path: "unchanged", file: "unchanged" },
  };
  const partial = structuredClone(impact);
  Reflect.deleteProperty(partial.effects, "file");
  const unpublished: PairImpact = {
    ...impact,
    originUnknown: false,
    effects: { tags: "unpublished", path: "unpublished", file: "unpublished" },
  };
  const blocked: PairImpact = {
    ...impact,
    effects: { tags: "blocked", path: "blocked", file: "blocked" },
  };
  const other = {
    ...assigned,
    id: "other",
    label: "Track 2",
    selectedTargetId: "second",
    choices: [{ id: "second", label: "Second target" }],
  };
  const secondImpact = {
    ...impact,
    id: other.id,
    after: "second",
    label: "Second pair",
  };
  const mb = {
    namespace: "musicbrainz" as const,
    id: "21faf253-69c9-4f7c-8ccb-c3a278916676",
  };
  const upper = { ...mb, id: mb.id.toUpperCase() };
  const onRefresh = vi.fn();
  for (const locale of ["ru", "en"] as const) {
    rerender(
      <TrackProviderRefreshView
        rematch={{
          ...data,
          locale,
          editions: [],
          positions: [assigned],
          preview: { summary: "Old preview" },
          refresh: {
            action: "accepted",
            editionId: "edition",
            mbid: mb.id,
            onRefresh,
          },
        }}
      />,
    );
    expect(screen.queryByText("Old preview")).toBeNull();
    expect(
      screen.getByText(/повторную публикацию|may republish/),
    ).toBeVisible();
    fireEvent.click(
      screen.getByRole("button", {
        name:
          locale === "ru" ? "Обновить данные издания" : "Refresh edition data",
      }),
    );
  }
  expect(onRefresh).toHaveBeenCalledTimes(2);
  expect(data.onConfirm).not.toHaveBeenCalled();
  const local = { namespace: "local" as const, id: "one" };
  const library = { namespace: "library" as const, id: mb.id };
  const same: PairImpact = {
    ...impact,
    comparison: "same",
    currentRecording: mb,
    proposedRecording: mb,
  };
  const different: PairImpact = {
    ...impact,
    comparison: "different",
    currentRecording: local,
    proposedRecording: { ...local, id: "two" },
  };
  const pendingSource = {
    provider: "local",
    provider_release_id: crypto.randomUUID(),
    provider_track_id: crypto.randomUUID(),
  };
  const invalid: PairImpact[][] = [
    [{ ...same, proposedRecording: upper }, secondImpact],
    [{ ...impact, album: null }, secondImpact],
    [{ ...impact, recording_id: "" }, secondImpact],
    [{ ...impact, pending: true, pending_source: pendingSource }, secondImpact],
    [
      {
        ...impact,
        pending: true,
        pending_proven: true,
        pending_source: { ...pendingSource, provider_track_id: "" },
      },
      secondImpact,
    ],
    [{ ...impact, pending: true, pending_proven: true }, secondImpact],
    [partial, secondImpact],
    [impact, impact],
    [impact],
    [unpublished, secondImpact],
    [blocked, secondImpact],
    [impact, { ...secondImpact, after: "wrong" }],
    [{ ...impact, after: null }, secondImpact],
    [{ ...impact, assignmentBefore: "automatic" }, secondImpact],
    [{ ...impact, assignmentAfter: null }, secondImpact],
    [{ ...impact, assignmentAfter: "automatic" }, secondImpact],
    [{ ...impact, comparison: "same" }, secondImpact],
    [{ ...same, currentRecording: undefined }, secondImpact],
    [{ ...different, proposedRecording: undefined }, secondImpact],
    [{ ...different, currentRecording: { ...local, id: " " } }, secondImpact],
    [{ ...same, proposedRecording: library }, secondImpact],
    [
      { ...same, currentRecording: library, proposedRecording: library },
      secondImpact,
    ],
    [{ ...different, proposedRecording: mb }, secondImpact],
    [{ ...same, comparison: "different" }, secondImpact],
    [{ ...different, comparison: "same" }, secondImpact],
  ];
  for (const pairs of invalid) {
    rerender(
      <TrackProviderRefreshView
        rematch={{
          ...data,
          editions: [],
          positions: [assigned, other],
          preview: {
            summary: "Catalogue",
            token: "a".repeat(64),
            pairs,
            blockers: [],
          },
        }}
      />,
    );
    expect(screen.getByText(/Some effects are unverified/)).toBeVisible();
    expect(screen.queryByText(/unchanged/i)).toBeNull();
    expect(
      screen.getByRole("button", { name: "Confirm replacement" }),
    ).toBeDisabled();
  }
  for (const pair of [
    {
      ...impact,
      album: null,
      pin: "Pinned edition",
      pending: true,
      pending_proven: true,
      pending_source: pendingSource,
    },
    same,
    different,
    { ...impact, currentRecording: library, proposedRecording: mb },
  ]) {
    rerender(
      <TrackProviderRefreshView
        rematch={{
          ...data,
          editions: [],
          positions: [assigned, other],
          preview: {
            summary: "Catalogue",
            token: "a".repeat(64),
            pairs: [pair, secondImpact],
            blockers: [],
          },
        }}
      />,
    );
    expect(
      screen.getByRole("button", { name: "Confirm replacement" }),
    ).toBeEnabled();
    if (pair.comparison === "unknown")
      expect(screen.queryByText(/refers to a different recording/)).toBeNull();
  }
  rerender(
    <TrackProviderRefreshView
      rematch={{
        ...data,
        editions: [],
        positions: [assigned, other],
        preview: {
          summary: "Catalogue",
          token: "a".repeat(64),
          pairs: [
            secondImpact,
            { ...blocked, after: null, assignmentAfter: null },
          ],
          blockers: [{ position_id: assigned.id, code: "missing_proof" }],
        },
      }}
    />,
  );
  expect(
    screen.getByText(/Cannot verify preservation of the source or CURRENT/)
      .parentElement,
  ).toHaveTextContent(blocked.label);
  expect(screen.getAllByText(/origin unknown/)).toHaveLength(2);
  expect(
    screen.getByRole("button", { name: "Confirm replacement" }),
  ).toBeDisabled();
  const nilUUID = "00000000-0000-0000-0000-000000000000";
  const recording = vi.fn();
  for (const code of ["explicit_required", "internal_reason"]) {
    rerender(
      <TrackProviderRefreshView
        rematch={{
          ...data,
          editions: [],
          recording,
          positions: [assigned],
          preview: {
            summary: "Catalogue",
            token: "a".repeat(64),
            pairs: [{ ...impact, recording_id: nilUUID }],
            blockers: [{ position_id: assigned.id, code }],
          },
        }}
      />,
    );
    expect(
      screen.getByText(
        /Tags · unchanged · Path · unchanged · File · unchanged/,
      ),
    ).toBeVisible();
    expect(recording).not.toHaveBeenCalled();
    expect(
      screen.getByRole("button", { name: "Confirm replacement" }),
    ).toBeDisabled();
  }
  rerender(
    <TrackProviderRefreshView
      rematch={{
        ...data,
        locale: "ru",
        editions: [],
        positions: [assigned, other],
        preview: {
          summary: "Каталог",
          token: "a".repeat(64),
          pairs: [impact, secondImpact],
          blockers: [{ position_id: nilUUID, code: "edition_retained" }],
        },
      }}
    />,
  );
  expect(
    screen.getByText(/Альбом · Текущее издание используется/),
  ).toBeVisible();
  expect(screen.queryByText(/Не все последствия подтверждены/)).toBeNull();
  expect(
    screen.getByRole("button", { name: "Подтвердить замену" }),
  ).toBeDisabled();
  rerender(
    <TrackProviderRefreshView
      rematch={{
        ...data,
        editions: [],
        positions: [assigned],
        preview: {
          summary: "Catalogue",
          pairs: [],
          blockers: [
            { position_id: nilUUID, code: "edition_owned" },
            { position_id: assigned.id, code: "track_unavailable" },
            { position_id: assigned.id, code: "internal_reason" },
          ],
        },
      }}
    />,
  );
  expect(
    screen.getByText(/Album · The edition belongs to another album/),
  ).toBeVisible();
  expect(
    screen.getByText(/Disc 1 · Track 1 · Edition track unavailable/),
  ).toBeVisible();
  expect(screen.getByText(/Details are unavailable/)).toBeVisible();
  expect(screen.queryByText(/internal_reason/)).toBeNull();
  expect(
    screen.getByRole("button", { name: "Confirm replacement" }),
  ).toBeDisabled();
  expect(data.onConfirm).not.toHaveBeenCalled();
  rerender(
    <TrackProviderRefreshView
      rematch={{
        ...data,
        locale: "ru",
        editions: [],
        positions: [{ ...assigned, canAssignManual: true }],
      }}
    />,
  );
  vi.mocked(data.onSelect).mockClear();
  fireEvent.click(
    screen.getByRole("button", { name: "Назначить эту пару вручную" }),
  );
  expect(data.onSelect).toHaveBeenCalledOnce();
  expect(data.onSelect).toHaveBeenLastCalledWith(
    assigned.id,
    assigned.selectedTargetId,
  );
  rerender(
    <TrackProviderRefreshView
      rematch={{
        ...data,
        locale: "ru",
        editions: [],
        positions: [assigned],
        preview: {
          summary: "Каталог",
          token: "b".repeat(64),
          blockers: [],
          pairs: [
            { ...impact, before: impact.after, assignmentBefore: "automatic" },
          ],
        },
      }}
    />,
  );
  expect(screen.getByText(/Автоматическое → ручное/)).toBeVisible();
  expect(
    screen.getByRole("button", { name: "Подтвердить замену" }),
  ).toBeEnabled();
  rerender(
    <TrackProviderRefreshView
      issue="Not found"
      rematch={{
        ...data,
        positions: [{ ...position, selectedTargetId: "target" }],
        preview: { summary: "Replacement edition" },
      }}
    />,
  );
  expect(screen.getByText(/Local files, CURRENT/)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Confirm replacement" }));
  expect(data.onConfirm).toHaveBeenCalledOnce();
});

it("shows localized progress and prevents dismissal while busy", async () => {
  const data = { ...model(), locale: "ru" as const };
  const { rerender } = render(
    <TrackProviderRefreshView issue="Проблема" rematch={data} />,
  );
  fireEvent.click(
    screen.getByRole("button", { name: "Перепривязать издание" }),
  );
  rerender(
    <TrackProviderRefreshView
      issue="Проблема"
      rematch={{ ...data, busy: true }}
    />,
  );
  expect(screen.getByRole("status")).toHaveTextContent("Выполняется");
  expect(screen.getByRole("button", { name: "Отмена" })).toBeDisabled();
  const uncertain = {
    ...data,
    positions: (data.positions ?? []).map((row) => ({
      ...row,
      selectedTargetId: "target",
    })),
    preview: { summary: "Checked", retryConfirmation: true },
  };
  rerender(<TrackProviderRefreshView rematch={uncertain} />);
  expect(screen.getByRole("alert")).toHaveTextContent("Результат неизвестен");
  expect(
    screen.getByRole("button", { name: "Предпросмотр замены" }),
  ).toBeDisabled();
  fireEvent.click(
    screen.getByRole("button", { name: "Повторить подтверждение" }),
  );
  expect(data.onConfirm).toHaveBeenCalledOnce();
  for (const invalid of [{ error: "Unavailable" }, { stale: true }]) {
    rerender(
      <TrackProviderRefreshView rematch={{ ...uncertain, ...invalid }} />,
    );
    expect(screen.queryByText("Повторить подтверждение")).toBeNull();
  }
  const onConfirm = vi
    .fn<AlbumReviewModel["onConfirm"]>()
    .mockResolvedValue("confirmed");
  const onRefresh = vi
    .fn<AlbumReviewModel["onRefresh"]>()
    .mockResolvedValue(undefined);
  const retry = vi.fn();
  const source: MetadataSourceData = {
    album: { disabled: false, choices: [], choose: vi.fn() },
    tracks: [],
    receipt: { status: "saved", summary: "Northbound · Local", updated: 1 },
  };
  const albumReview: AlbumReviewModel = {
    revision: "before",
    reason: "assignment_unconfirmed",
    positions: [{ id: "north-t3", label: "03 · Northbound" }],
    editions: [{ id: "other", label: "Orbit", current: false }],
    loadFailed: false,
    onConfirm,
    onRefresh,
  };
  const overview = {
    libraryHref: "#/library",
    heading: {
      title: "Northern Lines",
      artwork: {},
      counts: { positions: 1, published: 1 },
    },
    credentials: [],
    media: [],
    providerRefresh: { albumReview },
  };
  for (const review of [
    { status: "loading" },
    { status: "error", retry },
  ] as const) {
    rerender(
      <ReleaseOverviewView
        {...overview}
        locale="ru"
        metadataSource={{ ...source, review }}
      />,
    );
    expect(screen.queryByText("Подтвердить сопоставление")).toBeNull();
    expect(screen.queryByText(/Обновлено файлов/)).toBeNull();
  }
  fireEvent.click(screen.getByRole("button", { name: "Повторить чтение" }));
  expect(retry).toHaveBeenCalledOnce();
  const hash = window.location.hash;
  rerender(
    <ReleaseOverviewView
      {...overview}
      locale="ru"
      providerRefresh={{ albumReview: { ...albumReview, revision: "fresh" } }}
      metadataSource={{ ...source, review: { status: "waiting" } }}
    />,
  );
  expect(screen.getByText(/Установка ожидает разбора/)).toBeVisible();
  expect(screen.queryByText(/Обновлено файлов/)).toBeNull();
  const open = screen.getByRole("button", {
    name: "Перейти к разбору альбома",
  });
  fireEvent.click(open);
  expect(window.location.hash).toBe(hash);
  expect(screen.queryByText("Orbit")).toBeNull();
  fireEvent.click(
    screen.getByRole("button", { name: "Отложить без подтверждения" }),
  );
  expect(onConfirm).not.toHaveBeenCalled();
  fireEvent.click(open);
  fireEvent.click(
    screen.getByRole("button", { name: "Подтвердить сопоставление" }),
  );
  await waitFor(() => expect(onRefresh).toHaveBeenCalledOnce());
  expect(onConfirm).toHaveBeenCalledWith();
  expect(source.album.choose).not.toHaveBeenCalled();
  rerender(
    <ReleaseOverviewView
      {...overview}
      locale="en"
      metadataSource={{ ...source, review: { status: "clear" } }}
    />,
  );
  expect(screen.getByText(/No active review/)).toBeVisible();
  expect(screen.queryByText(/Files updated|Confirm matching/)).toBeNull();
  const dismiss = vi.fn();
  rerender(
    <ReleaseOverviewView
      {...overview}
      locale="en"
      metadataSource={{
        ...source,
        review: { status: "clear" },
        installation: { dismiss },
      }}
    />,
  );
  expect(screen.queryByText("Preview installation")).toBeNull();
  fireEvent.click(
    screen.getByRole("button", { name: "Close without installing" }),
  );
  expect(dismiss).toHaveBeenCalledOnce();
  expect(source.album.choose).not.toHaveBeenCalled();
  const receipt = { status: "saved" as const, summary: "Northbound" };
  rerender(<CommandReceipt locale="en" receipt={receipt} />);
  expect(screen.queryByText(/Files unchanged|Files updated/)).toBeNull();
  rerender(
    <CommandReceipt
      locale="en"
      receipt={{ ...receipt, changed: 0, new_manual: 1 }}
    />,
  );
  expect(screen.getByRole("status")).toHaveTextContent("Matches changed · 0");
  expect(screen.getByRole("status")).toHaveTextContent(
    "New manual assignments · 1",
  );
  expect(screen.queryByText(/Files unchanged|Files updated/)).toBeNull();
  rerender(
    <CommandReceipt
      locale="ru"
      receipt={{ ...receipt, changed: 1, new_manual: 0 }}
    />,
  );
  expect(screen.getByRole("status")).toHaveTextContent(
    "Изменено соответствий · 1",
  );
  expect(screen.getByRole("status")).toHaveTextContent(
    "Новых ручных назначений · 0",
  );
  expect(screen.queryByText(/Файлы не изменены|Обновлено файлов/)).toBeNull();
  rerender(<CommandReceipt locale="en" receipt={{ ...receipt, updated: 0 }} />);
  expect(screen.getByText(/Files unchanged/)).toBeVisible();
  rerender(
    <CommandReceipt
      locale="en"
      receipt={{ status: "saved", summary: "Northern Lines", queued: 0 }}
    />,
  );
  expect(screen.getByText(/Registered for installation/)).toBeVisible();
  expect(screen.queryByText(/Files unchanged|Files updated/)).toBeNull();
});
