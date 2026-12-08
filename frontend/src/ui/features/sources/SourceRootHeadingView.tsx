import { useRef } from "react";
import { useViewFocus } from "../../components/useViewFocus";

const messages = {
  en: {
    back: "Back to sources",
    incoming: "Review groups",
  },
  ru: {
    back: "К списку источников",
    incoming: "Разобрать группы",
  },
} as const;

const linkClass =
  "text-sm font-medium text-[var(--accent-strong)] underline-offset-2 hover:underline";

export function SourceRootHeadingView({
  locale,
  title,
  headingId,
  sourcesHref,
  incomingHref,
  path,
}: {
  locale: "en" | "ru";
  title: string;
  headingId?: string;
  sourcesHref: string;
  incomingHref?: string;
  path?: string;
}) {
  const copy = messages[locale];
  const headingRef = useRef<HTMLHeadingElement>(null);
  useViewFocus(headingRef, true);
  return (
    <header className="flex flex-wrap items-end justify-between gap-3 pb-2">
      <div className="grid min-w-0 gap-1">
        <h1
          ref={headingRef}
          id={headingId}
          tabIndex={-1}
          className="m-0 text-[26px]/[1.2] font-semibold tracking-[-.02em] wrap-anywhere"
        >
          {title}
        </h1>
        {path && (
          <p className="m-0 wrap-anywhere font-mono text-xs text-[var(--muted)]">
            <code>{path}</code>
          </p>
        )}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <a className={linkClass} href={sourcesHref}>
          {copy.back}
        </a>
        {incomingHref && (
          <a className={linkClass} href={incomingHref}>
            {copy.incoming}
          </a>
        )}
      </div>
    </header>
  );
}
