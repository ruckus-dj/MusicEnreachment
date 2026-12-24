# MeloTrove

- Product requirements: [docs/design/decisions.md](docs/design/decisions.md). Change approved behavior only on the owner's request.
- `backend/` is the Go server; `frontend/` is the application; [`docs/app-design-react/`](docs/app-design-react/) is the standalone UI prototype.
- This is a development project. Remove obsolete paths instead of maintaining backward compatibility. Preserve third-party contracts and user data. Edit the single initial migration in place.
- Keep the minimum tests needed to cover current behavior. Delete obsolete and duplicate tests and fixtures while preserving unique coverage and all check and hook requirements.
- Do not use a database to test business rules that can be checked in memory. Use pure functions, small in-memory stores and controlled clocks. Reserve PostgreSQL for guarantees that require it, such as SQL semantics, migrations, constraints, concurrent transactions, durable recovery and River integration. Keep only the cases needed to prove those guarantees and explain any non-obvious database dependency in the test.
- Target at most 60 seconds of wall time per verification stage, including the entire Go test run. Preserve all required checks and unique coverage. Measure elapsed time including setup and cleanup, without adding overlapping durations.
- Build and setup instructions are in [README.md](README.md). `task verify` checks the application; `task design:check` checks the prototype.
- The prototype may lead the application while exploring new designs and UX. Transfer its full `src/ui/` tree to the application only when the owner requests it. In the same change, backport any frontend UI changes that did not come from the prototype, including additions, renames, and deletions, so the next transfer does not lose them. Merge those changes into the prototype without overwriting its newer work. Keep host-specific providers, fixtures, and entry points outside `src/ui/`.
- Use only the primary MeloTrove test stand (`melotrove-go-test-stand` at `http://127.0.0.1:8787`). Never create a copy or a second stand, including for cold runs, benchmarks, or debugging. Run authorized resets in place.
- Never delete `test_stand/data/downloads` or its contents. Keep `/downloads` mounted read-only. Preserve settings across resets, including settings stored in the database.

## Verification and coordination

- Every commit, including merges and documentation, must pass the standard hook running the full `task verify`. All tests, linters and deadcode are mandatory. Never bypass the hook, reduce coverage or substitute a previous run or a light check.
- Reserve a slot with the coordinator before running checks. Allow at most two light commands per machine and one per worktree at a time. Only targeted pure unit tests or targeted static checks known to finish within 30 seconds wall time including compilation, setup and cleanup qualify. Use synthetic inputs. No databases, servers, external network, installs, generation or benchmarks.
- For light Go checks use the [project build cache](README.md#go-build-cache), at most `GOMAXPROCS=2` and `-p=2`, and for tests `-parallel=2` with an explicit narrow `-run`. Limit JS to one worker. Use the project cache for all manual Go commands.
- Treat unknown costs and all other checks (including testpostgres and the full hook) as heavy. If a light run exceeds the limit, let it finish and classify subsequent runs as heavy. Never count an incomplete run. Schedule only one heavy command per machine at a time. Keep measurement windows exclusive across worktrees, with no concurrent checks or jobs.
- After push, the coordinator removes finished worktrees only after confirming the changes are on the remote, the worktree is clean, no processes use it and it contains no unique data, including ignored files or unpushed commits.
