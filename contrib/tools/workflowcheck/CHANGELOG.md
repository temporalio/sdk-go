# Changelog

## [Unreleased]

### Added

- `workflowcheck -V=full` now includes the `workflowcheck` module version, such as `v0.7.0`, instead of the fixed `comments-go-here` placeholder. The output keeps the `devel ... buildID=` format, so `go vet -vettool` still caches results by the executable's content hash.

## [0.7.0] - 2026-12-08

### Added

- Add the `workflowcheck/analyzer` package, which exports the `workflowcheck` analyzer as `analyzer.Analyzer` so tools that load analyzers by exported name can use it without a wrapper.

### Changed

- Update README to recommend running `workflowcheck` as a module tool so it uses the Go toolchain selected by the module being analyzed.

### Fixed

- Skip exporting package facts for fileless packages (such as `unsafe`) in `workflowcheck` to prevent an index-out-of-range panic when `-debug=f` or `golangci-lint` is used.

## [0.6.0] - 2026-10-08

### Fixed

- Fixed `workflowcheck` sometimes missing non-deterministic code reached through
  a same-package call cycle, such as inside `encoding/json`. A workflow calling
  such code could pass on one run and fail on the next; it is now reported on
  every run. Projects with intermittent `workflowcheck` failures may see them
  become consistent.
- Reasons are now reported in a stable source order instead of varying between
  runs.

