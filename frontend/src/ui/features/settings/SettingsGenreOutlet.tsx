import type { ComponentProps } from "react";
import { GenreCatalogView } from "./GenreCatalogView";
import {
  createSettingsPanelOutlet,
  type SettingsPanelSource,
} from "./SettingsPanelOutlet";

/** Pure genre catalog model owned by a host controller. */
export type SettingsGenreModel = ComponentProps<typeof GenreCatalogView>;

export type SettingsGenreSource = SettingsPanelSource<SettingsGenreModel>;

export const SettingsGenreOutlet =
  createSettingsPanelOutlet<SettingsGenreModel>(GenreCatalogView);
