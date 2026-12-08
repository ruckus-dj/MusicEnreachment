import { type RefObject, useEffect } from "react";

export function focusView(
  target: HTMLElement | null | undefined,
  {
    scroll,
    preventScroll,
    scrollFirst,
  }: {
    scroll?: ScrollIntoViewOptions;
    preventScroll?: boolean;
    scrollFirst?: boolean;
  } = {},
) {
  if (!target) return false;
  if (scroll && scrollFirst) target.scrollIntoView?.(scroll);
  if (preventScroll === undefined) target.focus();
  else target.focus({ preventScroll });
  if (scroll && !scrollFirst) target.scrollIntoView?.(scroll);
  return true;
}

export function useViewFocus(
  ref: RefObject<HTMLElement | null>,
  key: string | boolean | null | undefined,
  scrollToStart = false,
) {
  useEffect(() => {
    if (!key) return;
    focusView(ref.current, {
      scroll: scrollToStart ? { block: "start" } : undefined,
      preventScroll: scrollToStart ? true : undefined,
    });
  }, [key, ref, scrollToStart]);
}
