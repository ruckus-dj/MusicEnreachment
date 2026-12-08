import type { ComponentProps } from "react";
import { GitHubTokenFormView } from "../tools/GitHubTokenFormView";
import {
  createSettingsPanelOutlet,
  type SettingsPanelSource,
} from "./SettingsPanelOutlet";

/** Pure token form model owned by a host controller. */
export type SettingsTokenModel = ComponentProps<typeof GitHubTokenFormView>;

export type SettingsTokenSource = SettingsPanelSource<SettingsTokenModel>;

export const SettingsTokenOutlet =
  createSettingsPanelOutlet<SettingsTokenModel>(GitHubTokenFormView);
