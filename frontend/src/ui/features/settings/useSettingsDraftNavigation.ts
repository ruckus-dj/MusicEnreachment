import { useEffect, useRef, useState } from "react";
import { navigateHash } from "../../app/hashLocation";
import type { SettingsDraftNavigation } from "./settingsInteractions";
import { parseSettingsRoute } from "./settingsRoute";

/** Leave decisions belong to Settings; the draft source only saves or discards. */
export function useSettingsDraftNavigation(model?: SettingsDraftNavigation) {
  const [destination, setDestination] = useState<string>();
  const [error, setError] = useState<string>();
  const bypassNextNavigation = useRef(false);
  const acceptedHash = useRef(
    typeof window === "undefined" ? "" : window.location.hash,
  );
  const enabled = !!model;
  const dirty = model?.dirty ?? false;

  useEffect(() => {
    if (!enabled) return;
    const requestLeave = (hash: string) => {
      setError(undefined);
      setDestination(hash);
    };
    const beforeUnload = (event: BeforeUnloadEvent) => {
      if (!dirty) return;
      event.preventDefault();
      event.returnValue = "";
    };
    const hashChanged = () => {
      const next = window.location.hash;
      if (bypassNextNavigation.current) {
        bypassNextNavigation.current = false;
        acceptedHash.current = next;
        return;
      }
      if (!dirty || parseSettingsRoute(next) || acceptedHash.current === next) {
        acceptedHash.current = next;
        return;
      }
      // The route owner must see the accepted Settings hash until explicit leave.
      window.history.replaceState(
        window.history.state,
        "",
        `${window.location.pathname}${window.location.search}${acceptedHash.current}`,
      );
      requestLeave(next);
    };
    const anchorClicked = (event: MouseEvent) => {
      if (
        !dirty ||
        event.defaultPrevented ||
        event.button !== 0 ||
        event.metaKey ||
        event.ctrlKey ||
        event.shiftKey ||
        event.altKey
      )
        return;
      const target = event.target;
      if (!(target instanceof Element)) return;
      const anchor = target.closest<HTMLAnchorElement>("a[href]");
      if (!anchor || anchor.target || anchor.hasAttribute("download")) return;
      const url = new URL(anchor.href, window.location.href);
      if (
        url.origin !== window.location.origin ||
        url.pathname !== window.location.pathname ||
        url.search !== window.location.search ||
        !url.hash ||
        url.hash === window.location.hash ||
        url.hash === "#content" ||
        parseSettingsRoute(url.hash)
      )
        return;
      event.preventDefault();
      requestLeave(url.hash);
    };
    window.addEventListener("beforeunload", beforeUnload);
    window.addEventListener("hashchange", hashChanged, true);
    window.addEventListener("popstate", hashChanged, true);
    document.addEventListener("click", anchorClicked, true);
    return () => {
      window.removeEventListener("beforeunload", beforeUnload);
      window.removeEventListener("hashchange", hashChanged, true);
      window.removeEventListener("popstate", hashChanged, true);
      document.removeEventListener("click", anchorClicked, true);
    };
  }, [dirty, enabled]);

  const stay = () => {
    setDestination(undefined);
    setError(undefined);
  };
  return {
    open: destination !== undefined,
    error,
    setError,
    stay,
    leave: () => {
      if (destination === undefined) return;
      stay();
      bypassNextNavigation.current = true;
      navigateHash(destination);
    },
  };
}
