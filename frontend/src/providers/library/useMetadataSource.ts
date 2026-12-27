import { useQueryClient } from "@tanstack/react-query";
import { useRef, useState } from "react";
import {
  getGetMetadataSourceQueryKey,
  pinMetadataEdition,
  unpinMetadataEdition,
  useGetMetadataSource,
} from "../../api/generated/client";
import type {
  BoundMetadataEdition,
  MetadataSource,
} from "../../api/generated/client.schemas";
import type { MetadataSourceModel } from "../../ui/features/library/MetadataSource";
import { catalogName } from "../editionSearch";

function edition(item: BoundMetadataEdition) {
  return {
    id: item.provider_release_id,
    provider: catalogName(item.code),
    title: item.title,
  };
}

type Feedback = "conflict" | "uncertain" | "saved";

export function useMetadataSource(
  releaseId: string,
  enabled: boolean,
  onChanged: () => void,
): MetadataSourceModel | undefined {
  const client = useQueryClient();
  const key = getGetMetadataSourceQueryKey(releaseId);
  const query = useGetMetadataSource(releaseId, {
    query: { enabled, retry: false },
    fetch: { cache: "no-store" },
  });
  const active = useRef(false);
  const [saving, setSaving] = useState(false);
  const [notice, setNotice] = useState<{
    releaseId: string;
    feedback: Feedback;
  }>();
  if (!enabled) return;
  if (query.isPending) return;
  if (
    query.isError ||
    query.data?.status !== 200 ||
    !/^[0-9a-f]{64}$/.test(query.data.data.token)
  ) {
    return { retry: () => void query.refetch() };
  }
  const source = query.data.data;

  const busy = saving || query.isFetching;
  async function choose(
    id: string,
    token: string,
    positionId?: string,
    onSaved?: () => void,
  ) {
    if (busy || active.current || !token) return;
    active.current = true;
    setSaving(true);
    setNotice(undefined);
    try {
      const params = { expected_token: token, position_id: positionId };
      const response = id
        ? await pinMetadataEdition(
            releaseId,
            { provider_release_id: id },
            params,
          )
        : await unpinMetadataEdition(releaseId, params);
      const feedback =
        response.status === 204
          ? "saved"
          : response.status === 409
            ? "conflict"
            : "uncertain";
      setNotice({ releaseId, feedback });
      if (feedback === "saved") onSaved?.();
    } catch {
      setNotice({ releaseId, feedback: "uncertain" });
    } finally {
      // A lost response can mean a committed pin. Never replay a write automatically.
      await client.invalidateQueries({ queryKey: key, exact: true });
      active.current = false;
      setSaving(false);
      onChanged();
    }
  }

  function control(
    value: MetadataSource["album"],
    token: string,
    positionId?: string,
  ) {
    return {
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
        void choose(id, token, positionId, onSaved),
    };
  }
  return {
    feedback: notice?.releaseId === releaseId ? notice.feedback : undefined,
    album: control(source.album, source.token),
    tracks: (source.tracks ?? []).map((track) => ({
      ...control(track, source.token, track.id),
      id: track.id,
      title: track.title,
      position: `${track.medium}.${track.displayed_number.trim() || track.position}`,
    })),
  };
}
