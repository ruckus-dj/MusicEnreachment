import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const catalogPath = "src/ui/features/operations/deliveryDiagnosticCatalog.json";
export const canonicalCatalog = new URL(`../frontend/${catalogPath}`, import.meta.url);
export const prototypeCatalog = new URL(`../docs/app-design-react/${catalogPath}`, import.meta.url);

// Field order is stable for the persisted Facts representation. Most Go names
// follow from the parameter name; these also preserve the existing initialisms.
const fields = {
  action: { name: "Action", kind: "enum" },
  stage: { name: "Stage", kind: "enum" },
  role: { name: "Role", kind: "enum" },
  httpStatus: { name: "HTTPStatus", kind: "integer" },
  databaseAction: { name: "DatabaseAction", kind: "enum", prefix: "" },
  sqlState: { name: "SQLState", kind: "code" },
  osCode: { name: "OSCode", kind: "integer" },
  impact: { name: "Impact", kind: "enum" },
  retryCondition: { name: "RetryCondition", kind: "enum", prefix: "Retry" },
  nextStep: { name: "NextStep", kind: "enum", prefix: "Next" },
  durationMs: { name: "DurationMS", kind: "integer", optional: true },
  durationBasis: { name: "DurationBasis", kind: "enum" },
  cleanup: { name: "Cleanup", kind: "cause" },
};

const code = /^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$/;
const quote = JSON.stringify;
const goName = (value) => value.split("_").map((part) =>
  part === "http" ? "HTTP" : part[0].toUpperCase() + part.slice(1)).join("");

export function renderCatalog({ reasons, parameters }) {
  const reasonCodes = Object.keys(reasons);
  const fallback = "reason_unknown";
  const reasonConstants = {
    ReasonUnknown: fallback,
    ReasonPermissionDenied: "permission_denied",
    ReasonFileVersionUnavailable: "file_version_unavailable",
    ReasonAtomicInstallUnavailable: "atomic_install_unavailable",
    ReasonSourcePathUnavailable: "source_path_unavailable",
  };
  if (!Object.values(reasonConstants).every((key) => Object.hasOwn(reasons, key)) || !reasonCodes.every((key) =>
    code.test(key) && ["en", "ru"].every((locale) =>
      typeof reasons[key]?.[locale] === "string" && reasons[key][locale].trim() !== ""))) {
    throw new Error("Delivery reasons must have safe codes and nonempty EN/RU labels, including reason_unknown");
  }
  if (Object.keys(parameters).length !== Object.keys(fields).length) {
    throw new Error("Delivery diagnostic parameters must match Facts fields");
  }

  const types = [];
  const facts = ['Reason string `json:"delivery_reason"`'];
  const decode = ['Reason: diagnosticField[string](fields, "delivery_reason"),'];
  const validate = [
    "facts.Cleanup = nil",
    'if facts.Reason != "" && !KnownReason(facts.Reason) { facts.Reason = ReasonUnknown }',
  ];
  const wireKeys = new Set(["delivery_reason"]);
  for (const [key, { name, kind, prefix = name, optional = false }] of Object.entries(fields)) {
    const parameter = parameters[key];
    if (parameter?.kind !== kind || typeof parameter.wireKey !== "string" ||
      !parameter.wireKey.startsWith("delivery_") || !code.test(parameter.wireKey) || wireKeys.has(parameter.wireKey)) {
      throw new Error(`Invalid kind or wire key for ${key}`);
    }
    const { wireKey } = parameter;
    wireKeys.add(wireKey);
    let type = name;
    if (kind === "enum") {
      const { values } = parameter;
      if (!Array.isArray(values) || values.length === 0 || new Set(values).size !== values.length ||
        !values.every((value) => typeof value === "string" && code.test(value))) {
        throw new Error(`Invalid enum values for ${key}`);
      }
      const constants = values.map((value) => prefix + goName(value));
      const groups = constants.flatMap((_, index) =>
        index % 4 === 0 ? [constants.slice(index, index + 4).join(", ")] : []);
      const doc = {
        DatabaseAction: "// DatabaseAction identifies a query site without disclosing SQL or inputs.\n",
        DurationBasis: "// DurationBasis names the span of a directly measured elapsed time.\n",
      }[name] ?? "";
      types.push(`${doc}type ${name} string
const (
${values.map((value, i) => `${constants[i]} ${name} = ${quote(value)}`).join("\n")}
)

func (value ${name}) safe() ${name} {
  switch value {
  case ${groups.join(",\n")}:
    return value
  default:
    return ""
  }
}`);
      if (key !== "durationBasis") validate.push(`facts.${name} = facts.${name}.safe()`);
    } else if (kind === "integer") {
      const { minimum, maximum } = parameter;
      if (!Number.isSafeInteger(minimum) || !Number.isSafeInteger(maximum) ||
        minimum < (optional ? 0 : 1) || maximum < minimum || maximum > 2147483647) {
        throw new Error(`Invalid integer bounds for ${key}`);
      }
      type = optional ? "*int" : "int";
      types.push(`const (${name}Min = ${minimum}; ${name}Max = ${maximum})`);
      if (!optional) validate.push(`facts.${name} = safeCode(facts.${name}, ${name}Min, ${name}Max)`);
    } else if (kind === "code") {
      // Only a fixed-length ASCII SQLSTATE is supported, never arbitrary text.
      if (parameter.pattern !== "^[0-9A-Z]{5}$") {
        throw new Error(`Invalid code pattern for ${key}`);
      }
      type = "string";
      types.push(`const ${name}Pattern = ${quote(parameter.pattern)}`);
      validate.push(`facts.${name} = SafeSQLState(facts.${name})`);
    } else {
      if (parameter.maxDepth !== 1) throw new Error(`Expected one secondary cause for ${key}`);
      type = "*Facts";
      types.push(`const cleanupWireKey = ${quote(wireKey)}`);
    }
    facts.push(`${name} ${type} \`json:"${wireKey},omitempty"\``);
    if (kind !== "cause") decode.push(`${name}: diagnosticField[${type}](fields, ${quote(wireKey)}),`);
  }

  return `// Code generated by tools/generate-delivery-diagnostic-catalog.mjs; DO NOT EDIT.
package deliverydiagnostic

import "slices"

const (
${Object.entries(reasonConstants).map(([name, value]) => `${name} = ${quote(value)}`).join("\n")}
)

var knownReasons = [...]string{
${reasonCodes.map((key) => `${quote(key)},`).join("\n")}
}

// KnownReasons returns a caller-owned list of safe reason codes.
func KnownReasons() []string { return slices.Clone(knownReasons[:]) }

// KnownReason reports whether reason is safe to persist or log.
func KnownReason(reason string) bool { return slices.Contains(knownReasons[:], reason) }

${types.join("\n\n")}

// Facts is a bounded diagnostic for one failure or wait. Role identifies the
// kind of object, never its path, URL, command, or contents.
type Facts struct {
${facts.join("\n")}
}

func (facts Facts) safeCause() Facts {
${validate.join("\n")}
facts.DurationMS, facts.DurationBasis = safeDuration(facts.DurationMS, facts.DurationBasis)
return facts
}

func decodeDiagnosticCause(fields diagnosticFields) Facts {
return Facts{
${decode.join("\n")}
}
}
`;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const catalog = readFileSync(canonicalCatalog);
  const source = renderCatalog(JSON.parse(catalog));
  const output = new URL("../backend/internal/deliverydiagnostic/catalog_gen.go", import.meta.url);
  writeFileSync(output, execFileSync("gofmt", { input: source }));
  writeFileSync(prototypeCatalog, catalog);
}
