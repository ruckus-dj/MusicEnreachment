import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useLayoutEffect, useRef, useState } from "react";
import { createUUID } from "../../api/client/uuid";
import {
  confirmMetadataSource,
  getGetMetadataSourceQueryKey,
  getMetadataSourceReceipt,
  prepareMetadataSourceLyrics,
  previewMetadataSource,
  useGetMetadataSource,
} from "../../api/generated/client";
import type {
  BoundMetadataEdition,
  MetadataSource,
  MetadataSourceChange,
  MetadataSourceCommand,
  MetadataSourceConfirmation,
  MetadataSourcePreview,
} from "../../api/generated/client.schemas";
import type {
  MetadataSourceData,
  MetadataSourceModel,
  SourceChange,
  SourcePreview,
} from "../../ui/features/library/MetadataSource";
import { catalogName } from "../editionSearch";
import { isUuid } from "./libraryRoute";

function edition(item: BoundMetadataEdition) {
  return {
    id: item.provider_release_id,
    provider: catalogName(item.code),
    title: item.title,
  };
}

const nil = "00000000-0000-0000-0000-000000000000";

function sourceChange(change: MetadataSourceChange): SourceChange {
  const normalize = ({
    effective,
    saved,
    pinned,
  }: MetadataSourceChange["before"]) => ({
    effective: effective ?? null,
    saved: saved ?? null,
    pinned,
  });
  return {
    position_id: change.position_id,
    before: normalize(change.before),
    after: normalize(change.after),
  };
}

type Draft = {
  command: MetadataSourceCommand;
  plan: MetadataSourcePreview;
  accepted: boolean;
  stale: boolean;
  changedTarget: boolean;
  installation?: boolean;
  onSaved?: () => void;
};
type State = {
  closed?: boolean;
  missing?: boolean;
  busy?: boolean;
  draft?: Draft;
  feedback?: MetadataSourceData["feedback"];
  pending?: Pending[];
  onSaved?: () => void;
  result?: MetadataSourceConfirmation;
  installed?: MetadataSourceCommand;
  rejected?: boolean;
  confirmationBusy?: boolean;
};

const digest = /^[0-9a-f]{64}$/;
type Pending = Pick<
  MetadataSourceConfirmation,
  "release_id" | "request_id" | "token"
> & {
  command?: MetadataSourceCommand;
};
const inMemory = new Map<string, Pending[]>();

// A confirm can outlive its screen. Only notify on proven success or refusal.
const outcomeListeners = new Set<
  (
    request: Pending,
    result?: MetadataSourceConfirmation,
    busy?: boolean,
  ) => void
>();

function pendingKey(release: string) {
  return `metadata-source:${release}`;
}

function pendingRequests(release: string): Pending[] {
  const known = inMemory.get(release);
  if (known) return known;
  try {
    const items = JSON.parse(
      sessionStorage.getItem(pendingKey(release)) ?? "[]",
    );
    if (Array.isArray(items))
      return items.filter(
        (item) =>
          item?.release_id === release &&
          typeof item.request_id === "string" &&
          isUuid(item.request_id) &&
          item.request_id !== nil &&
          typeof item.token === "string" &&
          digest.test(item.token),
      );
  } catch {
    // In-flight recovery also works when session storage is disabled.
  }
  return [];
}

function remember(request: Pending, finished = false) {
  const key = pendingKey(request.release_id);
  const items = pendingRequests(request.release_id).filter(
    (item) => !matches(item, request),
  );
  if (!finished) items.push(request);
  if (items.length) inMemory.set(request.release_id, items);
  else inMemory.delete(request.release_id);
  try {
    if (items.length) sessionStorage.setItem(key, JSON.stringify(items));
    else sessionStorage.removeItem(key);
  } catch {
    // A storage failure cannot change the result of a command.
  }
}

function matches(result: Pending, request: Pending) {
  return (
    result?.release_id === request.release_id &&
    result.request_id === request.request_id &&
    result.token === request.token
  );
}

function confirmed(result: MetadataSourceConfirmation, request: Pending) {
  return (
    matches(result, request) &&
    Number.isSafeInteger(result.queued) &&
    result.queued >= 0
  );
}

async function receipt(request: Pending) {
  try {
    const response = await getMetadataSourceReceipt(
      request.release_id,
      request.request_id,
      { cache: "no-store" },
    );
    if (response.status === 200 && confirmed(response.data, request))
      return { result: response.data };
    return { missing: response.status === 404 };
  } catch {
    // A missing receipt is not evidence that the transaction rolled back.
    return { missing: false };
  }
}

function reason(code: string): SourcePreview["rows"][number]["reason"] {
  switch (code) {
    case "manual_override":
    case "manual_fields":
    case "protected_tags":
      return "protected";
    case "path_conflict":
    case "publication_in_progress":
      return "occupied";
    case "projection_unavailable":
    case "incomplete_projection":
      return "pairProjection";
    default:
      return "missing";
  }
}

function confirmationBlocked(plan: MetadataSourcePreview) {
  return Boolean(
    plan.blockers?.length ||
      plan.file_diff?.some((file) => file.lyrics.effect === "pending"),
  );
}

function lyricsPreparation({ plan, stale }: Draft) {
  if (stale || plan.blockers?.length) return;
  const retry = plan.file_diff?.some(
    ({ lyrics }) => lyrics.state === "failed" && lyrics.retryable,
  );
  if (
    retry ||
    plan.file_diff?.some(({ lyrics }) => lyrics.state === "needsPreparation")
  )
    return { token: plan.token, retry };
}

function describe(source: MetadataSource, draft: Draft) {
  const { plan, command } = draft;
  const tracks = new Map(
    (source.tracks ?? []).map((track) => [track.id, track]),
  );
  const label = (id: string) => {
    const track = tracks.get(id);
    return track
      ? `${track.medium}.${track.displayed_number.trim() || track.position} · ${track.title}`
      : id;
  };
  function info(key: SourceChange["after"]["effective"] | undefined) {
    const id = key?.provider_release_id;
    const choice = source.album.choices?.find(
      (item) => item.edition.provider_release_id === id,
    );
    return choice
      ? edition(choice.edition)
      : { provider: key ? catalogName(key.provider) : "", title: id ?? "—" };
  }
  const sourceLabel = (state: SourceChange["after"]) => {
    if (!state.effective) return null;
    const item = info(state.effective);
    const track = state.effective.provider_track_id;
    return `${item.provider} · ${item.title}${track === nil ? "" : ` · ${track}`}`;
  };
  const changes = new Map(
    (plan.affected ?? []).map((change) => [
      change.position_id,
      sourceChange(change),
    ]),
  );
  if (command.position_id && plan.selection.position_id === command.position_id)
    changes.set(command.position_id, sourceChange(plan.selection));
  const hidden_album_changes = (plan.hidden_album_changes ?? [])
    .map(sourceChange)
    .map((change) => ({
      ...change,
      label: label(change.position_id),
      from: sourceLabel(change.before),
      to: sourceLabel(change.after),
    }));
  const files = new Map(
    (plan.file_diff ?? []).map((file) => [file.position_id, file]),
  );
  const blockers = new Map(
    (plan.blockers ?? []).map((item) => [item.position_id, item.reason]),
  );
  const rows: SourcePreview["rows"] = [];
  for (const [id, change] of changes) {
    const file = files.get(id);
    const blocker = blockers.get(id);
    rows.push({
      id,
      label: label(id),
      change,
      from: sourceLabel(change.before) ?? "—",
      to: sourceLabel(change.after) ?? "—",
      lyrics: file?.lyrics,
      tags: Object.entries(file?.tags ?? {}).map(([name, tag]) => ({
        name,
        before: tag.before,
        after: tag.after,
        removed: tag.after?.length === 0,
      })),
      incomplete:
        blocker === "incomplete_coverage" ||
        blocker === "incomplete_projection" ||
        change.after.effective?.provider_track_id === nil,
      path:
        file && file.before_path !== file.after_path
          ? { before: file.before_path, after: file.after_path }
          : undefined,
      originUnknown: file?.origin_unknown,
      reason: blocker
        ? reason(blocker)
        : !file && !plan.blockers?.length
          ? "unpublished"
          : undefined,
    });
  }
  return {
    token: plan.token,
    active_review: plan.active_review,
    hidden_album_changes,
    installation: draft.installation,
    target: info(plan.selection.after.effective),
    scope: command.position_id ? label(command.position_id) : undefined,
    pin: command.action === "pin",
    stale: draft.stale || draft.changedTarget,
    changedTarget: draft.changedTarget,
    blocked: confirmationBlocked(plan),
    rows,
  };
}

export type SourceOutcome = "idle" | "pending" | "saved" | "rejected";

export function useMetadataSource(
  releaseId: string,
  enabled: boolean,
  onChanged: (status: SourceOutcome) => void,
  matchingReview: MetadataSourceData["review"],
): MetadataSourceModel | undefined {
  const client = useQueryClient();
  const query = useGetMetadataSource(releaseId, {
    query: { enabled, retry: false },
    fetch: { cache: "no-store" },
  });
  const changed = useRef(onChanged);
  changed.current = onChanged;
  const [state, setState] = useState<State>({});
  const active = useRef<State>(state);

  const update = useCallback((next: State) => {
    active.current = next;
    setState(next);
  }, []);

  useLayoutEffect(() => {
    const pending = enabled ? pendingRequests(releaseId) : [];
    const initial = { busy: pending.length > 0 };
    update(initial);
    let recovering = pending;
    let recovered: MetadataSourceConfirmation | undefined;
    let installed: MetadataSourceCommand | undefined;
    async function refreshSource() {
      const filters = {
        queryKey: getGetMetadataSourceQueryKey(releaseId),
        exact: true,
      };
      // Invalidation alone can reuse a first GET started before the write.
      await client.cancelQueries(filters);
      await client.invalidateQueries(filters);
    }
    function onOutcome(
      request: Pending,
      result?: MetadataSourceConfirmation,
      confirmationBusy?: boolean,
    ) {
      if (request.release_id !== releaseId) return;
      const current = active.current;
      const requests = current === initial ? recovering : current.pending;
      if (!requests) return;
      const remaining = requests.filter((item) => !matches(item, request));
      if (remaining.length === requests.length) return;
      if (result) {
        installed = request.command;
        remember(request, true);
        void refreshSource();
      }
      if (current === initial) {
        recovering = remaining;
        recovered = result ?? recovered;
        if (remaining.length) return;
      }
      const saved =
        current === initial ? recovered : (result ?? current.result);
      if (remaining.length) {
        update({
          ...current,
          busy: false,
          pending: remaining,
          result: saved,
          installed,
        });
      } else if (saved) {
        update({ feedback: "saved", result: saved, installed });
        changed.current("saved");
      } else {
        update({ rejected: true, confirmationBusy });
        changed.current("rejected");
      }
    }
    if (enabled) changed.current(pending.length ? "pending" : "idle");
    if (pending.length) {
      outcomeListeners.add(onOutcome);
      void Promise.all(pending.map(receipt)).then((results) => {
        if (active.current !== initial) return;
        const remaining = recovering.filter((item) => {
          const { result } = results[pending.indexOf(item)];
          if (!result) return true;
          remember(item, true);
          installed = item.command;
          recovered = result;
          return false;
        });
        const result = recovered;
        update(
          remaining.length
            ? {
                pending: remaining,
                result,
                installed,
                missing: results[pending.indexOf(remaining[0])].missing,
              }
            : { feedback: "saved", result, installed },
        );
        if (!result) return;
        if (remaining.length < recovering.length) void refreshSource();
        if (!remaining.length) changed.current("saved");
      });
    }
    return () => {
      outcomeListeners.delete(onOutcome);
      active.current = {};
    };
  }, [client, enabled, releaseId, update]);

  if (!enabled || query.isPending) return;
  if (
    query.isError ||
    query.data?.status !== 200 ||
    !digest.test(query.data.data.token)
  ) {
    return { retry: () => void query.refetch() };
  }
  const source = query.data.data;
  const busy = Boolean(state.busy || state.pending?.length || query.isFetching);

  async function read(id: string) {
    const [request, ...remaining] = state.pending ?? [];
    if (
      !request ||
      request.request_id !== id ||
      state.busy ||
      active.current !== state
    )
      return;
    const loading = { ...state, busy: true };
    update(loading);
    const { result, missing } = await receipt(request);
    if (active.current !== loading) return;
    if (!result) {
      update({ ...state, missing });
      return;
    }
    remember(request, true);
    update(
      remaining.length
        ? { pending: remaining, result, installed: request.command }
        : { feedback: "saved", result, installed: request.command },
    );
    void query.refetch();
    if (!remaining.length) changed.current("saved");
    state.onSaved?.();
  }

  async function review(
    command: MetadataSourceCommand,
    onSaved?: () => void,
    preparation?: { token: string; retry?: boolean },
    installation = false,
  ) {
    if (busy || active.current !== state) return;
    // A closed draft may belong to a different position or edition.
    const previousDraft =
      state.draft?.command === command ? state.draft : undefined;
    const draft = previousDraft && {
      ...previousDraft,
      plan: { ...previousDraft.plan, token: "" },
      accepted: false,
      stale: true,
    };
    const previousResult = { result: state.result, installed: state.installed };
    const loading = { ...previousResult, busy: true, draft };
    update(loading);
    try {
      if (preparation) {
        const prepared = await prepareMetadataSourceLyrics(releaseId, {
          ...command,
          ...preparation,
        });
        if (active.current !== loading) return;
        if (prepared.status !== 202) {
          update({
            ...previousResult,
            draft,
            feedback: prepared.status === 409 ? "conflict" : "uncertain",
          });
          return;
        }
      }
      const response = await previewMetadataSource(releaseId, command);
      if (active.current !== loading) return;
      if (response.status !== 200 || !digest.test(response.data.token))
        throw new Error("Invalid metadata source preview");
      const plan = response.data;
      if (
        plan.intent.release_id !== releaseId ||
        plan.intent.position_id !== (command.position_id ?? nil) ||
        plan.intent.provider_release_id !== (command.provider_release_id ?? nil)
      )
        throw new Error("Metadata source intent mismatch");
      const previous = previousDraft?.plan.selection.after.effective;
      const target = plan.selection.after.effective;
      update({
        ...previousResult,
        draft: {
          command,
          plan,
          installation,
          onSaved,
          stale: false,
          accepted: false,
          changedTarget: Boolean(
            previousDraft &&
              (previous?.provider !== target?.provider ||
                previous?.provider_release_id !== target?.provider_release_id ||
                previous?.provider_track_id !== target?.provider_track_id),
          ),
        },
      });
    } catch {
      if (active.current === loading)
        update({ ...previousResult, feedback: "uncertain", draft });
    }
  }

  async function confirm(draft: Draft) {
    const { plan, command, accepted } = draft;
    if (
      busy ||
      active.current !== state ||
      state.confirmationBusy ||
      draft.stale ||
      draft.changedTarget ||
      confirmationBlocked(plan) ||
      (plan.requires_full_projection && !accepted)
    )
      return;
    const request = {
      command,
      release_id: releaseId,
      request_id: createUUID(),
      token: plan.token,
    };
    const saving = { draft, busy: true };
    update(saving);
    changed.current("pending");
    remember(request);
    let result: MetadataSourceConfirmation | undefined;
    let confirmationBusy = false;
    let conflict = false;
    let rejected = false;
    try {
      const response = await confirmMetadataSource(releaseId, {
        ...command,
        request_id: request.request_id,
        token: request.token,
        allow_full_projection: plan.requires_full_projection && accepted,
      });
      conflict = response.status === 409;
      confirmationBusy =
        response.status === 503 &&
        response.data?.detail === "metadata source is busy";
      rejected =
        conflict ||
        confirmationBusy ||
        [400, 404, 422].includes(response.status);
      if (response.status === 200 && confirmed(response.data, request))
        result = response.data;
    } catch {
      // Read the receipt below. Never repeat a write after losing its response.
    }
    let missing = false;
    if (!result && !rejected) {
      const readBack = await receipt(request);
      result = readBack.result;
      missing = Boolean(readBack.missing);
    }
    if (rejected) remember(request, true);
    if (result || rejected)
      for (const notify of outcomeListeners)
        notify(request, result, confirmationBusy);
    if (active.current !== saving) return;
    if (!result && !rejected) {
      update({ pending: [request], missing, onSaved: draft.onSaved });
      return;
    }
    if (result) remember(request, true);
    update(
      result
        ? { feedback: "saved", result, installed: command }
        : {
            rejected: true,
            confirmationBusy,
            feedback: conflict ? "conflict" : undefined,
            draft: { ...draft, stale: !confirmationBusy, accepted: false },
          },
    );
    // The receipt is historical. Read the actual selection and review independently.
    void query.refetch();
    changed.current(result ? "saved" : "rejected");
    if (result) draft.onSaved?.();
  }

  function control(value: MetadataSource["album"], positionId?: string) {
    return {
      coverageGap: Boolean(
        positionId &&
          value.current &&
          !value.choices?.some(
            (item) =>
              item.edition.provider_release_id ===
                value.current?.provider_release_id && item.covered,
          ),
      ),
      current: value.current ? edition(value.current) : undefined,
      pinned: value.pinned,
      disabled: value.disabled,
      busy,
      choices: (value.choices ?? []).map((item) => ({
        id: item.edition.provider_release_id,
        edition: edition(item.edition),
        unavailable: item.unavailable,
        covered: item.covered,
        saved: item.saved,
      })),
      choose: (id: string, onSaved?: () => void) =>
        void review(
          {
            ...(positionId === undefined
              ? { scope: "album" }
              : { scope: "position", position_id: positionId }),
            ...(id === ""
              ? { action: "unpin" }
              : { action: "pin", provider_release_id: id }),
          },
          onSaved,
        ),
    };
  }

  const { draft, result, pending, installed } = state;
  const selection =
    installed?.scope === "position"
      ? source.tracks?.find((track) => track.id === installed.position_id)
      : source.album;
  function installation(): MetadataSourceData["installation"] {
    if (!result?.queued || !installed || busy || draft) return;
    if (
      !selection ||
      selection.pinned !== installed.provider_release_id ||
      (installed.scope === "position" && !installed.position_id)
    )
      return {
        dismiss: () => {
          if (active.current === state)
            update({ ...state, installed: undefined });
        },
      };
    const command: MetadataSourceCommand = {
      ...(installed.scope === "position"
        ? { scope: "position", position_id: installed.position_id }
        : { scope: "album" }),
      ...(selection.pinned
        ? { action: "pin", provider_release_id: selection.pinned }
        : { action: "unpin" }),
    };
    return { preview: () => void review(command, undefined, undefined, true) };
  }
  const preparation = !busy && draft && lyricsPreparation(draft);
  return {
    installation: installation(),
    resume:
      state.closed && draft
        ? () => {
            if (!busy && active.current === state)
              update({ ...state, closed: false });
          }
        : undefined,
    feedback: state.feedback,
    review: result ? matchingReview : undefined,
    receipt: pending?.[0]
      ? {
          status: "unknown",
          id: pending[0].request_id,
          release_id: releaseId,
          notFound: state.missing,
          read: (id) => void read(id),
        }
      : result
        ? {
            status: "saved",
            summary: {
              en: "Metadata source saved",
              ru: "Источник метаданных сохранён",
            },
            request_id: result.request_id,
            release_id: result.release_id,
            token: result.token,
            queued: result.queued,
          }
        : state.rejected
          ? {
              status: "rejected",
              reason: state.confirmationBusy ? "busy" : undefined,
            }
          : undefined,
    preview:
      !state.closed && draft
        ? {
            ...describe(source, draft),
            confirmationBusy: state.confirmationBusy,
            close: () => {
              if (!busy && active.current === state)
                update({
                  ...state,
                  closed: true,
                  draft: { ...draft, accepted: false },
                });
            },
            cancel: () => {
              if (!busy && active.current === state)
                update({ result, installed });
            },
            refresh: () =>
              void review(
                draft.command,
                draft.onSaved,
                undefined,
                draft.installation,
              ),
            prepareLyrics: preparation
              ? () =>
                  void review(
                    draft.command,
                    draft.onSaved,
                    preparation,
                    draft.installation,
                  )
              : undefined,
            confirm: () => void confirm(draft),
            fullReplacement: draft.plan.requires_full_projection
              ? {
                  accepted: draft.accepted,
                  change: (accepted) => {
                    if (
                      !busy &&
                      !state.confirmationBusy &&
                      !draft.stale &&
                      active.current === state
                    )
                      update({ ...state, draft: { ...draft, accepted } });
                  },
                }
              : undefined,
          }
        : undefined,
    album: control(source.album),
    tracks: (source.tracks ?? []).map((track) => ({
      ...control(track, track.id),
      id: track.id,
      title: track.title,
      position: `${track.medium}.${track.displayed_number.trim() || track.position}`,
    })),
  };
}
