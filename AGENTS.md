# MeloTrove

- Product requirements: [docs/design/decisions.md](docs/design/decisions.md). Change approved behavior only on the owner's request.
- `backend/` is the Go server; `frontend/` is the application; [`docs/app-design-react/`](docs/app-design-react/) is the standalone UI prototype.
- This is a development project. Remove obsolete paths instead of maintaining backward compatibility. Preserve third-party contracts and user data. Edit the single initial migration in place.
- Keep the minimum tests needed to cover current behavior. Delete obsolete and duplicate tests and fixtures while preserving unique coverage and all check and hook requirements.
- Build and setup instructions are in [README.md](README.md). `task verify` checks the application; `task design:check` checks the prototype.
- The prototype may lead the application while exploring new designs and UX. Transfer its full `src/ui/` tree to the application only when the owner requests it. In the same change, backport any frontend UI changes that did not come from the prototype, including additions, renames, and deletions, so the next transfer does not lose them. Merge those changes into the prototype without overwriting its newer work. Keep host-specific providers, fixtures, and entry points outside `src/ui/`.
- Use only the primary MeloTrove test stand (`melotrove-go-test-stand` at `http://127.0.0.1:8787`). Never create a copy or a second stand, including for cold runs, benchmarks, or debugging. Run authorized resets in place.
- Never delete `test_stand/data/downloads` or its contents. Keep `/downloads` mounted read-only. Preserve settings across resets, including settings stored in the database.
