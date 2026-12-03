import { Input, Label, TextField } from "react-aria-components";
import { AppButton } from "../../components/AppButton";
import {
  type BackgroundLoadFieldID,
  type BackgroundLoadQueueID,
  type BackgroundLoadValues,
  backgroundLoadFieldErrorID,
  backgroundLoadFieldInputID,
  backgroundLoadQueueFieldIDs,
  backgroundLoadQueueIDs,
} from "./backgroundLoadSettings";
import { SettingsHelpDetails } from "./SettingsHelpDetails";

const english = {
  title: "Background load",
  intro:
    "Independent worker limits for background queues and heavy processes. Changes apply to new work. Lowering a limit lets running jobs finish and pauses new starts until capacity frees.",
  queuesTitle: "Queues",
  queuesHelp:
    "Workers that may start from each queue at once. Coordinator and singleton queues stay fixed and are not listed here.",
  queueSourceScan: "Source scan",
  queueMatchingLocal: "Local matching",
  queuePublicationPreparation: "Publication audio preparation",
  queuePublicationAssets: "Publication assets",
  queueArtistPhoto: "Artist photos",
  queueReleaseCovers: "Release covers",
  queueAcoustId: "AcoustID requests",
  subprocessLimit: "Heavy subprocesses",
  subprocessHelp: "Shared limit for ffmpeg, ffprobe and fpcalc.",
  selfHostedConcurrency: "Self-hosted MusicBrainz concurrency",
  selfHostedHelp:
    "Maximum simultaneous requests to a self-hosted MusicBrainz server. Applies only in self-hosted mode.",
  detailsLabel: "Details",
  details:
    "Queue limits control how many deliveries may start at once. First-audio preparation runs in parallel and builds a private candidate; installation still serializes writes to the same output resources, so this is not a guarantee of concurrent file writes. Publication installation remains serialized by an exclusive mutex and is not configurable here.",
  rangeError: "Enter a whole number from 1 to 32.",
  dirty: "Background load has unsaved changes.",
  save: "Save background load",
} as const;

type BackgroundLoadCopy = Record<keyof typeof english, string>;

const russian: BackgroundLoadCopy = {
  title: "Фоновая нагрузка",
  intro:
    "Независимые лимиты воркеров фоновых очередей и тяжёлых процессов. Изменения применяются к новой работе. При снижении текущие задачи завершаются, а новые запуски ждут освобождения ёмкости.",
  queuesTitle: "Очереди",
  queuesHelp:
    "Сколько воркеров каждой очереди может запускаться одновременно. Координаторы и одиночные очереди фиксированы и здесь не перечислены.",
  queueSourceScan: "Сканирование источников",
  queueMatchingLocal: "Локальное сопоставление",
  queuePublicationPreparation: "Подготовка аудиопубликации",
  queuePublicationAssets: "Материалы публикации",
  queueArtistPhoto: "Фотографии артистов",
  queueReleaseCovers: "Обложки изданий",
  queueAcoustId: "Запросы AcoustID",
  subprocessLimit: "Тяжёлые подпроцессы",
  subprocessHelp: "Общий лимит для ffmpeg, ffprobe и fpcalc.",
  selfHostedConcurrency: "Параллельные запросы к собственному MusicBrainz",
  selfHostedHelp:
    "Максимум одновременных запросов к собственному серверу MusicBrainz. Действует только в режиме собственного сервера.",
  detailsLabel: "Подробнее",
  details:
    "Лимиты очередей определяют, сколько доставок может начаться одновременно. Подготовка первой аудиопубликации выполняется параллельно и создаёт приватного кандидата; установка по-прежнему сериализует запись в одни и те же ресурсы вывода, поэтому это не гарантия параллельной записи файлов. Установка публикации сериализуется отдельной исключительной блокировкой и здесь не настраивается.",
  rangeError: "Введите целое число от 1 до 32.",
  dirty: "Есть несохранённые изменения фоновой нагрузки.",
  save: "Сохранить фоновую нагрузку",
};

const messages: Record<SettingsBackgroundLoadLocale, BackgroundLoadCopy> = {
  en: english,
  ru: russian,
};

const queueLabelKeys: Record<BackgroundLoadQueueID, keyof BackgroundLoadCopy> =
  {
    "source-scan": "queueSourceScan",
    "matching-local": "queueMatchingLocal",
    "publication-preparation": "queuePublicationPreparation",
    "publication-assets": "queuePublicationAssets",
    "library-artist-photo": "queueArtistPhoto",
    "library-release-covers": "queueReleaseCovers",
    "provider-acoustid": "queueAcoustId",
  };

const sectionStyles = {
  panel:
    "min-w-0 rounded-xl border border-[var(--line)] bg-[var(--surface)] p-5 [&>h2]:mb-2 [&>h2]:text-base [&>h2]:font-semibold",
  layout:
    "mt-4 grid gap-6 min-[1000px]:grid-cols-[minmax(0,1fr)_minmax(0,0.65fr)] min-[1000px]:gap-x-8",
  group: "m-0 min-w-0 border-0 p-0",
  groupTitle: "mb-1 p-0 text-sm font-semibold",
  queueGrid: "mt-3 grid gap-4 min-[700px]:grid-cols-2",
  side: "grid content-start gap-5",
  field: "grid min-w-0 gap-1.5 text-sm font-medium text-[var(--ink)]",
  label: "react-aria-Label ui-label text-sm font-medium text-[var(--ink)]",
  technical: "font-mono text-[0.7rem] font-normal text-[var(--muted)]",
  input:
    "react-aria-Input ui-input h-9 min-w-0 w-full rounded-[var(--control-radius)] border border-[var(--control)] bg-[var(--surface)] px-3 text-sm text-[var(--ink)] placeholder:text-[var(--muted)] hover:border-[var(--control)] aria-[invalid=true]:border-[var(--error)] focus-visible:outline-2 focus-visible:outline-[var(--accent)] focus-visible:outline-offset-0",
  help: "m-0 text-xs text-[var(--muted)]",
  error: "m-0 text-xs font-medium text-[var(--error)]",
  dirty: "mt-4 m-0 text-sm",
};

export type SettingsBackgroundLoadLocale = "en" | "ru";

export interface SettingsBackgroundLoadModel {
  locale: SettingsBackgroundLoadLocale;
  values: BackgroundLoadValues;
  invalid: Partial<Record<BackgroundLoadFieldID, boolean>>;
  dirty: boolean;
  saveDisabled: boolean;
  loadError?: {
    message: string;
    retryLabel: string;
    retryDisabled?: boolean;
    onRetry: () => void;
  };
  onChange: (field: BackgroundLoadFieldID, value: string) => void;
  onSave: () => void;
}

function fieldIDs(field: BackgroundLoadFieldID) {
  return {
    input: backgroundLoadFieldInputID(field),
    error: backgroundLoadFieldErrorID(field),
  };
}

function BackgroundLoadField({
  copy,
  field,
  label,
  help,
  helpID,
  value,
  invalid,
  onChange,
}: {
  copy: BackgroundLoadCopy;
  field: BackgroundLoadFieldID;
  label: string;
  help?: string;
  helpID: string;
  value: string;
  invalid: boolean;
  onChange: (value: string) => void;
}) {
  const ids = fieldIDs(field);
  const describedBy = invalid ? `${helpID} ${ids.error}` : helpID;
  return (
    <div className={sectionStyles.field}>
      <TextField value={value} onChange={onChange} className="contents">
        <Label className={sectionStyles.label}>
          {label}{" "}
          <span className={sectionStyles.technical}>
            {field.replace(/^queue:/, "")}
          </span>
        </Label>
        <Input
          id={ids.input}
          type="text"
          inputMode="numeric"
          aria-invalid={invalid}
          aria-describedby={describedBy}
          className={sectionStyles.input}
        />
      </TextField>
      {help && (
        <p id={helpID} className={sectionStyles.help}>
          {help}
        </p>
      )}
      {invalid && (
        <p id={ids.error} className={sectionStyles.error} role="alert">
          {copy.rangeError}
        </p>
      )}
    </div>
  );
}

/**
 * Background queue and process limits. The provider owns validation, draft
 * persistence, conflict resolution and transport; this component only renders
 * the typed model.
 */
export function SettingsBackgroundLoadSection({
  model,
}: {
  model: SettingsBackgroundLoadModel;
}) {
  const copy = messages[model.locale];
  const queuesHelpID = "settings-background-load-queues-help";
  if (model.loadError)
    return (
      <section
        aria-labelledby="settings-background-load-title"
        className={sectionStyles.panel}
      >
        <h2 id="settings-background-load-title">{copy.title}</h2>
        <p role="alert" className={sectionStyles.error}>
          {model.loadError.message}
        </p>
        <AppButton
          className="mt-3 justify-self-start"
          isDisabled={model.loadError.retryDisabled}
          onPress={model.loadError.onRetry}
        >
          {model.loadError.retryLabel}
        </AppButton>
      </section>
    );
  return (
    <section
      aria-labelledby="settings-background-load-title"
      className={sectionStyles.panel}
    >
      <h2 id="settings-background-load-title">{copy.title}</h2>
      <p className={sectionStyles.help}>{copy.intro}</p>
      <div className={sectionStyles.layout}>
        <fieldset className={sectionStyles.group}>
          <legend className={sectionStyles.groupTitle}>
            {copy.queuesTitle}
          </legend>
          <p id={queuesHelpID} className={sectionStyles.help}>
            {copy.queuesHelp}
          </p>
          <div className={sectionStyles.queueGrid}>
            {backgroundLoadQueueIDs.map((queue) => {
              const field = backgroundLoadQueueFieldIDs[queue];
              return (
                <BackgroundLoadField
                  key={queue}
                  copy={copy}
                  field={field}
                  label={copy[queueLabelKeys[queue]]}
                  helpID={queuesHelpID}
                  value={model.values.queueWorkers[queue]}
                  invalid={Boolean(model.invalid[field])}
                  onChange={(value) => model.onChange(field, value)}
                />
              );
            })}
          </div>
        </fieldset>
        <div className={sectionStyles.side}>
          <BackgroundLoadField
            copy={copy}
            field="subprocess_limit"
            label={copy.subprocessLimit}
            help={copy.subprocessHelp}
            helpID="settings-background-load-subprocess-help"
            value={model.values.subprocessLimit}
            invalid={Boolean(model.invalid.subprocess_limit)}
            onChange={(value) => model.onChange("subprocess_limit", value)}
          />
          <BackgroundLoadField
            copy={copy}
            field="musicbrainz_self_hosted_concurrency"
            label={copy.selfHostedConcurrency}
            help={copy.selfHostedHelp}
            helpID="settings-background-load-self-hosted-help"
            value={model.values.musicBrainzSelfHostedConcurrency}
            invalid={Boolean(model.invalid.musicbrainz_self_hosted_concurrency)}
            onChange={(value) =>
              model.onChange("musicbrainz_self_hosted_concurrency", value)
            }
          />
        </div>
      </div>
      <SettingsHelpDetails label={copy.detailsLabel}>
        <p>{copy.details}</p>
      </SettingsHelpDetails>
      {model.dirty && <p className={sectionStyles.dirty}>{copy.dirty}</p>}
      <AppButton
        className="mt-3 justify-self-start"
        isDisabled={model.saveDisabled}
        onPress={model.onSave}
      >
        {copy.save}
      </AppButton>
    </section>
  );
}
