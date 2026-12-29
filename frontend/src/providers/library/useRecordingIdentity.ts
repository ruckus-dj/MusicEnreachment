import { useQueryClient } from "@tanstack/react-query";
import { useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  getOperation,
  listLocalProviderRecordings,
  lookupRecordingIdentity,
  previewRecordingIdentity,
} from "../../api/generated/client";
import type {
  LibraryReleaseDetailResponse,
  LibraryReleaseTrackResponse,
} from "../../api/generated/client.schemas";
import type { EntityRematchModel } from "../../ui/features/library/EntityRematchView";
import type { IdentityIntent } from "../../ui/features/library/RecordingIdentity";
import type { Locale } from "../../ui/i18n/types";
import { identityId, recordingPreview } from "./recordingIdentityPreview";
import {
  recoverIdentity,
  saveIdentity,
  subscribeIdentity,
} from "./recordingIdentityReceipt";

type Provider = IdentityIntent["provider"];
type Operation = NonNullable<EntityRematchModel["operation"]>;
type State = Pick<
  EntityRematchModel,
  "input" | "busy" | "error" | "intent" | "preview"
> & {
  recordingId: string;
  provider?: Provider;
  operation?: Omit<Operation, "read">;
  unreadOperationId?: string;
  accepted?: boolean;
};

function binding(tracks: LibraryReleaseTrackResponse[], provider: Provider) {
  let key: string | undefined;
  for (const track of tracks) {
    const links = track.recording_provider_links?.filter(
      (link) => link.provider_code === provider,
    );
    if (links?.length !== 1) return;
    const value = links[0].provider_key;
    if (typeof value !== "string" || !value.trim() || (key && key !== value))
      return;
    key = value;
  }
  return key;
}

async function localId(key: string, signal: AbortSignal) {
  let offset = 0;
  let total: number | undefined;
  let found: string | undefined;
  do {
    const page = await listLocalProviderRecordings(
      { provider: "local", q: key, offset, limit: 100 },
      { signal, cache: "no-store" },
    );
    if (page.status !== 200 || signal.aborted)
      throw new Error("Local registry unavailable");
    const data = page.data;
    if (
      data.offset !== offset ||
      !Number.isSafeInteger(data.total) ||
      (total !== undefined && data.total !== total) ||
      !Array.isArray(data.items) ||
      !data.items.length ||
      offset + data.items.length > data.total
    )
      throw new Error("Incomplete local registry");
    total = data.total;
    for (const item of data.items) {
      if (item.provider_code !== "local" || item.provider_key !== key) continue;
      if (found || !identityId(item.id) || item.kind !== "recording")
        throw new Error("Ambiguous local recording");
      found = item.id;
    }
    offset += data.items.length;
  } while (offset < total);
  if (!found) throw new Error("Missing local recording");
  return found;
}

async function readOperation(operation_id: string, signal: AbortSignal) {
  const result = await getOperation(operation_id, {
    signal,
    cache: "no-store",
  });
  if (
    result.status !== 200 ||
    result.data.id !== operation_id ||
    result.data.kind !== "provider_recording_lookup"
  )
    throw new Error("Unexpected lookup operation");
  const { state } = result.data;
  if (
    state !== "queued" &&
    state !== "running" &&
    state !== "succeeded" &&
    state !== "failed"
  )
    throw new Error("Unexpected operation state");
  return { operation_id, state } satisfies Omit<Operation, "read">;
}

type Options = {
  release?: LibraryReleaseDetailResponse;
  positionId?: string;
  locale: Locale;
  invalidateCatalogPreview: () => void;
  refresh: (recordingId: string) => Promise<void>;
};

export function useRecordingIdentity({
  release,
  positionId,
  locale,
  invalidateCatalogPreview,
  refresh,
}: Options) {
  const client = useQueryClient();
  const scope = useMemo(() => ({ release, positionId }), [release, positionId]);
  const [stored, setStored] = useState<{ scope: typeof scope; state: State }>();
  const active = useRef(stored);
  const controller = useRef<AbortController | undefined>(undefined);
  const current = useRef<typeof scope | undefined>(undefined);
  const [outcomes, setOutcomes] = useState(
    new Map<string, Pick<EntityRematchModel, "receipt" | "busy" | "intent">>(),
  );
  const callbacks = useRef({ invalidateCatalogPreview, refresh });
  useLayoutEffect(() => {
    callbacks.current = { invalidateCatalogPreview, refresh };
  });
  const ids = [
    ...new Set(release?.tracks?.map((t) => t.recording_id).filter(identityId)),
  ]
    .sort()
    .join(",");
  const releaseId = release?.id;

  useLayoutEffect(() => {
    current.current = scope;
    active.current = undefined;
    return () => {
      current.current = undefined;
      controller.current?.abort();
    };
  }, [scope]);

  useLayoutEffect(() => {
    setOutcomes(new Map());
    if (!releaseId || !ids) return;
    const recordings = ids.split(",");
    const stop = subscribeIdentity(({ request, receipt, busy }) => {
      const expected = request.expected;
      const id = expected.recording_id;
      if (!recordings.includes(id)) return;
      if (active.current?.state.recordingId === id) {
        controller.current?.abort();
        const { scope, state } = active.current;
        const keep =
          receipt.status === "unknown" ||
          (receipt.status === "rejected" && receipt.reason === "busy");
        const next = keep
          ? {
              scope,
              state: {
                recordingId: id,
                input: state.input,
                provider: state.provider,
                busy: false,
              },
            }
          : undefined;
        active.current = next;
        setStored(next);
      }
      const { recording_id, release_id, provider, current_id, target_id } =
        expected;
      const intent = {
        recording_id,
        release_id,
        provider,
        current_id,
        target_id,
      };
      setOutcomes((items) => new Map(items).set(id, { receipt, busy, intent }));
      if (receipt.status === "saved" && request.releases.includes(releaseId)) {
        callbacks.current.invalidateCatalogPreview();
        void callbacks.current.refresh(id).catch(() => undefined);
      }
    });
    for (const id of recordings) recoverIdentity(client, id);
    return stop;
  }, [client, ids, releaseId]);

  return function recording(
    recordingId: string,
  ): EntityRematchModel | undefined {
    if (!identityId(releaseId) || !identityId(recordingId)) return;
    const tracks = release?.tracks ?? [];
    const rows = tracks.filter((track) => track.recording_id === recordingId);
    if (!rows.length) return;
    const local = binding(rows, "local");
    const mb = binding(rows, "musicbrainz");
    const providers: Provider[] = [];
    if (local) providers.push("local");
    if (identityId(mb)) providers.push("musicbrainz");
    const outcome = outcomes.get(recordingId);
    if (
      !outcome &&
      (!providers.length ||
        !tracks.some((track) => track.publication?.generation))
    )
      return;

    const snapshot = stored?.scope === scope ? stored : undefined;
    const state: State =
      snapshot?.state.recordingId === recordingId
        ? snapshot.state
        : { recordingId, input: "", busy: false };
    const { input, preview, intent, operation, unreadOperationId } = state;
    const pending = outcome?.receipt?.status === "unknown";
    const failure =
      locale === "ru"
        ? "Не удалось проверить связь. Проверьте идентификатор и повторите попытку."
        : "Could not verify the link. Check the identifier and try again.";
    const provider = providers.length === 1 ? providers[0] : state.provider;
    const targetId = input.trim().toLowerCase();
    const initial = { recordingId, input, provider, busy: false };
    const valid = () =>
      current.current === scope && active.current === snapshot && !pending;

    function update(next: State) {
      const value = { scope, state: next };
      active.current = value;
      setStored(value);
      if (outcome && !pending)
        setOutcomes((items) => {
          const copy = new Map(items);
          copy.delete(recordingId);
          return copy;
        });
      return value;
    }

    function change(input: string, provider: Provider | undefined) {
      if (!valid()) return;
      controller.current?.abort();
      update({ ...initial, input, provider });
    }

    async function run(action: "lookup" | "preview" | "read") {
      if (!valid() || state.busy) return;
      if (
        !identityId(releaseId) ||
        !provider ||
        !identityId(targetId) ||
        (action === "lookup" && provider !== "musicbrainz")
      ) {
        update({ ...initial, error: failure });
        return;
      }
      const task = new AbortController();
      controller.current = task;
      const { signal } = task;
      const loading = update({ ...initial, busy: true });
      const live = () => !signal.aborted && active.current === loading;
      let next: State = initial;
      try {
        const readId = operation?.operation_id ?? unreadOperationId;
        if (action === "read" && readId && intent) {
          next = { ...initial, operation, unreadOperationId, intent, preview };
          const result = await readOperation(readId, signal);
          if (live()) update({ ...initial, intent, operation: result });
          return;
        }
        const currentId =
          provider === "local"
            ? local && (await localId(local, signal))
            : mb?.toLowerCase();
        if (!live()) return;
        if (!identityId(currentId) || currentId.toLowerCase() === targetId)
          throw new Error("Invalid recording change");
        const draft = {
          recording_id: recordingId,
          current_id: currentId,
          target_id: targetId,
          provider,
        };
        const selection = { release_id: releaseId, ...draft };
        next = { ...initial, intent: selection };
        if (action === "lookup" && provider === "musicbrainz") {
          const result = await lookupRecordingIdentity(
            releaseId,
            { ...draft, provider },
            { signal },
          );
          if (!live()) return;
          if (result.status !== 202 || !identityId(result.data.operation_id))
            throw new Error("Lookup unavailable");
          const { operation_id } = result.data;
          next = { ...next, preview, unreadOperationId: operation_id };
          const snapshot = await readOperation(operation_id, signal);
          if (live())
            update({ ...initial, intent: selection, operation: snapshot });
          return;
        }
        const result = await previewRecordingIdentity(releaseId, draft, {
          signal,
        });
        if (!live()) return;
        if (result.status !== 200) throw new Error("Preview unavailable");
        update({
          ...next,
          preview: recordingPreview(result.data, selection, tracks),
        });
      } catch {
        if (live()) update({ ...next, error: failure });
      }
    }

    return {
      locale,
      kind: "recording",
      input,
      busy: state.busy || Boolean(outcome?.busy),
      error: state.error,
      intent: outcome?.intent ?? intent,
      receipt: outcome?.receipt,
      preview,
      candidate: preview?.complete
        ? {
            label: preview.target.label,
            mbid:
              preview.provider === "musicbrainz"
                ? preview.target_id
                : undefined,
          }
        : undefined,
      affected: rows.map((row) => ({
        id: row.id,
        label: `${row.medium}.${row.displayed_number.trim() || row.position} · ${row.title}`,
      })),
      catalog:
        providers.length > 1
          ? { value: provider, change: (value) => change(input, value) }
          : undefined,
      operation: operation && {
        ...operation,
        read(id) {
          if (id === operation.operation_id) void run("read");
        },
      },
      manual:
        preview?.needs_approval && preview.complete
          ? {
              accepted: Boolean(state.accepted),
              change(accepted) {
                if (valid()) update({ ...state, accepted });
              },
            }
          : undefined,
      onChange: (value) => change(value, provider),
      onLookup:
        provider === "musicbrainz" &&
        preview?.blockers.length &&
        preview.blockers.every(({ code }) => code === "target_unverified")
          ? () => void run(unreadOperationId ? "read" : "lookup")
          : undefined,
      onLoad: () => void run("preview"),
      onConfirm() {
        if (valid() && preview && intent && !state.busy)
          void saveIdentity(client, intent, preview, state.accepted === true);
      },
      onCancel: () => change("", undefined),
      onDismiss() {
        if (valid() && !state.busy && state.accepted)
          update({ ...state, accepted: false });
      },
    };
  };
}
