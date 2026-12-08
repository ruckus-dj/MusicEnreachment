import { createThemePreferenceStore } from "../../ui/components/themePreference";
import { createI18n } from "../../ui/i18n/I18nProvider";
import type { LanguagePreference, Locale } from "../../ui/i18n/types";
import { catalog } from "../i18n/catalog";

const languageStorageKey = "music-design-v2-language";
const defaultLocale: Locale = "ru";
const defaultPreference: LanguagePreference = "ru";
const themeStorageKey = "music-design-v2-theme";

export const { I18nProvider, useI18n } = createI18n({
  catalog,
  defaultLocale,
  defaultPreference,
  languageStorageKey,
});

export const themePreferenceStore = createThemePreferenceStore(themeStorageKey);
