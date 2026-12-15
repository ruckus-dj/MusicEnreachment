import { useState } from "react";
import type { Locale } from "../../i18n/types";
import { CapturedTagsInspector } from "../matching/MatchingEvidenceInspector";
import { IncomingTagEncodingReviewOutlet } from "./IncomingTagEncodingReviewOutlet";
import type { IncomingTagComparisonSource } from "./incomingTagComparisonModel";

const messages = {
  en: {
    comparison: "Compare file tags",
    description:
      "Readable tags are shown below. Open a file’s captured tags to see the originals.",
    disc: "Disc number",
    track: "Track number",
    title: "Title",
    artist: "Track artist (ARTIST)",
    albumArtist: "Album artist (ALBUMARTIST)",
    album: "Album",
    date: "Date",
    catalog: "Catalog number",
    country: "Release country",
    releaseMBID: "Release MBID",
    isrc: "ISRC",
    missing: "Not set",
    unavailableTags: "Captured tags are unavailable for this file.",
    noFiles: "No files available to compare.",
    file: (index: number) => `File ${index}`,
    different: "Differs",
    corrected: "Corrected",
    correction: (saved: string, proposed: string) =>
      `Tag corrections: ${saved} saved · ${proposed} proposed`,
    fallback: "No ALBUMARTIST. The grouping rule uses original ARTIST:",
    usesArtist: "ARTIST used where ALBUMARTIST is missing",
    neighbors: "Other groups in the same folder",
    reconstructed:
      "Reconstructed from current original tags, not a record of the original grouping.",
    noNeighbors: "No other incoming groups share a known source folder.",
    manual:
      "A group was edited manually; tags cannot explain its saved membership.",
    unavailable:
      "The current tags do not establish one grouping key per group.",
    conflict:
      "Conflicting release MBIDs can separate a file into its own group.",
    sameKey:
      "No difference in the reconstructed key. Files discovered later can form a separate group.",
    current: "This group",
    neighbor: "Other group",
    unnamedGroup: "Unnamed group",
  },
  ru: {
    comparison: "Сравнить теги файлов",
    description:
      "Ниже — читаемые теги. Чтобы увидеть оригиналы, раскройте исходные теги файла.",
    disc: "Номер диска",
    track: "Номер трека",
    title: "Название",
    artist: "Исполнитель трека (ARTIST)",
    albumArtist: "Исполнитель альбома (ALBUMARTIST)",
    album: "Альбом",
    date: "Дата",
    catalog: "Номер по каталогу",
    country: "Страна издания",
    releaseMBID: "MBID издания",
    isrc: "ISRC",
    missing: "Не задано",
    unavailableTags: "Исходные теги этого файла недоступны.",
    noFiles: "Нет файлов для сравнения.",
    file: (index: number) => `Файл ${index}`,
    different: "Отличается",
    corrected: "Исправлено",
    correction: (saved: string, proposed: string) =>
      `Поправки тегов: сохранено ${saved} · предложено ${proposed}`,
    fallback:
      "Нет ALBUMARTIST. Правило группировки использует исходный ARTIST:",
    usesArtist: "При отсутствии ALBUMARTIST используется ARTIST",
    neighbors: "Другие группы в той же папке",
    reconstructed:
      "Реконструкция по текущим исходным тегам, а не объяснение исходной группировки.",
    noNeighbors: "Нет других входящих групп в известных папках этих файлов.",
    manual:
      "Одна из групп изменена вручную. Теги не объясняют её сохранённый состав.",
    unavailable:
      "Текущие теги не позволяют определить единый ключ для каждой группы.",
    conflict:
      "При конфликте MBID изданий файл может образовать отдельную группу.",
    sameKey:
      "В восстановленных ключах нет отличий. Файлы, найденные позже, могут образовать отдельную группу.",
    current: "Эта группа",
    neighbor: "Другая группа",
    unnamedGroup: "Группа без названия",
  },
};
const numbers: Record<Locale, Intl.NumberFormat> = {
  en: new Intl.NumberFormat("en"),
  ru: new Intl.NumberFormat("ru"),
};

function Values({
  values,
  missing,
}: {
  values: readonly string[];
  missing: string;
}) {
  if (!values.length)
    return <span className="text-[var(--muted)]">{missing}</span>;
  if (values.length === 1) return <bdi>{values[0]}</bdi>;
  const occurrences = new Map<string, number>();
  return (
    <ol className="m-0 list-decimal ps-5">
      {values.map((value) => {
        const occurrence = (occurrences.get(value) ?? 0) + 1;
        occurrences.set(value, occurrence);
        return (
          <li key={`${occurrence}:${value}`}>
            <bdi>{value}</bdi>
          </li>
        );
      })}
    </ol>
  );
}

export function IncomingTagComparisonView({
  locale,
  source,
}: {
  locale: Locale;
  source: IncomingTagComparisonSource;
}) {
  const [open, setOpen] = useState(false);
  const copy = messages[locale];
  const comparison = open ? source.read() : undefined;
  const number = numbers[locale];
  return (
    <details
      className="@container min-w-0 wrap-anywhere rounded-md border border-[var(--line)] bg-[var(--surface)] px-3 py-2 text-sm"
      onToggle={(event) => setOpen(event.currentTarget.open)}
    >
      <summary className="cursor-pointer rounded font-medium focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--focus)]">
        {copy.comparison}
      </summary>
      {comparison ? (
        <div className="mt-3 space-y-4">
          <section aria-label={copy.neighbors}>
            <h3 className="font-semibold">{copy.neighbors}</h3>
            {comparison.neighbors.length ? (
              <>
                <p className="mt-1 text-[var(--muted)]">{copy.reconstructed}</p>
                <ul className="m-0 mt-2 list-none space-y-2 p-0">
                  {comparison.neighbors.map((neighbor) => (
                    <li
                      key={neighbor.key}
                      className="border-t border-[var(--line)] pt-2"
                    >
                      <p className="font-medium">
                        <bdi>{neighbor.name || copy.unnamedGroup}</bdi>
                      </p>
                      <p className="text-[var(--muted)]">
                        <bdi>{neighbor.folder}</bdi>
                      </p>
                      {neighbor.currentUsesArtist ? (
                        <p>
                          {copy.current}: {copy.usesArtist}
                        </p>
                      ) : null}
                      {neighbor.neighborUsesArtist ? (
                        <p>
                          {copy.neighbor}: {copy.usesArtist}
                        </p>
                      ) : null}
                      {neighbor.differences.length ? (
                        <dl className="mt-2 space-y-2">
                          {neighbor.differences.map(
                            ({ key, current, neighbor: other }) => (
                              <div key={key}>
                                <dt className="font-medium">{copy[key]}</dt>
                                <dd className="m-0">
                                  <span className="text-[var(--muted)]">
                                    {copy.current}:{" "}
                                  </span>
                                  <Values
                                    values={current}
                                    missing={copy.missing}
                                  />
                                </dd>
                                <dd className="m-0">
                                  <span className="text-[var(--muted)]">
                                    {copy.neighbor}:{" "}
                                  </span>
                                  <Values
                                    values={other}
                                    missing={copy.missing}
                                  />
                                </dd>
                              </div>
                            ),
                          )}
                        </dl>
                      ) : (
                        <p>
                          {neighbor.reason === "fields"
                            ? copy.sameKey
                            : copy[neighbor.reason]}
                        </p>
                      )}
                    </li>
                  ))}
                </ul>
              </>
            ) : (
              <p className="mt-1 text-[var(--muted)]">{copy.noNeighbors}</p>
            )}
          </section>
          <p className="text-[var(--muted)]">{copy.description}</p>
          {source.encoding ? (
            <IncomingTagEncodingReviewOutlet
              source={source.encoding}
              locale={locale}
            />
          ) : null}
          {comparison.files.length ? (
            <ul className="m-0 list-none space-y-3 p-0">
              {comparison.files.map((file, i) => (
                <li
                  key={file.id}
                  className="border-t border-[var(--line)] pt-3"
                >
                  <h3 className="font-semibold">
                    <bdi>{file.name || copy.file(i + 1)}</bdi>
                  </h3>
                  {file.tags ? (
                    <>
                      {file.correction ? (
                        <p className="mt-1 text-[var(--muted)]">
                          {copy.correction(
                            number.format(file.correction.automatic),
                            number.format(file.correction.candidates),
                          )}
                        </p>
                      ) : null}
                      {file.fallbackArtist ? (
                        <div className="mt-1">
                          {copy.fallback}{" "}
                          <Values
                            values={file.fallbackArtist}
                            missing={copy.missing}
                          />
                        </div>
                      ) : null}
                      <CapturedTagsInspector
                        locale={locale}
                        rawTags={file.tags}
                        displayTags={file.displayTags}
                        lazy
                      />
                      <dl className="m-0 mt-2 grid gap-2 @min-[34rem]:grid-cols-2 @min-[54rem]:grid-cols-3">
                        {file.fields.map(
                          ({ key, values, different, corrected }) => (
                            <div
                              key={key}
                              className={`min-w-0 rounded px-2 py-1 ${different ? "bg-[var(--accent-soft)]" : "bg-[var(--raised)]"}`}
                            >
                              <dt className="font-medium">{copy[key]}</dt>
                              <dd className="m-0">
                                <Values
                                  values={values}
                                  missing={copy.missing}
                                />
                                {different || corrected ? (
                                  <span className="block text-xs">
                                    {[
                                      different ? copy.different : "",
                                      corrected ? copy.corrected : "",
                                    ]
                                      .filter(Boolean)
                                      .join(" · ")}
                                  </span>
                                ) : null}
                              </dd>
                            </div>
                          ),
                        )}
                      </dl>
                    </>
                  ) : (
                    <p className="mt-1 text-[var(--muted)]">
                      {copy.unavailableTags}
                    </p>
                  )}
                </li>
              ))}
            </ul>
          ) : (
            <p className="text-[var(--muted)]">{copy.noFiles}</p>
          )}
        </div>
      ) : null}
    </details>
  );
}
