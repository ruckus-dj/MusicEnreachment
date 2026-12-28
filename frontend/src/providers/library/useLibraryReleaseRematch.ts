import { useEffect, useRef, useState } from "react";
import { subscribeToOperation } from "../../api/client/operations";
import {
  confirmLibraryReleaseRematch,
  getLibraryReleaseRematchCandidate,
  getOperation,
  previewLibraryReleaseRematch,
  startLibraryReleaseRematchLookup,
} from "../../api/generated/client";
import type {
  LibraryReleaseRematchAssignment,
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
  digest?: string;
  busy: boolean;
  error?: string;
};

const initial = (): State => ({ candidate: "", positions: null, busy: false });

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
  locale,
  positions: localPositions,
  onConfirmed,
}: Options): ReleaseRematchModel | undefined {
  const key = JSON.stringify([releaseId, positionId, oldMBID ?? "", website]);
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
  const busy = useRef(false);
  const confirmation = useRef<{ digest: string; id: string } | undefined>(
    undefined,
  );
  const busyKey = useRef(key);
  if (busyKey.current !== key) {
    busyKey.current = key;
    busy.current = false;
    confirmation.current = undefined;
  }
  useEffect(() => {
    if (scope.current.controller.signal.aborted)
      scope.current.controller = new AbortController();
    return () => {
      scope.current.controller.abort();
    };
  }, []);
  function update(value: State) {
    if (scope.current === screen) setStored({ screen, value });
  }
  function invalidate() {
    screen.version++;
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
    return result.length > 0 &&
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
    if (
      busy.current ||
      scope.current !== screen ||
      screen.controller.signal.aborted
    )
      return;
    busy.current = true;
    const active = scope.current;
    const version = active.version;
    const valid = () =>
      scope.current === active &&
      active.version === version &&
      !active.controller.signal.aborted;
    update({ ...base, busy: true, error: undefined });
    try {
      await work(active.controller.signal, valid);
    } catch {
      if (valid()) update({ ...base, busy: false, error: failure });
    } finally {
      if (scope.current === active) busy.current = false;
    }
  }
  if (!oldMBID) return undefined;
  return {
    locale,
    candidate: state.candidate,
    positions: state.positions,
    preview: state.digest
      ? {
          summary:
            locale === "ru"
              ? "Сопоставление проверено. Подтвердите замену."
              : "The mapping has been checked. Confirm the replacement.",
        }
      : null,
    busy: state.busy,
    error: state.error,
    onCandidateChange(value) {
      invalidate();
      update({ ...initial(), candidate: value });
    },
    onLoad() {
      const input = state.candidate.trim();
      if (!input) {
        update({
          ...state,
          positions: null,
          digest: undefined,
          error: invalid,
        });
        return;
      }
      invalidate();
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
              digest: undefined,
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
            target,
            positions: mapped,
            digest: undefined,
            busy: false,
          });
        },
        { ...state, target: undefined, positions: null, digest: undefined },
      );
    },
    onSelect(positionId, targetId) {
      invalidate();
      update({
        ...state,
        error: undefined,
        digest: undefined,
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
          if (response.status !== 200 || !response.data.preview_digest)
            throw new Error("preview failed");
          confirmation.current = {
            digest: response.data.preview_digest,
            id: crypto.randomUUID(),
          };
          update({
            ...state,
            digest: response.data.preview_digest,
            busy: false,
          });
        },
        { ...state, digest: undefined },
      );
    },
    onConfirm() {
      const selected = assignments();
      const target = state.target;
      const digest = state.digest;
      if (
        !selected ||
        !target ||
        !digest ||
        confirmation.current?.digest !== digest
      )
        return;
      const requestId = confirmation.current.id;
      void run(async (signal, valid) => {
        const response = await confirmLibraryReleaseRematch(
          releaseId,
          {
            old_mbid: oldMBID,
            target_mbid: target,
            assignments: selected,
            preview_digest: digest,
            request_id: requestId,
          },
          { signal },
        );
        if (!valid()) return;
        if (response.status === 409) {
          confirmation.current = undefined;
          update({ ...state, digest: undefined, busy: false, error: failure });
          return;
        }
        if (response.status !== 204) throw new Error("confirm failed");
        update(initial());
        try {
          await onConfirmed();
        } catch {
          if (valid()) update({ ...initial(), error: failure });
        }
      });
    },
    onDismiss() {
      invalidate();
      update(initial());
    },
  };
}
