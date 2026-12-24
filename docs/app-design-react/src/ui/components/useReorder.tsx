import { type PointerEvent, useEffect, useRef, useState } from "react";
import type { Locale } from "../i18n/types";

type Drag = {
  from: number;
  pointer: number;
  x: number;
  y: number;
  start: number;
  active: boolean;
  frame: number;
  scroll: Element;
};

function scrollParent(row: Element) {
  for (let node = row.parentElement; node; node = node.parentElement) {
    if (
      /auto|scroll/.test(getComputedStyle(node).overflowY) &&
      node.scrollHeight > node.clientHeight
    )
      return node;
  }
  return document.scrollingElement ?? document.documentElement;
}

// Only the grip captures touch. The rest of the row remains a normal scroll surface.
export function useReorder(
  locale: Locale,
  keys: string[],
  move: (from: number, to: number) => void,
  disabled = false,
) {
  const ru = locale === "ru";
  const rows = useRef(new Map<string, HTMLElement>());
  const drag = useRef<Drag | null>(null);
  const [marker, setMarker] = useState<{ from: number; slot: number }>();
  const [expanded, setExpanded] = useState<string>();
  const signature = keys.length > 1 ? JSON.stringify(keys) : "";
  const suppressClick = useRef(false);
  useEffect(() => {
    function cancel() {
      if (drag.current) cancelAnimationFrame(drag.current.frame);
      drag.current = null;
      setMarker(undefined);
    }
    cancel();
    if (disabled || !signature) return;
    window.addEventListener("blur", cancel);
    return () => {
      window.removeEventListener("blur", cancel);
      if (drag.current) cancelAnimationFrame(drag.current.frame);
      drag.current = null;
    };
  }, [signature, disabled]);

  function insertion({ x, y, scroll }: Drag) {
    const bounds = scroll.getBoundingClientRect();
    if (
      y < Math.max(0, bounds.top) ||
      y >= Math.min(window.innerHeight, bounds.bottom) ||
      x < Math.max(0, bounds.left) ||
      x >= Math.min(window.innerWidth, bounds.right)
    )
      return -1;
    const first = rows.current.get(keys[0])?.getBoundingClientRect();
    const last = rows.current
      .get(keys[keys.length - 1])
      ?.getBoundingClientRect();
    if (
      !first ||
      !last ||
      x < first.left - 8 ||
      x > first.right + 8 ||
      y < first.top - 24 ||
      y > last.bottom + 24
    )
      return -1;
    const slot = keys.findIndex((key) => {
      const rect = rows.current.get(key)?.getBoundingClientRect();
      return rect && y < rect.top + rect.height / 2;
    });
    return slot < 0 ? keys.length : slot;
  }

  function update(d: Drag) {
    const slot = insertion(d);
    setMarker((old) => (old?.slot === slot ? old : { from: d.from, slot }));
    if (slot < 0) return;
    const rect = d.scroll.getBoundingClientRect();
    const top = Math.max(0, rect.top),
      bottom = Math.min(window.innerHeight, rect.bottom);
    const speed =
      Math.max(0, 48 - (bottom - d.y)) - Math.max(0, 48 - (d.y - top));
    if (!speed) return;
    const before = d.scroll.scrollTop;
    d.scroll.scrollTop += Math.sign(speed) * Math.ceil(Math.abs(speed) / 4);
    if (before !== d.scroll.scrollTop)
      d.frame = requestAnimationFrame(() => update(d));
  }

  function finish(e: PointerEvent<HTMLButtonElement>, commit: boolean) {
    const d = drag.current;
    if (!d || d.pointer !== e.pointerId) return;
    drag.current = null;
    cancelAnimationFrame(d.frame);
    setMarker(undefined);
    if (!commit || !d.active) return;
    const slot = insertion({ ...d, x: e.clientX, y: e.clientY });
    const target = slot > d.from ? slot - 1 : slot;
    if (target >= 0 && target !== d.from) move(d.from, target);
  }

  function item(index: number) {
    const line =
      marker?.slot === index
        ? 3
        : marker?.slot === keys.length && index === keys.length - 1
          ? -3
          : 0;
    return {
      ref: (node: HTMLElement | null) => {
        if (node) rows.current.set(keys[index], node);
        else rows.current.delete(keys[index]);
      },
      style: {
        boxShadow: line ? `inset 0 ${line}px var(--accent-strong)` : undefined,
        backgroundColor:
          marker?.from === index ? "var(--accent-soft)" : undefined,
      },
    };
  }
  function handle(index: number, name: string) {
    if (keys.length < 2) return null;
    const label = (ru ? "Позиция" : "Position") + " · " + name;
    const hint = ru
      ? "Перетащите за рукоятку или выберите номер"
      : "Drag the grip or choose a position";
    return (
      <div className="flex shrink-0 items-center" title={hint}>
        <button
          type="button"
          className="grid size-11 touch-none cursor-grab place-items-center rounded-lg text-[var(--muted)] select-none hover:bg-[var(--raised)] active:cursor-grabbing disabled:opacity-40"
          disabled={disabled}
          aria-label={hint + " · " + name}
          onClick={(e) => {
            if (e.detail && suppressClick.current) return;
            const select =
              e.currentTarget.parentElement?.querySelector("select");
            select?.focus();
          }}
          onPointerDown={(e) => {
            if (disabled || drag.current || !e.isPrimary || e.button !== 0)
              return;
            suppressClick.current = false;
            e.currentTarget.setPointerCapture(e.pointerId);
            drag.current = {
              from: index,
              pointer: e.pointerId,
              x: e.clientX,
              y: e.clientY,
              start: e.clientY,
              active: false,
              frame: 0,
              scroll: scrollParent(e.currentTarget),
            };
          }}
          onPointerMove={(e) => {
            const d = drag.current;
            if (
              !d ||
              e.pointerId !== d.pointer ||
              (!d.active && Math.abs(e.clientY - d.start) < 5)
            )
              return;
            suppressClick.current = true;
            d.active = true;
            d.x = e.clientX;
            d.y = e.clientY;
            cancelAnimationFrame(d.frame);
            update(d);
          }}
          onPointerUp={(e) => finish(e, true)}
          onLostPointerCapture={(e) => finish(e, false)}
          onPointerCancel={(e) => finish(e, false)}
        >
          <svg width="20" height="24" aria-hidden="true" fill="currentColor">
            {[5, 12, 19].map((y) => (
              <g key={y}>
                <circle cx="7" cy={y} r="2" />
                <circle cx="14" cy={y} r="2" />
              </g>
            ))}
          </svg>
        </button>
        <select
          aria-label={label}
          disabled={disabled}
          value={index}
          className="min-h-11 min-w-11 cursor-pointer rounded-lg border border-[var(--line)] bg-[var(--surface)] px-1 text-sm tabular-nums"
          onFocus={() => setExpanded(keys[index])}
          onPointerDown={() => setExpanded(keys[index])}
          onBlur={() => setExpanded(undefined)}
          onChange={(e) => move(index, Number(e.target.value))}
        >
          {keys.length > 32 && expanded !== keys[index] ? (
            <option value={index}>{index + 1}</option>
          ) : (
            keys.map((key, i) => (
              <option key={key} value={i}>
                {i + 1}
              </option>
            ))
          )}
        </select>
      </div>
    );
  }
  return { item, handle };
}
