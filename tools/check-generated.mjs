import { execFileSync } from "node:child_process";

try {
  const paths = [
    "frontend/openapi.json",
    "frontend/src/api/generated",
    "backend/internal/persistence/current_operations_kind_order_gen.go",
    "backend/internal/deliverydiagnostic/catalog_gen.go",
    "docs/app-design-react/src/ui/features/operations/deliveryDiagnosticCatalog.json",
  ];
  execFileSync("git", ["diff", "--exit-code", "--", ...paths], { stdio: "inherit" });
  const untracked = execFileSync("git", ["ls-files", "--others", "--exclude-standard", "--", ...paths], { encoding: "utf8" }).trim();
  if (untracked) throw new Error(`Untracked generated files:\n${untracked}`);
} catch (error) {
  console.error(error.message);
  console.error("Generated files are stale. Run task generate.");
  process.exit(1);
}
