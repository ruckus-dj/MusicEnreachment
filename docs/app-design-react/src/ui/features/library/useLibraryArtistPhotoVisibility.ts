import { useCallback, useEffect, useMemo, useRef, useState } from "react";

/** Preload margin matching the lazy artist-photo lookup. */
const LIBRARY_ARTIST_PHOTO_VIEWPORT_MARGIN = "200px 0px";

/**
 * Portable lazy-visibility state for artist photo art targets. Cards register
 * their mounted art element through `onPhotoTarget`; this hook observes only
 * the IDs the host declares eligible and reports the subset that has entered
 * the viewport. The host supplies those visible IDs to its data adapter, so
 * this hook owns no fetching and no host state.
 *
 * Visibility latches per registration: leaving the viewport keeps the ID
 * visible so the host never discards an already requested photo. Page changes
 * fence the latched set to the currently eligible IDs.
 */
export function useLibraryArtistPhotoVisibility(
  eligibleIDs: readonly string[],
): {
  onPhotoTarget: (artistId: string, element: HTMLElement | null) => void;
  visibleIDs: ReadonlySet<string>;
} {
  const idsKey = eligibleIDs.join("\u0000");
  const ids = useMemo(
    () => new Set(idsKey ? idsKey.split("\u0000") : []),
    [idsKey],
  );
  const [visibleIDs, setVisibleIDs] = useState<ReadonlySet<string>>(
    () => new Set(),
  );
  const observerRef = useRef<IntersectionObserver | null>(null);
  const elementsRef = useRef(new Map<string, HTMLElement>());
  const elementIDsRef = useRef(new Map<Element, string>());

  const onPhotoTarget = useCallback(
    (artistId: string, element: HTMLElement | null) => {
      const previous = elementsRef.current.get(artistId);
      if (previous === element) return;
      if (previous) {
        observerRef.current?.unobserve(previous);
        elementIDsRef.current.delete(previous);
        elementsRef.current.delete(artistId);
      }
      if (!element || !ids.has(artistId)) return;
      elementsRef.current.set(artistId, element);
      elementIDsRef.current.set(element, artistId);
      observerRef.current?.observe(element);
    },
    [ids],
  );

  useEffect(() => {
    if (typeof IntersectionObserver === "undefined") return;
    const observer = new IntersectionObserver(
      (entries) => {
        const entering = entries.flatMap((entry) => {
          if (!entry.isIntersecting) return [];
          const id = elementIDsRef.current.get(entry.target);
          return id ? [id] : [];
        });
        if (!entering.length) return;
        setVisibleIDs((current) => {
          let changed = false;
          const next = new Set(current);
          for (const id of entering) {
            if (next.has(id)) continue;
            next.add(id);
            changed = true;
          }
          return changed ? next : current;
        });
      },
      { rootMargin: LIBRARY_ARTIST_PHOTO_VIEWPORT_MARGIN },
    );
    observerRef.current = observer;
    for (const element of elementsRef.current.values()) {
      observer.observe(element);
    }
    return () => {
      observer.disconnect();
      observerRef.current = null;
    };
  }, []);

  // Fence the latched visibility set to the current eligible page. Without
  // this, a page change could request a photo for an ID that is no longer
  // mounted and keep observing a stale element.
  useEffect(() => {
    setVisibleIDs((current) => {
      const next = new Set([...current].filter((id) => ids.has(id)));
      return next.size === current.size ? current : next;
    });
    for (const [id, element] of elementsRef.current) {
      if (ids.has(id)) continue;
      observerRef.current?.unobserve(element);
      elementsRef.current.delete(id);
      elementIDsRef.current.delete(element);
    }
  }, [ids]);

  return { onPhotoTarget, visibleIDs };
}
