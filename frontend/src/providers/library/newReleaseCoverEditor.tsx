import { type ReactNode, useEffect, useRef, useState } from "react";
import {
  applyLibraryReleaseCover,
  getGetLibraryReleaseCoverImageUrl,
  getLibraryReleaseCover,
  getLibraryReleaseCoverCandidates,
  retryLibraryReleaseCover,
  saveLibraryReleaseCover,
  selectLibraryReleaseCoverCandidate,
} from "../../api/generated/client";
import type {
  ReleaseCoverPositionOperation,
  ReleaseCoverSummary,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import {
  type LibraryReleaseMessage,
  type LibraryReleaseText,
  LocalizedLibraryReleaseError,
  libraryReleaseError,
  libraryReleaseText,
  renderLibraryReleaseText,
} from "../../ui/features/library/libraryReleaseMessages";
import {
  ReleaseCoverEditorDataBinder,
  type ReleaseCoverEditorModel,
} from "../../ui/features/library/ReleaseCoverEditorOutlet";
import type { ReleaseCoverCandidateChoice } from "../../ui/features/library/ReleaseCoverEditorView";

type Props = {
  releaseId: string;
  epoch?: string;
  onOperationsAdmitted: (operations: ReleaseCoverPositionOperation[]) => void;
  /**
   * Publication authority may be stale after an apply or retry conflict. The
   * release host refreshes its publication snapshot so the next attempt sends
   * the current epoch.
   */
  onAuthorityConflict?: () => void;
  onCoverSnapshot?: (releaseId: string, selectedGeneration?: string) => void;
  children: ReactNode;
};

function errorMessage(data: unknown, status: number): Error {
  const detail =
    typeof data === "object" &&
    data !== null &&
    "detail" in data &&
    typeof data.detail === "string"
      ? data.detail
      : "";
  if (detail) return new Error(detail);
  return new LocalizedLibraryReleaseError(
    libraryReleaseText("requestFailed", { status }),
  );
}

type CandidateLoad =
  | { status: "idle" }
  | { status: "loading" }
  | { status: "pending" }
  | { status: "loaded"; items: ReleaseCoverCandidateChoice[] }
  | { status: "error"; text: LibraryReleaseText };

/** Local preview only; nothing reaches the server before Apply. */
type CoverDraft =
  | {
      kind: "candidate";
      releaseId: string;
      id: string;
      thumbnailSrc: string;
    }
  | { kind: "file"; releaseId: string; file: File };

type RequestScope = { releaseId: string; generation: number };

type StageResult =
  | { status: "staged"; cover: ReleaseCoverSummary }
  | { status: "failed" };

/** Browser preview of actual File bytes; absent when the runtime has no URLs. */
function useFilePreview(file: File | undefined): string | undefined {
  const [preview, setPreview] = useState<{ file: File; url: string }>();
  useEffect(() => {
    if (!file || typeof URL.createObjectURL !== "function") {
      setPreview(undefined);
      return;
    }
    const url = URL.createObjectURL(file);
    setPreview({ file, url });
    return () => {
      URL.revokeObjectURL(url);
    };
  }, [file]);
  return preview && preview.file === file ? preview.url : undefined;
}

function imageData(bytes: Uint8Array): string {
  let binary = "";
  const chunk = 0x8000;
  for (let offset = 0; offset < bytes.length; offset += chunk) {
    binary += String.fromCharCode(...bytes.subarray(offset, offset + chunk));
  }
  return btoa(binary);
}

function acceptableImage(file: File): boolean {
  return file.type === "image/png" || file.type === "image/jpeg";
}

export function ReleaseCoverEditor({
  releaseId,
  epoch,
  onOperationsAdmitted,
  onAuthorityConflict,
  onCoverSnapshot,
  children,
}: Props) {
  const { locale } = useI18n();
  const displayText = (value: LibraryReleaseText) =>
    renderLibraryReleaseText(locale, value);
  const requestScope = useRef({ releaseId, generation: 0 });
  if (requestScope.current.releaseId !== releaseId)
    requestScope.current = {
      releaseId,
      generation: requestScope.current.generation + 1,
    };
  const [cover, setCover] = useState<ReleaseCoverSummary>();
  const [file, setFile] = useState<File>();
  const [draft, setDraft] = useState<CoverDraft>();
  /** Pending generation this host intends to promote on Apply. */
  const [applyTarget, setApplyTarget] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [candidateLoad, setCandidateLoad] = useState<CandidateLoad>({
    status: "idle",
  });
  const [error, setError] = useState<LibraryReleaseText | "">("");
  const [notice, setNotice] = useState<LibraryReleaseText | "">("");
  const fileInput = useRef<HTMLInputElement>(null);
  const candidateRequest = useRef(0);
  const mounted = useRef(true);
  const onCoverSnapshotRef = useRef(onCoverSnapshot);
  const onAuthorityConflictRef = useRef(onAuthorityConflict);
  const isActive = (scope: RequestScope) =>
    mounted.current && requestScope.current === scope;
  const draftPreview = useFilePreview(
    draft?.releaseId === releaseId && draft.kind === "file"
      ? draft.file
      : undefined,
  );
  useEffect(() => {
    onCoverSnapshotRef.current = onCoverSnapshot;
    onAuthorityConflictRef.current = onAuthorityConflict;
  }, [onCoverSnapshot, onAuthorityConflict]);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  useEffect(() => {
    const scope = requestScope.current;
    let active = true;
    candidateRequest.current += 1;
    setCover(undefined);
    setFile(undefined);
    setDraft(undefined);
    setApplyTarget(undefined);
    setBusy(false);
    setCandidateLoad({ status: "idle" });
    setError("");
    setNotice("");
    void getLibraryReleaseCover(releaseId, { cache: "no-store" })
      .then((response) => {
        if (!active || !mounted.current || requestScope.current !== scope)
          return;
        if (response.status !== 200)
          throw errorMessage(response.data, response.status);
        setCover(response.data);
        onCoverSnapshotRef.current?.(
          releaseId,
          response.data.selected_generation,
        );
      })
      .catch((reason: unknown) => {
        if (active && mounted.current && requestScope.current === scope)
          setError(libraryReleaseError(reason, "loadCoverFailed"));
      });
    return () => {
      active = false;
    };
  }, [releaseId]);

  const imageURL = (generation?: string) =>
    generation
      ? getGetLibraryReleaseCoverImageUrl(releaseId, generation)
      : undefined;

  async function loadCandidates() {
    const request = ++candidateRequest.current;
    const scope = requestScope.current;
    setCandidateLoad({ status: "loading" });
    try {
      const response = await getLibraryReleaseCoverCandidates(releaseId, {
        cache: "no-store",
      });
      if (candidateRequest.current !== request || !isActive(scope)) return;
      if (response.status !== 200) {
        if (response.status === 503) {
          setCandidateLoad({ status: "pending" });
          return;
        }
        throw errorMessage(response.data, response.status);
      }
      const items = Array.isArray(response.data.items)
        ? response.data.items
        : [];
      setCandidateLoad({
        status: "loaded",
        items: items.map((item) => ({
          id: item.id,
          front: item.front,
          back: item.back,
          types: item.types ?? [],
          comment: item.comment,
          thumbnailSrc: item.thumbnail_url,
        })),
      });
    } catch (reason) {
      if (candidateRequest.current === request && isActive(scope))
        setCandidateLoad({
          status: "error",
          text: libraryReleaseError(reason, "loadCoverCandidatesFailed"),
        });
    }
  }

  function revealCandidates() {
    if (candidateLoad.status === "idle") void loadCandidates();
  }

  function retryCandidates() {
    if (candidateLoad.status !== "loading") void loadCandidates();
  }

  async function refreshCoverAuthority(
    scope: RequestScope,
  ): Promise<ReleaseCoverSummary | undefined> {
    const refreshed = await getLibraryReleaseCover(releaseId, {
      cache: "no-store",
    });
    if (!isActive(scope)) return undefined;
    if (refreshed.status !== 200)
      throw errorMessage(refreshed.data, refreshed.status);
    setCover(refreshed.data);
    onCoverSnapshotRef.current?.(releaseId, refreshed.data.selected_generation);
    return refreshed.data;
  }

  function chooseCandidate(candidateID: string) {
    if (busy || candidateLoad.status !== "loaded") return;
    const candidate = candidateLoad.items.find(
      (item) => item.id === candidateID,
    );
    if (!candidate) return;
    setDraft({
      kind: "candidate",
      releaseId,
      id: candidate.id,
      thumbnailSrc: candidate.thumbnailSrc,
    });
    setError("");
    setNotice("");
  }

  function chooseFile(next?: File) {
    setFile(next);
    setError("");
    setNotice("");
  }

  function armFile() {
    if (busy || !file || !acceptableImage(file)) return;
    setDraft({ kind: "file", releaseId, file });
    setFile(undefined);
    if (fileInput.current) fileInput.current.value = "";
    setError("");
    setNotice("");
  }

  function dismiss() {
    setDraft(undefined);
    setFile(undefined);
    if (fileInput.current) fileInput.current.value = "";
    setError("");
    setNotice("");
  }

  async function failStageConflict(scope: RequestScope): Promise<StageResult> {
    try {
      if (!(await refreshCoverAuthority(scope))) return { status: "failed" };
    } catch (reason) {
      if (isActive(scope))
        setError(libraryReleaseError(reason, "coverCandidateRefreshFailed"));
      return { status: "failed" };
    }
    if (isActive(scope)) setError(libraryReleaseText("coverCandidateConflict"));
    return { status: "failed" };
  }

  /**
   * Persist one local draft through the existing pending-cover workflow and
   * return the authority it produced. The caller applies exactly this
   * generation, so a previous server-side pending cover can never be promoted
   * by mistake.
   */
  async function stageDraft(
    scope: RequestScope,
    currentRevision: number,
    target: CoverDraft,
  ): Promise<StageResult> {
    if (target.kind === "file") {
      const bytes = new Uint8Array(await target.file.arrayBuffer());
      if (!isActive(scope)) return { status: "failed" };
      const saved = await saveLibraryReleaseCover(releaseId, {
        expected_revision: currentRevision,
        image: imageData(bytes),
        mime: target.file.type,
      });
      if (!isActive(scope)) return { status: "failed" };
      if (saved.status === 409) return failStageConflict(scope);
      if (saved.status !== 200) throw errorMessage(saved.data, saved.status);
      return { status: "staged", cover: saved.data };
    }
    const selected = await selectLibraryReleaseCoverCandidate(
      releaseId,
      target.id,
      { expected_revision: currentRevision },
    );
    if (!isActive(scope)) return { status: "failed" };
    if (selected.status === 409) return failStageConflict(scope);
    if (selected.status !== 200)
      throw errorMessage(selected.data, selected.status);
    return { status: "staged", cover: selected.data };
  }

  async function applyCover() {
    if (!cover || cover.release_id !== releaseId || !epoch || busy) return;
    const chosen = draft?.releaseId === releaseId ? draft : undefined;
    if (!chosen && !cover.pending_generation) return;
    if (!chosen && applyTarget && cover.pending_generation !== applyTarget) {
      setError(libraryReleaseText("coverCandidateConflict"));
      return;
    }
    const scope = requestScope.current;
    let failureKey: LibraryReleaseMessage = "applyCoverFailed";
    setBusy(true);
    setError("");
    setNotice("");
    try {
      let staged = cover;
      let intended = chosen
        ? undefined
        : (applyTarget ?? cover.pending_generation);
      if (chosen) {
        failureKey =
          chosen.kind === "candidate"
            ? "selectCoverCandidateFailed"
            : "saveCoverFailed";
        const result = await stageDraft(scope, cover.revision, chosen);
        if (!isActive(scope) || result.status === "failed") return;
        staged = result.cover;
        if (!staged.pending_generation) {
          setCover(staged);
          setError(libraryReleaseText("applyCoverFailed"));
          return;
        }
        // The draft is now the server pending cover; further attempts apply
        // that exact generation instead of staging the file again.
        intended = staged.pending_generation;
        setCover(staged);
        setDraft(undefined);
        setFile(undefined);
        if (fileInput.current) fileInput.current.value = "";
        failureKey = "applyCoverFailed";
      }
      if (!intended) {
        setError(libraryReleaseText("applyCoverFailed"));
        return;
      }
      setApplyTarget(intended);
      const response = await applyLibraryReleaseCover(releaseId, {
        expected_epoch: epoch,
        expected_revision: staged.revision,
        expected_pending_generation: intended,
      });
      if (!isActive(scope)) return;
      if (response.status !== 202) {
        if (response.status === 409) {
          let refreshed: ReleaseCoverSummary | undefined;
          try {
            refreshed = await refreshCoverAuthority(scope);
          } catch {
            // The surfaced apply conflict already tells the user to retry.
          }
          if (isActive(scope)) {
            onAuthorityConflictRef.current?.();
            if (refreshed && refreshed.pending_generation !== intended) {
              // Another client replaced the staged pending cover. Keep the
              // intended generation fenced and require a new explicit choice.
              throw new LocalizedLibraryReleaseError(
                libraryReleaseText("coverCandidateConflict"),
              );
            }
          }
        }
        throw errorMessage(response.data, response.status);
      }
      setApplyTarget(undefined);
      const operations = response.data.operations ?? [];
      onOperationsAdmitted(operations);
      setNotice(
        libraryReleaseText("coverApplyStarted", { count: operations.length }),
      );
      try {
        await refreshCoverAuthority(scope);
      } catch (reason) {
        if (isActive(scope))
          setError(libraryReleaseError(reason, "loadCoverFailed"));
      }
    } catch (reason) {
      if (isActive(scope)) setError(libraryReleaseError(reason, failureKey));
    } finally {
      if (isActive(scope)) setBusy(false);
    }
  }

  async function retrySelected() {
    if (
      !cover ||
      cover.release_id !== releaseId ||
      !cover.selected_generation ||
      !epoch ||
      busy
    )
      return;
    const scope = requestScope.current;
    setBusy(true);
    setError("");
    setNotice("");
    try {
      const response = await retryLibraryReleaseCover(releaseId, {
        expected_epoch: epoch,
        expected_revision: cover.revision,
        expected_selected_generation: cover.selected_generation,
      });
      if (!isActive(scope)) return;
      if (response.status !== 202) {
        if (response.status === 409) {
          try {
            await refreshCoverAuthority(scope);
          } catch {
            // The surfaced retry conflict already tells the user to retry.
          }
          if (isActive(scope)) onAuthorityConflictRef.current?.();
        }
        throw errorMessage(response.data, response.status);
      }
      const operations = response.data.operations ?? [];
      onOperationsAdmitted(operations);
      setNotice(
        libraryReleaseText("coverApplyStarted", { count: operations.length }),
      );
      try {
        await refreshCoverAuthority(scope);
      } catch (reason) {
        if (isActive(scope))
          setError(libraryReleaseError(reason, "loadCoverFailed"));
      }
    } catch (reason) {
      if (isActive(scope))
        setError(libraryReleaseError(reason, "applyCoverFailed"));
    } finally {
      if (isActive(scope)) setBusy(false);
    }
  }

  const activeDraft = draft?.releaseId === releaseId ? draft : undefined;
  const coverCurrent = cover?.release_id === releaseId;
  const targetConflict = Boolean(
    !activeDraft &&
      coverCurrent &&
      applyTarget &&
      cover &&
      cover.pending_generation !== applyTarget,
  );
  const applyPendingAvailable =
    coverCurrent &&
    Boolean(cover?.pending_generation) &&
    (!applyTarget || cover?.pending_generation === applyTarget);
  const pending =
    activeDraft?.kind === "candidate"
      ? { imageSrc: activeDraft.thumbnailSrc, checksum: undefined }
      : activeDraft?.kind === "file"
        ? { imageSrc: draftPreview, checksum: undefined }
        : cover?.pending_generation
          ? {
              imageSrc: imageURL(cover.pending_generation),
              checksum: cover.pending_sha256,
            }
          : undefined;

  const model: ReleaseCoverEditorModel = {
    releaseId,
    selected: cover?.selected_generation
      ? {
          imageSrc: imageURL(cover.selected_generation),
          checksum: cover.selected_sha256,
        }
      : undefined,
    pending,
    fileInput,
    busy,
    savePendingDisabled: !file || !acceptableImage(file) || busy,
    applyDisabled:
      busy || !cover || !epoch || (!activeDraft && !applyPendingAvailable),
    retryDisabled: busy || !epoch || !cover?.selected_generation,
    onFileChange: chooseFile,
    onSavePending: armFile,
    onApply: () => void applyCover(),
    onRetry: () => void retrySelected(),
    onDismiss: dismiss,
    candidates: {
      status: candidateLoad.status,
      items: candidateLoad.status === "loaded" ? candidateLoad.items : [],
      error:
        candidateLoad.status === "error"
          ? displayText(candidateLoad.text)
          : undefined,
      stagedId: activeDraft?.kind === "candidate" ? activeDraft.id : undefined,
      disabled: busy || !cover,
      onReveal: revealCandidates,
      onRetry: retryCandidates,
      onSelect: chooseCandidate,
    },
    warning: cover?.warning
      ? displayText(
          libraryReleaseText("coverWarning", { warning: cover.warning }),
        )
      : undefined,
    notice: notice ? displayText(notice) : undefined,
    error: targetConflict
      ? displayText(libraryReleaseText("coverCandidateConflict"))
      : error
        ? displayText(error)
        : undefined,
  };

  return (
    <ReleaseCoverEditorDataBinder model={model}>
      {children}
    </ReleaseCoverEditorDataBinder>
  );
}
