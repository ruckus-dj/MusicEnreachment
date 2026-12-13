import { Link } from "react-aria-components";
import type { Locale } from "../../i18n/types";
import type {
  DiagnosticFact,
  FormattedDeliveryDiagnostic,
} from "./deliveryDiagnostic";
import { deliveryDiagnosticCopy } from "./deliveryDiagnosticCopy";

type DiagnosticDetails = Omit<FormattedDeliveryDiagnostic, "label">;

export interface OperationDiagnosticDisclosure extends DiagnosticDetails {
  child?: Omit<DiagnosticDetails, "settingsLabel"> & { label?: string };
}

function FactList({ facts }: { facts: DiagnosticFact[] }) {
  if (!facts.length) return null;
  return (
    <dl className="m-0 grid gap-x-3 gap-y-1.5 min-[360px]:grid-cols-[minmax(98px,.65fr)_minmax(0,1fr)] sm:grid-cols-[minmax(88px,.5fr)_minmax(0,1fr)]">
      {facts.map(({ label, value }) => (
        <div key={label} className="contents">
          <dt className="text-[var(--muted)]">{label}</dt>
          <dd className="m-0 min-w-0 wrap-anywhere">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

function Cleanup({
  cleanup,
  title,
}: {
  cleanup: FormattedDeliveryDiagnostic["cleanup"];
  title: string;
}) {
  if (!cleanup) return null;
  return (
    <div className="grid gap-1">
      <p className="m-0 font-medium">{title}</p>
      <p className="m-0">{cleanup.label}</p>
      <FactList facts={cleanup.facts} />
    </div>
  );
}

export function OperationDiagnosticDetails({
  className = "",
  diagnostic,
  locale,
  summary,
}: {
  className?: string;
  diagnostic: OperationDiagnosticDisclosure;
  locale: Locale;
  summary?: string;
}) {
  const { facts, guidance, settingsLabel, cleanup, child } = diagnostic;
  if (!facts.length && !guidance && !settingsLabel && !cleanup && !child)
    return null;
  const copy = deliveryDiagnosticCopy[locale];
  return (
    <details
      className={`min-w-0 border-t border-[var(--line)] pt-2 ${className}`}
    >
      <summary className="cursor-pointer rounded-sm text-sm font-medium focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--focus)]">
        {summary ?? copy.disclosure}
      </summary>
      <div className="mt-2 grid min-w-0 gap-3 text-xs">
        {settingsLabel && (
          <Link
            className="inline-flex min-h-9 w-fit items-center rounded-sm text-[var(--accent-strong)] underline underline-offset-2 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--focus)]"
            href="#/settings"
          >
            {settingsLabel}
          </Link>
        )}
        <FactList facts={facts} />
        {guidance && <p className="m-0 text-[var(--muted)]">{guidance}</p>}
        <Cleanup cleanup={cleanup} title={copy.cleanup} />
        {child && (
          <div className="grid gap-2">
            <p className="m-0 font-medium">{copy.child}</p>
            {child.label && <p className="m-0">{child.label}</p>}
            <FactList facts={child.facts} />
            {child.guidance && (
              <p className="m-0 text-[var(--muted)]">{child.guidance}</p>
            )}
            <Cleanup cleanup={child.cleanup} title={copy.cleanup} />
          </div>
        )}
      </div>
    </details>
  );
}
