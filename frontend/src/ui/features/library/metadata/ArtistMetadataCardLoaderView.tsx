import { AppButton } from "../../../components/AppButton";
import type { Locale } from "../../../i18n/types";
import {
  ArtistMetadataCard,
  type ArtistMetadataCardProps,
  artistMetadataCardMessages,
} from "../ArtistMetadataCard";
import type { LibraryModelReader } from "../libraryModelSource";

type CardModel = Omit<ArtistMetadataCardProps, "locale">;

export type ArtistMetadataCardReadModel = {
  card?: CardModel;
  loading: boolean;
  /** Present when the read failed; an empty detail still renders the notice. */
  readError?: string;
  onRetry: () => void;
};

export type ArtistMetadataCardSource =
  | CardModel
  | LibraryModelReader<ArtistMetadataCardReadModel>;

/** Shared load/error shell around the artist metadata card. */
function ArtistMetadataCardLoaderView({
  locale,
  card,
  loading,
  readError,
  onRetry,
}: ArtistMetadataCardReadModel & { locale: Locale }) {
  const text = artistMetadataCardMessages[locale];
  return (
    <div className="grid gap-2">
      {card && <ArtistMetadataCard {...card} locale={locale} />}
      {loading && <p role="status">{text.loading}</p>}
      {readError !== undefined && (
        <div className="flex flex-wrap items-center gap-2">
          <p role="alert">
            {text.readError} {readError}
          </p>
          <AppButton onPress={onRetry}>{text.retry}</AppButton>
        </div>
      )}
    </div>
  );
}

function ReadArtistMetadataCard({
  useModel,
  locale,
}: {
  useModel: () => ArtistMetadataCardReadModel | null;
  locale: Locale;
}) {
  const model = useModel();
  return model ? (
    <ArtistMetadataCardLoaderView {...model} locale={locale} />
  ) : null;
}

export function ArtistMetadataCardOutlet({
  source,
  locale,
}: {
  source: ArtistMetadataCardSource;
  locale: Locale;
}) {
  return "useModel" in source ? (
    <ReadArtistMetadataCard
      key={source.key}
      useModel={source.useModel}
      locale={locale}
    />
  ) : (
    <ArtistMetadataCard {...source} locale={locale} />
  );
}
