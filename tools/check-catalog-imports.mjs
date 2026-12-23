import { execFileSync } from "node:child_process";

// Production graph only. External integration tests also assemble repositories.
const graph = execFileSync("go", [
  "list", "-f", '{{.Module.Path}}/internal/|{{.ImportPath}}|{{join .Imports " "}}|{{join .Deps " "}}', "./internal/...",
], { cwd: "backend", encoding: "utf8", maxBuffer: 8 * 1024 * 1024 });

const providers = ["providers/local", "providers/musicbrainz"];
const required = new Map([
  ["app", [...providers, "service", "jobs"]],
  ["matching", ["domain"]],
  ...providers.map(name => [name, ["domain"]]),
]);

for (const line of graph.trim().split(/\r?\n/)) {
  const [root, path, imports, dependencies] = line.split("|");
  const name = path.slice(root.length);
  const direct = new Set(imports.split(" "));
  for (const target of required.get(name) ?? []) {
    if (!direct.has(root + target)) throw new Error(`${name} must import ${target}`);
  }
  required.delete(name);

  for (const dep of dependencies.split(" ")) {
    const internal = dep.startsWith(root) ? dep.slice(root.length) : "";
    if (/^(domain|matching|matchingfit)(\/|$)/.test(name)) {
      if (/^(database\/sql|net\/http)$|^github\.com\/(uptrace\/bun|riverqueue|jackc\/pgx)(\/|$)/.test(dep)
        || /^(app|api|jobs|persistence|providers|service)(\/|$)/.test(internal)
        || (name === "domain" && internal)) {
        throw new Error(`${name} depends on ${dep}`);
      }
    }
    if (/^(persistence|jobs|service)(\/|$)/.test(name) && internal.startsWith("providers/")) {
      throw new Error(`${name} depends on ${dep}`);
    }
    if (name.startsWith("providers/") && internal.startsWith("providers/") &&
        name.split("/")[1] !== internal.split("/")[1]) {
      throw new Error(`${name} depends on ${dep}`);
    }
    if ((name.startsWith("providers/") || name === "persistence/catalogdb") &&
        /^(app|api|jobs|service|integrations)(\/|$)/.test(internal)) {
      throw new Error(`${name} depends on ${dep}`);
    }
  }
}
if (required.size) throw new Error(`Missing packages: ${[...required.keys()].join(", ")}`);
