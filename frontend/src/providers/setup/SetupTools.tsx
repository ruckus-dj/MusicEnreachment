import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import { apiResponseError } from "../../api/client/errors";
import { listInstallations, listOperations } from "../../api/generated/client";
import type {
  CatalogBody,
  InstallationResponse,
  InstallPreflightBody,
  OperationResponse,
} from "../../api/generated/client.schemas";
import { useI18n } from "../../app/i18n/host";
import type {
  SetupManagedToolCard,
  SetupScreenToolsStepView,
} from "../../ui/features/setup/SetupScreenView";
import {
  type SetupFeedback,
  setupFeedback,
  setupHttpError,
  setupMessage,
} from "../../ui/features/setup/setupMessages";
import type {
  SetupConfirmInstallOutcome,
  SetupInstallOutcome,
  SetupInstallPlan,
} from "../../ui/features/setup/setupWorkflow";
import { toolInstallIdentity } from "../operations/operationPresentation";
import { useGitHubTokenFormModel } from "../tools/GitHubTokenForm";
import {
  loadManagedToolCatalogs,
  type ManagedToolKind,
  preflightManagedToolInstall,
  startManagedToolInstall,
} from "../tools/toolWorkflow";
import { useOperationProgressModel } from "./OperationProgress";

type Kind = ManagedToolKind;
const kinds: readonly Kind[] = ["ffmpeg", "fpcalc"];
const operationKey = "melotrove.setup.operations";

function savedIds(): string[] {
  const saved =
    window.localStorage.getItem(operationKey)?.split(",").filter(Boolean) || [];
  return [...new Set(saved)];
}

function toolExecutables(kind: Kind): string[] {
  return kind === "ffmpeg" ? ["ffmpeg", "ffprobe"] : ["fpcalc"];
}

export function useSetupToolsModel({
  toolsDirectory,
  onBlockedChange,
  hasGitHubToken = false,
  onGitHubTokenChanged,
  initialSelected,
  onSelectedChange,
}: {
  toolsDirectory: string;
  onBlockedChange?: (blocked: boolean) => void;
  hasGitHubToken?: boolean;
  onGitHubTokenChanged?: () => void | Promise<void>;
  initialSelected?: Partial<Record<Kind, string>>;
  onSelectedChange?: (selected: Partial<Record<Kind, string>>) => void;
}): SetupScreenToolsStepView {
  const { locale } = useI18n();
  const token = useGitHubTokenFormModel({
    hasToken: hasGitHubToken,
    onChanged: onGitHubTokenChanged,
  });
  const [ids, setIds] = useState(savedIds);
  const initialIds = useRef(ids);
  const finishedIds = useRef(new Set<string>());
  const [completed, setCompleted] = useState<OperationResponse[]>([]);
  const [snapshots, setSnapshots] = useState<Record<string, OperationResponse>>(
    {},
  );
  const [installations, setInstallations] = useState<InstallationResponse[]>(
    [],
  );
  const [catalog, setCatalog] = useState<Partial<Record<Kind, CatalogBody>>>(
    {},
  );
  const [selected, setSelected] = useState<Partial<Record<Kind, string>>>(
    () => ({ ...initialSelected }),
  );
  const [pending, setPending] = useState(false);
  const pendingRequest = useRef(false);
  const [error, setError] = useState<SetupFeedback | null>(null);
  const [operationsError, setOperationsError] = useState<SetupFeedback | null>(
    null,
  );
  const [discovering, setDiscovering] = useState(false);
  const mounted = useRef(true);
  const onBlockedChangeRef = useRef(onBlockedChange);
  onBlockedChangeRef.current = onBlockedChange;
  const readyByKind = (kind: Kind) =>
    installations.filter(
      (item) => item.package_kind === kind && item.state === "ready",
    );
  const legacyConflict = kinds.some((kind) => readyByKind(kind).length > 1);
  useEffect(() => {
    onBlockedChangeRef.current?.(legacyConflict);
  }, [legacyConflict]);
  const discover = useCallback(async () => {
    setDiscovering(true);
    setOperationsError(null);
    try {
      const response = await listOperations({ tool_discovery: "install" });
      if (response.status !== 200) throw apiResponseError(response);
      if (!mounted.current) return;
      const active = response.data.operations || [];
      setSnapshots((previous) => ({
        ...previous,
        ...Object.fromEntries(active.map((item) => [item.id, item])),
      }));
      initialIds.current = [
        ...new Set([...initialIds.current, ...active.map((item) => item.id)]),
      ].filter((id) => !finishedIds.current.has(id));
      window.localStorage.setItem(operationKey, initialIds.current.join(","));
      setIds([...initialIds.current]);
    } catch (reason) {
      if (mounted.current)
        setOperationsError(setupFeedback(reason, "unknownError"));
    } finally {
      if (mounted.current) setDiscovering(false);
    }
  }, []);
  useEffect(() => {
    mounted.current = true;
    window.localStorage.setItem(operationKey, initialIds.current.join(","));
    void discover();
    return () => {
      mounted.current = false;
    };
  }, [discover]);

  const loadInstallations = useCallback(async () => {
    const response = await listInstallations();
    if (response.status !== 200) throw apiResponseError(response);
    setInstallations(response.data.installations || []);
  }, []);
  const forget = useCallback((id: string, snapshot: OperationResponse) => {
    setCompleted((previous) => [
      ...previous.filter((item) => item.id !== id),
      snapshot,
    ]);
    finishedIds.current.add(id);
    initialIds.current = initialIds.current.filter((value) => value !== id);
    window.localStorage.setItem(operationKey, initialIds.current.join(","));
    setIds([...initialIds.current]);
  }, []);
  const load = useCallback(async () => {
    if (pendingRequest.current) return;
    pendingRequest.current = true;
    setPending(true);
    setError(null);
    try {
      const [installedResult, catalogsResult] = await Promise.allSettled([
        listInstallations(),
        loadManagedToolCatalogs(setupHttpError),
      ]);
      if (installedResult.status === "rejected") throw installedResult.reason;
      const installed = installedResult.value;
      if (installed.status !== 200) throw apiResponseError(installed);
      setInstallations(installed.data.installations || []);
      if (catalogsResult.status === "rejected") throw catalogsResult.reason;
      setCatalog(catalogsResult.value);
    } catch (reason) {
      setError(setupFeedback(reason, "setupToolsInventoryError"));
    } finally {
      pendingRequest.current = false;
      setPending(false);
    }
  }, []);
  useEffect(() => {
    void load();
  }, [load]);

  const selectedFor = (kind: Kind) => {
    const identity = selected[kind];
    if (!identity) return undefined;
    const releases = catalog[kind]?.releases;
    if (!releases?.length) return identity;
    return releases.some((release) => release.identity === identity)
      ? identity
      : undefined;
  };
  const revision = JSON.stringify([
    toolsDirectory,
    ...kinds.map((kind) =>
      readyByKind(kind).length ? null : selectedFor(kind),
    ),
  ]);
  const currentRevision = useRef({ key: revision });
  useLayoutEffect(() => {
    currentRevision.current = { key: revision };
  }, [revision]);

  async function start(plan: InstallPreflightBody, kind: Kind) {
    if (readyByKind(kind).length) {
      throw setupMessage("readyVersionExists");
    }
    const snapshot = await startManagedToolInstall(
      plan,
      undefined,
      setupHttpError,
    );
    setSnapshots((previous) => ({ ...previous, [snapshot.id]: snapshot }));
    if (!initialIds.current.includes(snapshot.id)) {
      initialIds.current = [...initialIds.current, snapshot.id];
      window.localStorage.setItem(operationKey, initialIds.current.join(","));
      setIds([...initialIds.current]);
    }
  }
  async function install(kind: Kind): Promise<SetupInstallOutcome> {
    if (pendingRequest.current) return { kind: "unavailable" };
    pendingRequest.current = true;
    setPending(true);
    setError(null);
    const requestRevision = currentRevision.current;
    try {
      if (readyByKind(kind).length) {
        throw setupMessage("readyVersionExists");
      }
      const identity = selectedFor(kind);
      if (!identity) throw setupMessage("chooseVersion");
      const plan = await preflightManagedToolInstall(
        kind,
        identity,
        setupHttpError,
      );
      if (!mounted.current || currentRevision.current !== requestRevision)
        return { kind: "unavailable" };
      if (plan.conflicts?.length) {
        return {
          kind: "conflicts",
          plan: Object.freeze({
            kind,
            release: identity,
            executables: Object.freeze(toolExecutables(kind)),
            conflicts: Object.freeze([...plan.conflicts]),
            targets: plan.targets && Object.freeze([...plan.targets]),
            token: plan.preflight_token,
          }),
        };
      }
      await start(plan, kind);
      return { kind: "started" };
    } catch (reason) {
      return {
        kind: "rejected",
        feedback: setupFeedback(reason, "unknownError"),
      };
    } finally {
      pendingRequest.current = false;
      setPending(false);
    }
  }
  async function confirm(
    plan: SetupInstallPlan,
  ): Promise<SetupConfirmInstallOutcome> {
    if (pendingRequest.current) return { kind: "unavailable" };
    pendingRequest.current = true;
    setPending(true);
    setError(null);
    try {
      if (selectedFor(plan.kind) !== plan.release)
        throw setupMessage("staleInstall");
      await start(
        {
          preflight_token: plan.token,
          conflicts: [...plan.conflicts],
          targets: plan.targets ? [...plan.targets] : null,
        },
        plan.kind,
      );
      return { kind: "started" };
    } catch (reason) {
      return {
        kind: "rejected",
        feedback: setupFeedback(reason, "unknownError"),
      };
    } finally {
      pendingRequest.current = false;
      setPending(false);
    }
  }
  const cards: SetupManagedToolCard[] = kinds.map(
    (kind): SetupManagedToolCard => {
      const ready = readyByKind(kind);
      if (ready.length) {
        return {
          kind,
          state: "ready",
          versions: ready.map(({ id, version, active }) => ({
            id,
            version,
            active,
          })),
        };
      }
      return {
        kind,
        state: "install",
        notice: catalog[kind]?.notice,
        releases: catalog[kind]?.releases ?? [],
        selected: selectedFor(kind) ?? null,
        onSelect: (identity) => {
          const next = { ...selected };
          if (identity) next[kind] = identity;
          else delete next[kind];
          setSelected(next);
          onSelectedChange?.(next);
        },
      };
    },
  );
  return {
    locale,
    refresh: legacyConflict ? undefined : { onPress: load },
    managed: legacyConflict
      ? undefined
      : {
          revision,
          cards: { tools: cards },
          requestInstall: install,
          confirmInstall: confirm,
        },
    completed: completed.map((item) => ({
      id: item.id,
      kind: item.kind,
      tool: toolInstallIdentity(item),
    })),
    operations: ids.map((id) => ({
      id,
      source: {
        useModel() {
          return useOperationProgressModel({
            id,
            initial: snapshots[id],
            onSuccess: loadInstallations,
            onFinished: forget,
          });
        },
      },
    })),
    error: error ?? undefined,
    installationConflict: legacyConflict,
    operationError: operationsError
      ? {
          feedback: operationsError,
          onRetry: discover,
        }
      : undefined,
    loadingOperations: discovering,
    pending,
    token,
  };
}
