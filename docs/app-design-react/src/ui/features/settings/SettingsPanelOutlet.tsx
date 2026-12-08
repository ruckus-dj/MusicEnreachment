import type { ComponentType, Key } from "react";

type SettingsPanelModelReader<Model extends object> = {
  /** Change to reset the panel or switch to a different reader implementation. */
  key?: Key;
  useModel: () => Model;
};

/** A direct view model or a reader mounted with the panel that consumes it. */
export type SettingsPanelSource<Model extends object> =
  | Model
  | SettingsPanelModelReader<Model>;

export function createSettingsPanelOutlet<Model extends object>(
  View: ComponentType<Model>,
) {
  function ReadModel({ useModel }: SettingsPanelModelReader<Model>) {
    const model = useModel();
    return <View {...model} />;
  }

  return function SettingsPanelOutlet({
    source,
  }: {
    source: SettingsPanelSource<Model>;
  }) {
    if ("useModel" in source) {
      return <ReadModel key={source.key} useModel={source.useModel} />;
    }
    return <View {...source} />;
  };
}
