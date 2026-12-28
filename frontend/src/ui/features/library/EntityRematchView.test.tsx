import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import {
  type EntityRematchModel,
  EntityRematchView,
} from "./EntityRematchView";
import { completeIdentity, type IdentityPreview } from "./RecordingIdentity";

it("shows the exact verified candidate before allowing confirmation", () => {
  const model: EntityRematchModel = {
    locale: "ru",
    kind: "recording",
    input: "",
    busy: false,
    onChange: vi.fn(),
    onLoad: vi.fn(),
    onConfirm: vi.fn(),
    onDismiss: vi.fn(),
  };
  const { rerender } = render(<EntityRematchView {...model} />);
  fireEvent.click(screen.getByText("Сменить идентичность записи"));
  expect(screen.queryByText("Подтвердить замену")).toBeNull();
  rerender(
    <EntityRematchView
      {...model}
      candidate={{ label: "Точное название", mbid: "candidate-mbid" }}
    />,
  );
  expect(screen.getByText("Точное название")).toBeTruthy();
  expect(screen.getByText("candidate-mbid")).toBeTruthy();
  expect(screen.getByText("Подтвердить смену записи")).toBeDisabled();
  const projection = { relative_path: "album/track.flac", tags: { GENRE: [] } };
  const intent = {
    release_id: crypto.randomUUID(),
    recording_id: crypto.randomUUID(),
    provider: "local" as const,
    current_id: crypto.randomUUID(),
    target_id: crypto.randomUUID(),
  };
  const pair = {
    provider: "local",
    edition_id: crypto.randomUUID(),
    provider_track_id: crypto.randomUUID(),
  };
  const plan: IdentityPreview = {
    ...intent,
    current: { namespace: "local", id: intent.current_id, label: "Первая" },
    target: { namespace: "local", id: intent.target_id, label: "Вторая" },
    method_before: "manual",
    needs_approval: true,
    complete: true,
    token: "a1".repeat(32),
    affected_positions: 1,
    affected_releases: 1,
    blockers: [],
    positions: [
      {
        release_id: intent.release_id,
        position_id: crypto.randomUUID(),
        track_id: crypto.randomUUID(),
        recording_id: intent.recording_id,
        medium: 1,
        position: 1,
        live: pair,
        album: pair,
        pin: null,
        effective: pair,
        published: true,
        origin_unknown: true,
        current: {
          ...projection,
          output_epoch: crypto.randomUUID(),
          generation: crypto.randomUUID(),
          source: null,
        },
        pending: false,
        pending_source: null,
        pending_proven: false,
        provider_recording: {
          namespace: "local",
          id: intent.current_id,
          label: "Первая",
        },
        recording_bound_before: true,
        recording_bound_after: false,
        effects: {
          complete: true,
          file: "unchanged",
          before: projection,
          after: projection,
        },
      },
    ],
  };
  expect(completeIdentity(plan, intent)).toBe(true);
  expect(completeIdentity(plan)).toBe(false);
  expect(
    completeIdentity(
      { ...plan, method_before: "automatic", needs_approval: false },
      intent,
    ),
  ).toBe(true);
  for (const patch of [
    { release_id: crypto.randomUUID() },
    { recording_id: crypto.randomUUID() },
    { current_id: crypto.randomUUID() },
    { target_id: crypto.randomUUID() },
    { provider: "musicbrainz" as const },
  ])
    expect(completeIdentity(plan, { ...intent, ...patch })).toBe(false);
  for (const invalid of [
    { token: "A".repeat(64) },
    { token: "1".repeat(63) },
    { needs_approval: false },
    { method_before: "automatic", needs_approval: true },
    { method_before: "", needs_approval: false },
    { method_before: "other", needs_approval: false },
    { current: { ...plan.current, label: "  " } },
    { target: { ...plan.target, label: "\t" } },
    { target: { ...plan.target, id: crypto.randomUUID() } },
    { current: { ...plan.current, namespace: "musicbrainz" } },
  ])
    expect(
      completeIdentity({ ...plan, ...invalid } as IdentityPreview, intent),
    ).toBe(false);
  const row = plan.positions[0];
  expect(
    completeIdentity(
      {
        ...plan,
        positions: [
          {
            ...row,
            live: null,
            album: null,
            effective: null,
            provider_recording: null,
            recording_bound_before: false,
          },
        ],
      },
      intent,
    ),
  ).toBe(true);
  if (!row.current || !row.provider_recording)
    throw new Error("Missing DTO fields");
  for (const patch of [
    { output_epoch: 1 },
    { generation: 1 },
    { relative_path: null },
    { relative_path: " " },
    { output_epoch: "00000000-0000-0000-0000-000000000000" },
    { generation: "invalid" },
  ]) {
    const invalid = structuredClone(plan);
    Object.assign(invalid.positions[0].current ?? {}, patch);
    expect(completeIdentity(invalid, intent)).toBe(false);
  }
  for (const invalid of [
    { ...row, recording_id: crypto.randomUUID() },
    { ...row, position_id: "p" },
    { ...row, provider_recording: null },
    { ...row, live: { ...pair, provider: "Local" } },
    { ...row, provider_recording: { ...row.provider_recording, label: "  " } },
    { ...row, current: null },
    { ...row, origin_unknown: false },
    { ...row, pending: true },
    { ...row, effects: { ...row.effects, complete: false } },
    { ...row, effects: { ...row.effects, after: null } },
  ])
    expect(completeIdentity({ ...plan, positions: [invalid] }, intent)).toBe(
      false,
    );
  const change = vi.fn();
  const checked = {
    ...model,
    intent,
    candidate: { label: "Точное название" },
    preview: plan,
    manual: { accepted: false, change },
  };
  rerender(<EntityRematchView {...checked} />);
  expect(screen.getByText(/происхождение неизвестно/)).toBeVisible();
  expect(screen.getByText("Подтвердить смену записи")).toBeDisabled();
  fireEvent.click(screen.getByRole("checkbox"));
  expect(change).toHaveBeenCalledWith(true);
  const approved = { ...checked, manual: { accepted: true, change } };
  rerender(
    <EntityRematchView
      {...approved}
      intent={{ ...intent, target_id: crypto.randomUUID() }}
    />,
  );
  expect(screen.getByText("Подтвердить смену записи")).toBeDisabled();
  const lookup = vi.fn();
  const blocked = {
    ...plan,
    token: undefined,
    blockers: [
      {
        code: "target_unverified",
        release_id: "00000000-0000-0000-0000-000000000000",
        position_id: "00000000-0000-0000-0000-000000000000",
      },
    ],
  };
  const changed: IdentityPreview = {
    ...blocked,
    method_before: "",
    complete: false,
    blockers: [{ ...blocked.blockers[0], code: "binding_changed" }],
  };
  for (const locale of ["ru", "en"] as const) {
    rerender(
      <EntityRematchView
        {...approved}
        locale={locale}
        preview={changed}
        input="selected"
        alternatives={[
          { id: "selected", label: "Local · 01 · Первая → Вторая" },
          { id: "other", label: "Local · 02 · Still Water" },
        ]}
      />,
    );
    const select = screen.getByRole("combobox");
    expect(select).toHaveValue("selected");
    expect(select).toHaveDisplayValue(
      locale === "ru" ? "Выбор устарел" : "Selection out of date",
    );
    expect(
      screen.getByText(
        locale === "ru" ? "Связь изменилась" : "Binding changed",
      ),
    ).toBeVisible();
    expect(screen.queryByText(/→|Первая|Вторая|Точное название/)).toBeNull();
    expect(screen.queryByRole("checkbox")).toBeNull();
    expect(
      screen.getByText(
        locale === "ru"
          ? "Подтвердить смену записи"
          : "Confirm identity change",
      ),
    ).toBeDisabled();
    expect(select).toBeEnabled();
    fireEvent.change(select, { target: { value: "other" } });
    expect(model.onChange).toHaveBeenLastCalledWith("other");
  }
  rerender(
    <EntityRematchView {...checked} preview={blocked} onLookup={lookup} />,
  );
  expect(screen.queryByText(/Загрузить карточку/)).toBeNull();
  const mb = { ...intent, provider: "musicbrainz" as const };
  rerender(
    <EntityRematchView
      {...model}
      intent={mb}
      preview={{
        ...blocked,
        ...mb,
        current: { ...plan.current, namespace: mb.provider },
        target: { ...plan.target, namespace: mb.provider },
      }}
      onLookup={lookup}
    />,
  );
  fireEvent.click(screen.getByText("Загрузить карточку записи MusicBrainz"));
  const read = vi.fn();
  const operation_id = crypto.randomUUID();
  rerender(
    <EntityRematchView
      {...model}
      input="selection"
      locale="en"
      intent={mb}
      operation={{ operation_id, state: "running", read }}
    />,
  );
  expect(screen.getByText("Check candidate")).toBeDisabled();
  fireEvent.click(screen.getByText("Check lookup status"));
  expect(read).toHaveBeenCalledWith(operation_id);
  expect(lookup).toHaveBeenCalledOnce();
  rerender(
    <EntityRematchView
      {...approved}
      preview={{
        ...plan,
        blockers: [
          {
            release_id: intent.release_id,
            position_id: row.position_id,
            code: "unsupported_code",
          },
        ],
      }}
    />,
  );
  expect(screen.queryByText(/unsupported_code/)).toBeNull();
  expect(screen.getByText("Подтвердить смену записи")).toBeDisabled();
  rerender(<EntityRematchView {...approved} />);
  fireEvent.click(screen.getByText("Подтвердить смену записи"));
  expect(model.onConfirm).toHaveBeenCalledOnce();
  const artist = {
    ...model,
    kind: "artist" as const,
    candidate: { label: "Исполнитель", mbid: "artist-mbid" },
    onConfirm: vi.fn(),
  };
  rerender(<EntityRematchView {...artist} />);
  fireEvent.click(screen.getByText("Перепривязать исполнителя"));
  expect(screen.getByText("artist-mbid")).toBeVisible();
  fireEvent.click(screen.getByText("Подтвердить замену"));
  expect(artist.onConfirm).toHaveBeenCalledOnce();
});
