# Alpha development and release policy

This policy mirrors ComicForge's develop/preview and owner-approved release model, with no Node build and no changes to the production image or database.

| Event | Code checks | Docker | Publish |
| --- | --- | --- | --- |
| Pull request to develop/main | Go vet, format, tests, race, coverage, status UI; CodeQL | Only on request with the `build-container` label | Never |
| Push to develop | Code checks | Both amd64 and arm64, scan and smoke-test | `watchweaver-alpha:preview` plus immutable `preview-sha-<full SHA>` |
| Push to main | Code checks | Both architectures, scan and smoke-test | Never |
| Manual Container workflow | CI can be dispatched separately | Both architectures | Never |
| Owner-published alpha GitHub prerelease from main | Exact commit tested | Both architectures, scan and smoke-test | Immutable version and `sha-<full SHA>` only |

All publishing targets `ghcr.io/thef4tdaddy/watchweaver-alpha`. No `latest` or `beta` tag is written; the legacy package is left alone. The release tag must exactly match alpha/VERSION (optional v prefix), be an alpha SemVer, be marked prerelease, and point to a commit reachable from main. Publishing is serialized. The immutable version and SHA tags reject replacement by a different digest; this may require investigating a non-reproducible rerun rather than overwriting it.

Container validation uses the same OCI verification, pinned Trivy scan (fixable HIGH/CRITICAL fails), and digest-preserving publishing helpers as ComicForge, adapted to the alpha Dockerfile. Both platform configs and layers are verified, both images run synthetic tests for authentication, ingestion, deduplication, server settings persistence and database durability, and their sizes and runtime stats are recorded. No private data, registry login or package write access is used in PR builds. The alpha-specific Docker ignore file allowlists only Go modules and non-test alpha Go files. The image contains no compiler or frontend toolchain.

## Branching

- Start focused feature/fix/chore branches from develop. Open PRs to develop, not main.
- Promote develop to main using a PR; emergency same-repo hotfix branches are allowed only with owner authorization. Publish prereleases explicitly, never on a main push.
- Both main and develop already have active GitHub rulesets for PRs, up-to-date passing checks, resolved conversations, linear history, no admin bypass, no force pushes and no deletion. Keep those protections in place. Squash merge routine changes; do not force-push protected branches.
- Preserve required check contexts `go`, `frontend`, `build`, and `Analyze (go)` to avoid deadlocking existing rules. `frontend` now actually checks the Go-rendered status and server settings UI; there is no Node app. `build` reports when Docker was not requested, rather than implying a container was tested. Add `build-container` for changes to the Dockerfile, container workflows, or runtime dependencies and before promoting an alpha release candidate. Remove the label to stop requesting repeated builds.
- CodeQL scans Go. Dependency Review is opt-in with repository Actions variable `WATCHWEAVER_DEPENDENCY_REVIEW_ENABLED=true` after confirming dependency graph and plan support. Do not make additional security checks required until confirmed successful and reliably available. Coverage and footprint benchmarks are informational, not hard thresholds.
- Dependabot tracks the Go module, GitHub Actions, and alpha Dockerfile; its configuration activates after promotion to the default branch.

Until the draft PR is approved and merged, these workflows only apply to its PR checks (and explicitly requested validations). They do not deploy anything to a server. Use a fresh volume for any future alpha deployment; never point it at the legacy database.
