import {
  SourceInventoryPanel,
  type SourceInventoryPanelProps,
} from "./SourceInventoryPanel";

export type SourceInventoryModel = Omit<SourceInventoryPanelProps, "locale">;

/** Keep the reader implementation fixed for a mount; new props rebind it. */
export type SourceInventoryReader<P extends object> = {
  useModel: (props: P) => SourceInventoryModel;
  props: P;
};

/** Inventory data, or a lazy reader that runs only on the root detail page. */
export type SourceInventorySource<P extends object> =
  | SourceInventoryModel
  | SourceInventoryReader<P>;

function ReadInventory<P extends object>({
  reader: { useModel, props },
  locale,
}: {
  reader: SourceInventoryReader<P>;
  locale: SourceInventoryPanelProps["locale"];
}) {
  const model = useModel(props);
  return <SourceInventoryPanel {...model} locale={locale} />;
}

export function SourceInventoryOutlet<P extends object>({
  source,
  locale,
}: {
  source: SourceInventorySource<P>;
  locale: SourceInventoryPanelProps["locale"];
}) {
  return "useModel" in source ? (
    <ReadInventory reader={source} locale={locale} />
  ) : (
    <SourceInventoryPanel {...source} locale={locale} />
  );
}
