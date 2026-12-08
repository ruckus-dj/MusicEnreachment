const libraryLoadErrorCopy = {
  en: {
    error: "Could not load the library.",
    httpError: "Could not load the library (HTTP {status}).",
    membership: "Could not determine this page’s positions.",
    membershipTooLarge:
      "This page has too many positions to select together. Refine the search or select individual tracks.",
  },
  ru: {
    error: "Не удалось загрузить медиатеку.",
    httpError: "Не удалось загрузить медиатеку (HTTP {status}).",
    membership: "Не удалось определить позиции на странице.",
    membershipTooLarge:
      "На странице слишком много позиций для общего выбора. Уточните поиск или выберите отдельные треки.",
  },
} as const;

/** Localized message for a failed library catalog read. */
export function libraryCatalogLoadError(locale: "en" | "ru", status?: number) {
  const text = libraryLoadErrorCopy[locale];
  return status === undefined
    ? text.error
    : text.httpError.replace("{status}", String(status));
}

export function libraryCatalogMembershipError(
  locale: "en" | "ru",
  reason: "too-large" | "unavailable",
) {
  const text = libraryLoadErrorCopy[locale];
  return reason === "too-large" ? text.membershipTooLarge : text.membership;
}
