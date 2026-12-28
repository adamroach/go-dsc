# Releasing

A release is an annotated tag `vMAJOR.MINOR.PATCH` on `main`, plus a GitHub release with notes. Go's module proxy serves the
source from the tag; there are no binaries to upload. Release only when the author asks, and with the version they give.

**A pushed tag is permanent.** The proxy and checksum database keep it, so never move, reuse or delete one. Fix a bad release
with a new one (see below).

## Choosing the version (semver)

What the version covers: the public Go packages, `api/dsc/v1`, the HTTP and MCP APIs, MQTT topics, dscd's config file and
hook payloads, and the commands' flags. Not `internal/`, log text or `tools/`.

- `v0.y.z`: anything may change. Still, bump MINOR for a breaking change or new feature, and PATCH for fixes only.
- From `v1.0.0`: MAJOR for breaking changes, MINOR for compatible additions, PATCH for fixes. Finish the "before a v1 tag"
  items in review-findings.md first.
- `v2` and later need the major version in the module path (`github.com/adamroach/go-dsc/v2`) and in every import.
- Pre-releases: `v0.2.0-rc.1`. `go get` picks them only when asked by name or when nothing else exists.
- Raising the `go` line in `go.mod` is not breaking, but mention it in the notes.

## Steps

1. Update status.md and README.md if the release changes what they say. Commit, and push `main`.
2. `make release-check VERSION=v0.2.0`. It checks that the version is valid and unused, and that the tree is clean, on `main`
   and pushed. Then it runs `make check`, builds, and runs `gorelease`, which compares the Go API with the last release and
   fails if the version doesn't fit the changes. gorelease sees only Go APIs: check the rest of the list above by hand with
   `git log --oneline <last tag>..` and `git diff <last tag>.. -- api configs`.
3. Write the notes, for people who use the project: what is new, breaking changes with what to do about them, fixes, known
   problems. Keep them in a file outside the repo.
4. Tag, and push only the tag:
   `git tag -a v0.2.0 -m "go-dsc v0.2.0" && git push origin v0.2.0`
5. `gh release create v0.2.0 --verify-tag --title v0.2.0 --notes-file <file>` (add `--prerelease` for one).
6. Verify from outside the repo, in an empty directory:
   - `GOPROXY=https://proxy.golang.org go list -m github.com/adamroach/go-dsc@v0.2.0`. This also makes the proxy and
     pkg.go.dev pick it up. It can answer 404 for about 30 minutes after the tag is pushed, as it did for v0.1.0: it caches
     misses. Check that the tag itself is good with `GOPROXY=direct GONOSUMDB=github.com/adamroach/go-dsc`, then wait. Don't
     touch the tag.
   - `GOBIN=$PWD go install github.com/adamroach/go-dsc/cmd/...@v0.2.0`, and `./dscd version` prints the version.
   - A new module that imports the libraries builds.

## A bad release

Fix it and release the next PATCH, with a `retract v0.2.0 // reason` line in `go.mod` in that release. Then `go get` avoids the
bad version. Add a line saying so to its GitHub release notes.
