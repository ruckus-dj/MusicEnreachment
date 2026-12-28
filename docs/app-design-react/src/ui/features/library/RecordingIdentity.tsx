import type { Locale } from "../../i18n/types";

type Tags = Record<string, string[]>;
type Projection = { tags: Tags; relative_path: string | null };
export type Recording = {
  namespace: "musicbrainz" | "local";
  id: string;
  label: string;
};
export type Source = {
  provider: string;
  edition_id: string;
  provider_track_id: string;
};
export type IdentityPosition = {
  release_id: string;
  position_id: string;
  medium: number;
  position: number;
  track_id: string;
  recording_id: string;
  live: Source | null;
  album: Source | null;
  pin: Source | null;
  effective: Source | null;
  current: {
    tags: Tags;
    relative_path: string;
    output_epoch: string;
    generation: string;
    source: Source | null;
  } | null;
  published: boolean;
  origin_unknown: boolean;
  pending: boolean;
  pending_proven: boolean;
  pending_source: Source | null;
  provider_recording: Recording | null;
  recording_bound_before: boolean;
  recording_bound_after: boolean;
  effects: {
    complete: boolean;
    file: "unchanged" | "unpublished" | "blocked";
    before: Projection | null;
    after: Projection | null;
  };
};
export type IdentityCounts = {
  affected_positions: number;
  affected_releases: number;
};
export type IdentityIntent = {
  release_id: string;
  recording_id: string;
  provider: Recording["namespace"];
  current_id: string;
  target_id: string;
};
export type IdentityPreview = IdentityCounts &
  IdentityIntent & {
    current: Recording;
    target: Recording;
    method_before: "automatic" | "manual" | "";
    needs_approval: boolean;
    token?: string;
    complete: boolean;
    positions: IdentityPosition[];
    blockers: { code: string; release_id: string; position_id: string }[];
  };

const text = (value: unknown) => typeof value === "string" && !!value.trim();
const positive = (n: number) => Number.isSafeInteger(n) && n > 0;
const identifier = (v: string) =>
  typeof v === "string" &&
  /^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/i.test(v) &&
  v !== "00000000-0000-0000-0000-000000000000";
const validKey = (r: Recording) =>
  !!r &&
  text(r.label) &&
  identifier(r.id) &&
  (r.namespace === "local" || r.namespace === "musicbrainz");
const source = (s: Source | null) =>
  s === null ||
  (!!s &&
    text(s.provider) &&
    s.provider === s.provider.toLowerCase() &&
    identifier(s.edition_id) &&
    identifier(s.provider_track_id));
const projection = (p: Projection | null, published: boolean) =>
  !!p &&
  (text(p.relative_path) || (!published && p.relative_path === null)) &&
  !!p.tags &&
  typeof p.tags === "object" &&
  !Array.isArray(p.tags) &&
  Object.entries(p.tags).every(
    ([k, v]) =>
      text(k) && Array.isArray(v) && v.every((x) => typeof x === "string"),
  );

export function matchesIntent(
  plan: IdentityPreview,
  expected?: IdentityIntent,
) {
  return (
    !!expected &&
    !!plan &&
    plan.release_id === expected.release_id &&
    identifier(plan.release_id) &&
    plan.recording_id === expected.recording_id &&
    identifier(plan.recording_id) &&
    plan.provider === expected.provider &&
    (plan.provider === "local" || plan.provider === "musicbrainz") &&
    plan.current_id === expected.current_id &&
    identifier(plan.current_id) &&
    plan.target_id === expected.target_id &&
    identifier(plan.target_id) &&
    plan.current_id.toLowerCase() !== plan.target_id.toLowerCase()
  );
}

export function completeIdentity(
  plan: IdentityPreview,
  expected?: IdentityIntent,
) {
  if (
    !matchesIntent(plan, expected) ||
    plan.complete !== true ||
    typeof plan.token !== "string" ||
    !/^[0-9a-f]{64}$/.test(plan.token) ||
    !Array.isArray(plan.blockers) ||
    plan.blockers.length ||
    !validKey(plan.current) ||
    !validKey(plan.target) ||
    plan.current.namespace !== plan.provider ||
    plan.target.namespace !== plan.provider ||
    plan.current.id !== plan.current_id ||
    plan.target.id !== plan.target_id ||
    !["automatic", "manual"].includes(plan.method_before) ||
    plan.needs_approval !== (plan.method_before === "manual") ||
    !Array.isArray(plan.positions) ||
    !plan.positions.length ||
    plan.positions.length !== plan.affected_positions ||
    new Set(plan.positions.map((p) => p?.position_id)).size !==
      plan.affected_positions ||
    new Set(plan.positions.map((p) => p?.release_id)).size !==
      plan.affected_releases ||
    !plan.positions.some((p) => p?.release_id === plan.release_id)
  )
    return false;
  return plan.positions.every(
    (p) =>
      !!p &&
      p.recording_id === plan.recording_id &&
      [p.release_id, p.position_id, p.track_id, p.recording_id].every(
        identifier,
      ) &&
      positive(p.medium) &&
      positive(p.position) &&
      [p.live, p.album, p.pin, p.effective, p.pending_source].every(source) &&
      [
        p.published,
        p.origin_unknown,
        p.pending,
        p.pending_proven,
        p.recording_bound_before,
        p.recording_bound_after,
      ].every((v) => typeof v === "boolean") &&
      (!p.pending || p.pending_proven) &&
      (p.provider_recording === null
        ? !p.recording_bound_before && !p.recording_bound_after
        : validKey(p.provider_recording)) &&
      (p.published
        ? !!p.current &&
          identifier(p.current.output_epoch) &&
          identifier(p.current.generation) &&
          projection(p.current, true) &&
          source(p.current.source) &&
          (p.origin_unknown || p.current.source !== null)
        : p.current === null && !p.origin_unknown) &&
      p.effects?.complete === true &&
      p.effects.file === (p.published ? "unchanged" : "unpublished") &&
      projection(p.effects.before, p.published) &&
      projection(p.effects.after, p.published),
  );
}

const reasons: Record<string, [string, string]> = {
  source_unavailable: ["Каталог недоступен", "Catalogue unavailable"],
  target_unverified: ["Цель не проверена", "Target unverified"],
  binding_changed: ["Связь изменилась", "Binding changed"],
  target_owned: ["Целевая запись занята", "Target already owned"],
  foreign_position: ["Связь другой позиции", "Foreign position link"],
  manual_conflict: [
    "Не доказана сохранность ручных решений",
    "Cannot verify manual edits",
  ],
  missing_snapshot: ["Неполный снимок", "Missing snapshot"],
  active_publication: ["Идёт публикация", "Publication active"],
  pending_unverified: [
    "Не проверена отложенная установка",
    "Pending installation unverified",
  ],
  projection_unverified: [
    "Не проверены будущие теги или путь",
    "Future tags or path unverified",
  ],
  path_conflict: ["Путь занят", "Path conflict"],
  review_pending: ["Ожидается разбор", "Review pending"],
};

export function IdentityDetails({
  plan,
  intent,
  locale,
  labels,
}: {
  plan: IdentityPreview;
  intent?: IdentityIntent;
  locale: Locale;
  labels?: { id: string; label: string }[];
}) {
  const ru = locale === "ru";
  const key = (s?: Source | null) =>
    s
      ? [s.provider, s.edition_id, s.provider_track_id].join(" · ")
      : s === null
        ? "—"
        : "?";
  const rec = (r?: Recording | null) =>
    r ? [r.namespace, r.label, r.id].join(" · ") : "?";
  const flag = (b?: boolean) =>
    typeof b !== "boolean" ? "?" : b ? (ru ? "да" : "yes") : ru ? "нет" : "no";
  const nil = "00000000-0000-0000-0000-000000000000";
  const rows = Array.isArray(plan.positions) ? plan.positions : [];
  const blockers =
    Array.isArray(plan.blockers) &&
    plan.blockers.map((b) => (
      <p role="alert" key={[b?.release_id, b?.position_id, b?.code].join("/")}>
        {b?.release_id &&
          b.release_id !== nil &&
          [b.release_id, b.position_id !== nil && b.position_id]
            .filter(Boolean)
            .join(" · ")}{" "}
        {b && Object.hasOwn(reasons, b.code)
          ? reasons[b.code][ru ? 0 : 1]
          : ru
            ? "Смена недоступна"
            : "Change unavailable"}
      </p>
    ));
  if (
    plan.method_before === "" &&
    Array.isArray(plan.blockers) &&
    plan.blockers.some((b) => b?.code === "binding_changed")
  )
    return (
      <section className="grid gap-3 text-sm wrap-anywhere">{blockers}</section>
    );
  return (
    <section className="grid gap-3 text-sm wrap-anywhere">
      <strong>
        {rec(plan.current)} → {rec(plan.target)}
      </strong>
      <p>
        {ru ? "Назначение" : "Assignment"} ·{" "}
        {plan.method_before === "manual"
          ? ru
            ? "Ручное"
            : "Manual"
          : plan.method_before === "automatic"
            ? ru
              ? "Автоматическое"
              : "Automatic"
            : "?"}{" "}
        → {ru ? "ручное" : "manual"}
      </p>
      <strong>
        {ru ? "Альбомов" : "Albums"} · {plan.affected_releases} ·{" "}
        {ru ? "Позиций" : "Positions"} · {plan.affected_positions}
      </strong>
      <p>
        {ru
          ? "Прогноз пути относится только к штатной перепубликации с сохранением существующего пути. Для первой публикации путь не прогнозируется."
          : "The path forecast covers ordinary republication retaining the existing path. No path is predicted for first publication."}
      </p>
      {blockers}
      {rows.map(
        (p) =>
          p && (
            <article
              key={p.position_id}
              className="grid gap-1 border-t border-[var(--line)] pt-2"
            >
              <strong>
                {labels?.find((item) => item.id === p.position_id)?.label ??
                  p.release_id}{" "}
                · {p.medium}/{p.position}
              </strong>
              <p>
                {ru ? "Позиция" : "Position"} · {p.position_id} ·{" "}
                {ru ? "Трек" : "Track"} · {p.track_id} ·{" "}
                {ru ? "Запись медиатеки" : "Library recording"} ·{" "}
                {p.recording_id}
              </p>
              <p>
                {ru ? "Каталог" : "Live"} · {key(p.live)} ·{" "}
                {ru ? "Альбом" : "Album"} · {key(p.album)}
              </p>
              <p>
                {ru ? "Фиксация" : "Pin"} · {key(p.pin)} ·{" "}
                {ru ? "Источник" : "Effective"} · {key(p.effective)}
              </p>
              <p>
                {ru ? "Запись источника" : "Source recording"} ·{" "}
                {rec(p.provider_recording)} · {ru ? "Связана" : "Bound"} ·{" "}
                {flag(p.recording_bound_before)} →{" "}
                {flag(p.recording_bound_after)}
              </p>
              <p>
                {ru ? "Отложенная установка" : "Pending installation"} ·{" "}
                {flag(p.pending)} · {key(p.pending_source)}
                {p.pending && (ru ? " · проверена " : " · verified ")}
                {p.pending && flag(p.pending_proven)}
              </p>
              <p>
                CURRENT ·{" "}
                {p.published === false && p.current === null
                  ? ru
                    ? "не опубликовано"
                    : "unpublished"
                  : p.origin_unknown
                    ? ru
                      ? "происхождение неизвестно"
                      : "origin unknown"
                    : key(p.current?.source)}
                {p.current &&
                  ` · ${p.current.output_epoch}/${p.current.generation} · ${p.current.relative_path}`}
              </p>
              {p.effects?.complete !== true ||
              !projection(p.effects.before, p.published) ||
              !projection(p.effects.after, p.published) ? (
                <p role="alert">
                  {ru ? "Последствия не проверены" : "Effects unverified"}
                </p>
              ) : p.effects.file === "blocked" ? (
                <p role="alert">
                  {ru ? "Изменение заблокировано" : "Change blocked"}
                </p>
              ) : (
                p.effects.file === "unchanged" &&
                p.published &&
                p.current && <p>{ru ? "Файл не меняется" : "File unchanged"}</p>
              )}
              {p.effects?.complete &&
                p.effects.before?.tags &&
                p.effects.after?.tags &&
                Array.from(
                  new Set([
                    ...Object.keys(p.effects.before.tags),
                    ...Object.keys(p.effects.after.tags),
                  ]),
                ).map((tag) => {
                  const before = JSON.stringify(p.effects.before?.tags[tag]);
                  const after = JSON.stringify(p.effects.after?.tags[tag]);
                  return (
                    before !== after && (
                      <p key={tag}>
                        {tag} · {before ?? "—"} → {after ?? "—"}
                      </p>
                    )
                  );
                })}
              <details>
                <summary>
                  {ru
                    ? "Теги и путь · CURRENT / до / после · [] — очистка"
                    : "Tags and path · CURRENT / before / after · [] means cleared"}
                </summary>
                {[p.current, p.effects?.before, p.effects?.after].map(
                  (item, i) => {
                    const title = (
                      ru
                        ? ["CURRENT", "До", "После"]
                        : ["CURRENT", "Before", "After"]
                    )[i];
                    return (
                      <div key={title}>
                        <strong>
                          {title} · {item?.relative_path ?? "—"}
                        </strong>
                        <pre className="whitespace-pre-wrap">
                          {JSON.stringify(item?.tags, null, 2)}
                        </pre>
                      </div>
                    );
                  },
                )}
              </details>
            </article>
          ),
      )}
      {!completeIdentity(plan, intent) && (
        <p role="alert">
          {ru
            ? "Подтверждение недоступно. Проверьте полноту данных и конфликты."
            : "Confirmation unavailable. Check missing data and conflicts."}
        </p>
      )}
    </section>
  );
}
