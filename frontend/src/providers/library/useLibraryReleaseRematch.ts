import { useEffect, useRef, useState } from "react";
import { subscribeToOperation } from "../../api/client/operations";
import { createUUID } from "../../api/client/uuid";
import {
  getConfirmLibraryReleaseRematchUrl,
  getLibraryReleaseRematchCandidate,
  getOperation,
  previewLibraryReleaseRematch,
  startLibraryReleaseRematchLookup,
} from "../../api/generated/client";
import type {
  LibraryReleaseRematchAssignment,
  LibraryReleaseRematchConfirmInputBody,
  OperationResponse,
} from "../../api/generated/client.schemas";
import type {
  ReleaseRematchModel,
  ReleaseRematchPosition,
} from "../../ui/features/library/ReleaseRematchView";
import type { Locale } from "../../ui/i18n/types";
import { isUuid } from "./libraryRoute";

type State = {
  candidate: string;
  target?: string;
  edits?: Record<string, string>;
  positions: ReleaseRematchPosition[] | null;
  confirmation?: {
    body: LibraryReleaseRematchConfirmInputBody;
    uncertain?: boolean;
  };
  busy: boolean;
  error?: string;
};

const initial = (): State => ({ candidate: "", positions: null, busy: false });

async function sendConfirmation(
  releaseId: string,
  body: LibraryReleaseRematchConfirmInputBody,
  signal: AbortSignal,
): Promise<Response | undefined> {
  const url = getConfirmLibraryReleaseRematchUrl(releaseId);
  const request = fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal,
  });
  // Only a transport rejection before headers leaves delivery uncertain.
  // Never parse the body: even a malformed conflict is a known HTTP result.
  try {
    return await request;
  } catch (error) {
    if (signal.aborted || !(error instanceof TypeError)) throw error;
    return undefined;
  }
}

function waitForOperation(id: string, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    let done = false;
    let stop: (() => void) | undefined;
    const timer = window.setTimeout(() => finish(new Error("timeout")), 90_000);
    function finish(error?: Error) {
      if (done) return;
      done = true;
      window.clearTimeout(timer);
      signal.removeEventListener("abort", cancel);
      stop?.();
      if (error) reject(error);
      else resolve();
    }
    function cancel() {
      finish(new Error("aborted"));
    }
    function observe(snapshot: OperationResponse) {
      if (snapshot.id !== id || done) return;
      if (snapshot.state === "succeeded") finish();
      else if (snapshot.state !== "queued" && snapshot.state !== "running")
        finish(new Error(snapshot.safe_error || "lookup failed"));
    }
    signal.addEventListener("abort", cancel, { once: true });
    if (signal.aborted) {
      cancel();
      return;
    }
    try {
      stop = subscribeToOperation(id, observe, () => {}, finish);
      void getOperation(id, { signal, cache: "no-store" })
        .then((response) => {
          if (response.status === 200) observe(response.data);
          else finish(new Error("operation unavailable"));
        })
        .catch(() => finish(new Error("operation unavailable")));
    } catch {
      finish(new Error("operation unavailable"));
    }
  });
}

type Options = {
  releaseId: string;
  positionId?: string;
  oldMBID?: string;
  website: string;
  releaseVersion?: number;
  reading?: boolean;
  isCurrent?: () => boolean;
  locale: Locale;
  positions: readonly {
    id: string;
    title: string;
    displayed_number?: string;
  }[];
  onConfirmed: () => void | Promise<void>;
};

export function useLibraryReleaseRematch({
  releaseId,
  positionId,
  oldMBID,
  website,
  releaseVersion,
  reading = false,
  isCurrent,
  locale,
  positions: localPositions,
  onConfirmed,
}: Options): ReleaseRematchModel | undefined {
  const key = JSON.stringify([
    releaseId,
    positionId,
    oldMBID,
    website,
    releaseVersion,
    localPositions.map(({ id }) => id),
  ]);
  const scope = useRef({ key, version: 0, controller: new AbortController() });
  if (scope.current.key !== key) {
    scope.current.controller.abort();
    scope.current = { key, version: 0, controller: new AbortController() };
  }
  const screen = scope.current;
  const [stored, setStored] = useState({
    screen,
    value: initial(),
  });
  const state = stored.screen === screen ? stored.value : initial();
  const version = screen.version;
  const active = (expected: number) =>
    scope.current === screen &&
    screen.version === expected &&
    !screen.controller.signal.aborted;
  const current = () => !reading && active(version) && (isCurrent?.() ?? true);
  useEffect(() => {
    if (scope.current.controller.signal.aborted)
      scope.current.controller = new AbortController();
    return () => {
      scope.current.controller.abort();
    };
  }, []);
  function update(value: State) {
    // Retire callbacks synchronously, including a second press before render.
    screen.version++;
    setStored({ screen, value });
  }
  const failure =
    locale === "ru"
      ? "Не удалось выполнить операцию. Проверьте данные и повторите попытку."
      : "The operation could not be completed. Check the selection and try again.";
  const invalid =
    locale === "ru"
      ? "Введите MBID или ссылку на точное издание MusicBrainz."
      : "Enter an MBID or a link to an exact MusicBrainz release.";
  const assignments = (): LibraryReleaseRematchAssignment[] | undefined => {
    if (!state.positions) return undefined;
    const result = state.positions.map((position) => ({
      position_id: position.id,
      target_track_id: position.selectedTargetId ?? "",
    }));
    const ids = new Set(result.map((pair) => pair.position_id));
    const targets = new Set(result.map((pair) => pair.target_track_id));
    return result.length > 0 &&
      result.length === localPositions.length &&
      ids.size === result.length &&
      localPositions.every((row) => ids.has(row.id)) &&
      targets.size === result.length &&
      result.every((item, index) =>
        state.positions?.[index].choices.some(
          (choice) => choice.id === item.target_track_id,
        ),
      )
      ? result
      : undefined;
  };
  async function run(
    work: (signal: AbortSignal, valid: () => boolean) => Promise<void>,
    base = state,
  ) {
    if (!current() || state.busy) return;
    update({ ...base, busy: true, error: undefined });
    const pending = screen.version;
    // Work already sent belongs to the snapshot, not the GET that read it.
    // While revalidating, keep its result behind the same UI/action guard.
    const valid = () => active(pending);
    try {
      await work(screen.controller.signal, valid);
    } catch {
      if (valid()) update({ ...base, busy: false, error: failure });
    }
  }
  if (!oldMBID) return undefined;
  return {
    locale,
    candidate: state.candidate,
    positions: state.positions,
    preview:
      !reading && state.confirmation
        ? {
            retryConfirmation: state.confirmation.uncertain,
            summary:
              locale === "ru"
                ? "Сопоставление проверено. Подтвердите замену."
                : "The mapping has been checked. Confirm the replacement.",
          }
        : null,
    busy: reading || state.busy,
    error: state.error,
    onCandidateChange(value) {
      if (!current()) return;
      update({ ...initial(), candidate: value });
    },
    onLoad() {
      if (!current() || state.busy || state.confirmation?.uncertain) return;
      const input = state.candidate.trim();
      if (!input) {
        update({
          ...state,
          positions: null,
          confirmation: undefined,
          error: invalid,
        });
        return;
      }
      void run(
        async (signal, valid) => {
          const start = await startLibraryReleaseRematchLookup(
            releaseId,
            { old_mbid: oldMBID, selected_release: input },
            { signal },
          );
          if (!valid()) return;
          if (start.status === 400) {
            update({
              ...state,
              positions: null,
              confirmation: undefined,
              busy: false,
              error: invalid,
            });
            return;
          }
          if (start.status !== 202) throw new Error("lookup rejected");
          const target = start.data.target_mbid;
          if (!target || !isUuid(target) || target === oldMBID)
            throw new Error("invalid target");
          if (start.data.state !== "succeeded")
            await waitForOperation(start.data.id, signal);
          if (!valid()) return;
          const response = await getLibraryReleaseRematchCandidate(
            releaseId,
            { old_mbid: oldMBID, target_mbid: target },
            { signal, cache: "no-store" },
          );
          if (!valid()) return;
          if (
            response.status !== 200 ||
            response.data.local_id !== releaseId ||
            response.data.old_mbid !== oldMBID ||
            response.data.target_mbid !== target
          )
            throw new Error("candidate unavailable");
          const tracks = response.data.tracks ?? [];
          const suggestions = new Map(
            (response.data.suggested_assignments ?? []).map((pair) => [
              pair.position_id,
              pair.target_track_id,
            ]),
          );
          const mapped = (response.data.positions ?? []).map((position) => {
            const local = localPositions.find(
              (item) => item.id === position.position_id,
            );
            const targetTrack = tracks.find(
              (track) =>
                track.target_track_id === position.compatible_target_track_id,
            );
            const selected =
              state.edits?.[position.position_id] ??
              suggestions.get(position.position_id);
            const label = local
              ? `${local.displayed_number || `${position.medium}.${position.position}`} · ${local.title}`
              : `${position.medium}.${position.position}`;
            return {
              id: position.position_id,
              label,
              selectedTargetId:
                targetTrack && selected === targetTrack.target_track_id
                  ? selected
                  : undefined,
              choices: targetTrack
                ? [
                    {
                      id: targetTrack.target_track_id,
                      label: `${targetTrack.medium}.${targetTrack.position} · ${targetTrack.track_mbid}`,
                    },
                  ]
                : [],
            };
          });
          update({
            ...state,
            error: undefined,
            target,
            positions: mapped,
            confirmation: undefined,
            busy: false,
          });
        },
        {
          ...state,
          target: undefined,
          positions: null,
          confirmation: undefined,
        },
      );
    },
    onSelect(positionId, targetId) {
      if (!current() || state.busy) return;
      update({
        ...state,
        error: undefined,
        confirmation: undefined,
        edits: { ...state.edits, [positionId]: targetId },
        positions:
          state.positions?.map((position) =>
            position.id === positionId
              ? { ...position, selectedTargetId: targetId }
              : position,
          ) ?? null,
      });
    },
    onPreview() {
      if (state.error || state.confirmation?.uncertain) return;
      const selected = assignments();
      const target = state.target;
      if (!selected || !target) return;
      void run(
        async (signal, valid) => {
          const response = await previewLibraryReleaseRematch(
            releaseId,
            {
              old_mbid: oldMBID,
              target_mbid: target,
              assignments: selected,
            },
            { signal },
          );
          if (!valid()) return;
          if (
            response.status !== 200 ||
            typeof response.data.preview_digest !== "string" ||
            response.data.preview_digest.length !== 64
          )
            throw new Error("preview failed");
          update({
            ...state,
            error: undefined,
            confirmation: {
              body: {
                old_mbid: oldMBID,
                target_mbid: target,
                assignments: selected,
                preview_digest: response.data.preview_digest,
                request_id: createUUID(),
              },
            },
            busy: false,
          });
        },
        { ...state, confirmation: undefined },
      );
    },
    onConfirm() {
      const body = state.confirmation?.body;
      if (!body || state.error || !current() || state.busy) return;
      void run(
        async (signal, valid) => {
          const response = await sendConfirmation(releaseId, body, signal);
          if (!valid()) return;
          if (!response) {
            update({
              ...state,
              confirmation: { body, uncertain: true },
              busy: false,
            });
            return;
          }
          if (response.status !== 204) throw new Error("confirm rejected");
          try {
            await onConfirmed();
            if (valid()) update(initial());
          } catch {
            if (valid()) update({ ...initial(), error: failure });
          }
        },
        { ...state, confirmation: undefined },
      );
    },
    onDismiss() {
      if (current() && !state.busy) update(initial());
    },
  };
}
