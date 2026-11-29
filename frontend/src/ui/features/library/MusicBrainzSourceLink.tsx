import { AppIcon } from "../../components/AppIcon";

const copy = {
  en: {
    label: "MusicBrainz",
    title: "Open on MusicBrainz in a new tab",
  },
  ru: {
    label: "MusicBrainz",
    title: "Открыть в MusicBrainz в новой вкладке",
  },
} as const;

/**
 * One provider-page anchor shared by every library surface. The host owns the
 * destination, so the portable UI never assumes the official host or an API
 * path. Without a resolved object page the link is simply absent.
 */
export function MusicBrainzSourceLink({
  href,
  locale,
}: {
  href?: string | null;
  locale: "en" | "ru";
}) {
  if (!href) return null;
  const text = copy[locale];
  return (
    <a
      href={href}
      target="_blank"
      rel="noreferrer"
      title={text.title}
      className="inline-flex items-center gap-1 font-medium text-[var(--accent-strong)] underline-offset-2 hover:underline focus-visible:outline-2 focus-visible:outline-[var(--focus)] focus-visible:outline-offset-2"
    >
      {text.label}
      <AppIcon name="external" className="size-3 flex-none" />
    </a>
  );
}
