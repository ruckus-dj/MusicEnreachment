import { useEffect, useRef, useState } from "react";
import { subscribeToOperation } from "../../api/client/operations";
import {
  confirmLibraryMusicBrainzRematch,
  getLibraryMusicBrainzRematchCandidate,
  getOperation,
  startLibraryMusicBrainzRematchLookup,
} from "../../api/generated/client";
import type { EntityRematchModel } from "../../ui/features/library/EntityRematchView";
import type { Locale } from "../../ui/i18n/types";
import { isUuid } from "./libraryRoute";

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
    async function read() {
      try {
        const response = await getOperation(id, { signal, cache: "no-store" });
        if (response.status !== 200)
          return finish(new Error("operation unavailable"));
        if (response.data.state === "succeeded") finish();
        else if (
          response.data.state !== "queued" &&
          response.data.state !== "running"
        )
          finish(new Error("lookup failed"));
      } catch {
        finish(new Error("operation unavailable"));
      }
    }
    signal.addEventListener("abort", cancel, { once: true });
    if (signal.aborted) return cancel();
    try {
      stop = subscribeToOperation(
        id,
        () => {
          void read();
        },
        () => {},
        finish,
      );
      void read();
    } catch {
      finish(new Error("operation unavailable"));
    }
  });
}

type Candidate = {
  local_id: string;
  old_mbid: string;
  target_mbid: string;
  label: string;
  preview_digest: string;
};
type State = {
  input: string;
  busy: boolean;
  candidate?: Candidate;
  error?: string;
};
const initial = (): State => ({ input: "", busy: false });

export function useEntityRematch(
  kind: "artist",
  localId: string | undefined,
  oldMBID: string | undefined,
  locale: Locale,
  onConfirmed: () => void | Promise<void>,
  viewScope?: string,
): EntityRematchModel | undefined {
  const key = JSON.stringify([kind, localId, oldMBID, viewScope]);
  const scope = useRef({
    key,
    version: 0,
    controller: new AbortController(),
    busy: false,
  });
  if (scope.current.key !== key) {
    scope.current.controller.abort();
    scope.current = {
      key,
      version: 0,
      controller: new AbortController(),
      busy: false,
    };
  }
  const screen = scope.current;
  const [stored, setStored] = useState({ screen, value: initial() });
  const state = stored.screen === screen ? stored.value : initial();
  useEffect(() => {
    if (scope.current.controller.signal.aborted)
      scope.current.controller = new AbortController();
    return () => scope.current.controller.abort();
  }, []);
  const update = (value: State) => setStored({ screen, value });
  const current = () =>
    scope.current === screen && !screen.controller.signal.aborted;
  const error =
    locale === "ru"
      ? "Не удалось проверить или заменить связь. Проверьте MBID и повторите попытку."
      : "Could not check or replace the link. Check the MBID and try again.";
  async function run(
    work: (signal: AbortSignal, valid: () => boolean) => Promise<void>,
  ) {
    const active = screen;
    if (active.busy || !current()) return;
    active.busy = true;
    const version = active.version;
    const controller = active.controller;
    const valid = () =>
      scope.current === active &&
      active.version === version &&
      !controller.signal.aborted;
    update({ ...state, busy: true, error: undefined });
    try {
      await work(active.controller.signal, valid);
    } catch {
      if (valid())
        update({ ...state, busy: false, candidate: undefined, error });
    } finally {
      active.busy = false;
    }
  }
  if (kind !== "artist" || !localId || !oldMBID) return undefined;
  return {
    kind,
    locale,
    input: state.input,
    busy: state.busy,
    error: state.error,
    candidate: state.candidate
      ? { label: state.candidate.label, mbid: state.candidate.target_mbid }
      : undefined,
    onChange(input) {
      if (!current()) return;
      screen.version++;
      update({ ...initial(), input });
    },
    onDismiss() {
      if (!current()) return;
      screen.version++;
      update(initial());
    },
    onLoad() {
      if (!current() || screen.busy) return;
      const target = state.input.trim().toLowerCase();
      if (!isUuid(target) || target === oldMBID.toLowerCase()) {
        update({ ...state, candidate: undefined, error });
        return;
      }
      screen.version++;
      void run(async (signal, valid) => {
        const selection = { old_mbid: oldMBID, target_mbid: target };
        const start = await startLibraryMusicBrainzRematchLookup(
          kind,
          localId,
          selection,
          { signal },
        );
        if (start.status !== 202) throw new Error("lookup rejected");
        const operation = start.data;
        if (operation.state !== "succeeded")
          await waitForOperation(operation.id, signal);
        if (!valid()) return;
        const response = await getLibraryMusicBrainzRematchCandidate(
          kind,
          localId,
          selection,
          { signal, cache: "no-store" },
        );
        if (response.status !== 200) throw new Error("candidate unavailable");
        const candidate: Candidate = response.data;
        if (!valid()) return;
        if (
          candidate.local_id !== localId ||
          candidate.old_mbid.toLowerCase() !== oldMBID.toLowerCase() ||
          candidate.target_mbid.toLowerCase() !== target ||
          !candidate.label ||
          !candidate.preview_digest
        )
          throw new Error("candidate mismatch");
        update({ ...state, busy: false, candidate });
      });
    },
    onConfirm() {
      const candidate = state.candidate;
      if (!candidate) return;
      void run(async (signal, valid) => {
        const response = await confirmLibraryMusicBrainzRematch(
          kind,
          localId,
          {
            old_mbid: oldMBID,
            target_mbid: candidate.target_mbid,
            preview_digest: candidate.preview_digest,
          },
          { signal },
        );
        if (!valid()) return;
        if (response.status !== 204) throw new Error("confirm failed");
        update(initial());
        await onConfirmed();
      });
    },
  };
}
