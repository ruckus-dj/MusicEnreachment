import { AppButton } from "../../components/AppButton";
import { firstPublicationPreviewMessages } from "./firstPublicationPreviewMessages";

export function LibraryPositionPreviewButton({
  locale,
  pending,
  disabled,
  onPreview,
}: {
  locale: "en" | "ru";
  pending?: boolean;
  disabled?: boolean;
  onPreview: () => void;
}) {
  const text = firstPublicationPreviewMessages[locale];
  return (
    <AppButton
      type="button"
      data-position-preview-button
      isDisabled={pending || disabled}
      onPress={onPreview}
      className="min-h-8! rounded-lg! pointer-coarse:min-h-10! max-[599px]:min-h-10!"
    >
      {pending ? text.loading : text.preview}
    </AppButton>
  );
}

export function LibraryPositionConfirmButton({
  locale,
  label,
  pending,
  disabled,
  onConfirm,
}: {
  locale: "en" | "ru";
  label: "publish" | "retainedRepublish" | "prepareLyrics" | "prepareCover";
  pending?: boolean;
  disabled?: boolean;
  onConfirm: () => void;
}) {
  const text = firstPublicationPreviewMessages[locale];
  return (
    <AppButton
      type="button"
      data-position-confirm-button
      isDisabled={pending || disabled}
      onPress={onConfirm}
      className="min-h-8! rounded-lg! pointer-coarse:min-h-10! max-[599px]:min-h-10!"
    >
      {pending ? text.publicationStart : text[label]}
    </AppButton>
  );
}
