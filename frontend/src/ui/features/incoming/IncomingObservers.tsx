/**
 * An operation or position-preview observer that lives with its outlet.
 * The key identifies a single observation; keep the same controller hook
 * for that key. The hook may receive updated inputs without remounting.
 */
export type IncomingObserver = {
  key: string;
  useObserver: () => void;
};

function IncomingObserverMount({
  useObserver,
}: Pick<IncomingObserver, "useObserver">) {
  useObserver();
  return null;
}

export function IncomingObservers({
  observers,
}: {
  observers?: readonly IncomingObserver[];
}) {
  return observers?.map(({ key, useObserver }) => (
    <IncomingObserverMount key={key} useObserver={useObserver} />
  ));
}
