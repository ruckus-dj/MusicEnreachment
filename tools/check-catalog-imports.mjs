import { execFileSync } from "node:child_process";
import { goCacheDir } from "./run-go-tests.mjs";

const env = { ...process.env, GOCACHE: goCacheDir() };

// Production graph only. External integration tests also assemble repositories.
const graph = execFileSync("go", [
  "list", "-f", '{{.Module.Path}}/internal/|{{.ImportPath}}|{{join .Imports " "}}|{{join .Deps " "}}|{{.Dir}}|{{join .GoFiles " "}} {{join .CgoFiles " "}}', "./internal/...", "./cmd/...",
], { cwd: "backend", env, encoding: "utf8", maxBuffer: 8 * 1024 * 1024 });

const providers = ["providers/local", "providers/musicbrainz"];
const catalogs = ["catalog/local", "catalog/musicbrainz"];
const required = new Map([
  ["app", [...providers, "catalog/local", "service", "jobs"]],
  ["matching", ["domain"]],
  ["catalog", ["domain"]],
  ["integrations/musicbrainz", ["domain"]],
  ...catalogs.map(name => [name, ["catalog", "domain"]]),
  ...providers.map(name => [name, ["domain"]]),
]);

const files = [];
for (const line of graph.trim().split(/\r?\n/)) {
  const [root, path, imports, dependencies, dir, sources] = line.split("|");
  const pkg = path.slice(root.length - "internal/".length);
  for (const file of sources.split(" ").filter(Boolean)) {
    files.push({ pkg, path: dir + "/" + file });
  }
  const name = path.slice(root.length);
  const direct = new Set(imports.split(" "));
  for (const target of required.get(name) ?? []) {
    if (!direct.has(root + target)) throw new Error(`${name} must import ${target}`);
  }
  required.delete(name);
  if (/^jobs(\/|$)/.test(name) && [...direct].some(dep => dep.startsWith(root + "catalog/"))) {
    throw new Error(name + " must deliver through service");
  }

  for (const dep of dependencies.split(" ")) {
    const internal = dep.startsWith(root) ? dep.slice(root.length) : "";
    if (/^integrations\/musicbrainz(\/|$)/.test(name) &&
        (dep === "database/sql" || /^github\.com\/(uptrace\/bun|riverqueue|jackc\/pgx)(\/|$)/.test(dep)
          || /^(app|api|catalog|jobs|persistence|providers|service)(\/|$)/.test(internal))) {
      throw new Error(`${name} depends on ${dep}`);
    }
    if (/^(domain|matching|matchingfit)(\/|$)/.test(name)) {
      if (/^(database\/sql|net\/http)$|^github\.com\/(uptrace\/bun|riverqueue|jackc\/pgx)(\/|$)/.test(dep)
        || /^(app|api|catalog|jobs|persistence|providers|service)(\/|$)/.test(internal)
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
    if (/^(service|jobs)(\/|$)/.test(name) && /^catalog\/local(\/|$)/.test(internal)) {
      throw new Error(name + " must receive the Local catalog from app");
    }
    if ((name === "catalog" || /^catalog\/local(\/|$)/.test(name)) &&
        (internal === "persistence" || /^integrations\/musicbrainz(\/|$)/.test(internal))) {
      throw new Error(`${name} depends on ${dep}`);
    }
    if (/^catalog(\/|$)/.test(name)) {
      if (/^(app|api|jobs|service)(\/|$)/.test(internal) ||
          (/^(catalog|providers)\//.test(internal) && internal.split("/")[1] !== name.split("/")[1])) {
        throw new Error(`${name} depends on ${dep}`);
      }
    }
    if (/^(persistence|providers)(\/|$)/.test(name) && /^catalog(\/|$)/.test(internal)) {
      throw new Error(`${name} depends on ${dep}`);
    }
    if ((name.startsWith("providers/") || name === "persistence/catalogdb") &&
        /^(app|api|jobs|service|integrations)(\/|$)/.test(internal)) {
      throw new Error(`${name} depends on ${dep}`);
    }
  }
}
if (required.size) throw new Error(`Missing packages: ${[...required.keys()].join(", ")}`);

execFileSync("go", ["run", "../tools/check-catalog-entrypoints.go"], {
  cwd: "backend",
  env,
  input: JSON.stringify(files),
  stdio: ["pipe", "inherit", "inherit"],
});
