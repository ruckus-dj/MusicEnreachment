import { AppButton } from "../../components/AppButton";
import type { Locale } from "../../i18n/types";
import { LibraryMissingEditionView } from "./LibraryMissingEditionView";
import {
  type LibraryMissingEditionSource,
  useLibraryMissingEdition,
  useLibraryMissingEditionControls,
} from "./useLibraryMissingEdition";

const chooserToggleCopy = {
  en: {
    open: "Choose an edition",
    closed: "Browse editions",
    hideTracks: "Hide tracks",
    showTracks: "Show tracks",
  },
  ru: {
    open: "Выберите издание",
    closed: "Показать издания",
    hideTracks: "Скрыть треки",
    showTracks: "Показать треки",
  },
} as const;

export type ArtistMissingGroupChooserSource = LibraryMissingEditionSource & {
  /** Show the chooser inline instead of behind the browse button. */
  inline?: boolean;
};

function ArtistMissingGroupChooser({
  locale,
  groupTitle,
  source,
}: {
  locale: Locale;
  groupTitle: string;
  source: ArtistMissingGroupChooserSource;
}) {
  const controls = useLibraryMissingEditionControls(
    source.key,
    !!source.inline,
  );
  const edition = useLibraryMissingEdition(source, controls);
  const { pickerOpen, togglePicker } = controls;
  const content =
    pickerOpen || edition.selectedEditionKey ? (
      <LibraryMissingEditionView
        {...edition}
        locale={locale}
        groupTitle={groupTitle}
      />
    ) : null;
  if (source.inline) return content;

  const copy = chooserToggleCopy[locale];
  const label = edition.soleEdition
    ? pickerOpen
      ? copy.hideTracks
      : copy.showTracks
    : pickerOpen
      ? copy.open
      : copy.closed;
  return (
    <div className="grid min-w-0 gap-2">
      <AppButton aria-expanded={pickerOpen} onPress={togglePicker}>
        {label}
      </AppButton>
      {content}
    </div>
  );
}

export function ArtistMissingGroupChooserOutlet({
  locale,
  groupTitle,
  source,
}: {
  locale: Locale;
  groupTitle: string;
  source: ArtistMissingGroupChooserSource;
}) {
  return (
    <ArtistMissingGroupChooser
      key={source.key}
      source={source}
      locale={locale}
      groupTitle={groupTitle}
    />
  );
}
