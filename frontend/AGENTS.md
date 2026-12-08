# Frontend

- `src/ui/` contains the UI; `src/providers/` connects it to application data and actions.
- Regenerate `src/api/generated/` with `task generate` after API changes. Use Biome for lint and formatting.
- `task verify` fails if `task check:unused` reports a finding. Run `task check:unused` from the repository root for the production scan alone. Test-only helpers belong in test files or `src/test/`, not production modules.
- Operation SSE is a wake-up signal: read the current snapshot through the API.
