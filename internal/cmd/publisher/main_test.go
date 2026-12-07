//go:build !windows

package main

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.temporal.io/sdk/internal/cmd/publisher/pure"
)

// -- GATE ----------------------------------------

func TestGateRequiresFragmentsPerChangedModule(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["/repo/CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.48.0] - 2026-08-04
	`)
	input["/repo/contrib/envconfig/CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.0.3] - 2026-08-04
	`)
	input["/repo/contrib/envconfig/envconfig.go"] = stripIndentation(`
		package envconfig

		const NewOption = true
	`)
	input["/repo/contrib/envconfig/changelog/added/helpful-hippo.md"] = stripIndentation(`
		Add a new configuration option.
	`)
	input["/repo/contrib/fragments/feature.go"] = stripIndentation(`
		package fragments

		const NewFeature = true
	`)
	input["/repo/contrib/fragments/changelog/README.md"] = stripIndentation(`
		Add pending release notes to category directories.
	`)
	output := maps.Clone(input)
	a, eff := newMockApp(app{}, input, func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse --verify --end-of-options base^{commit}":
			return "base-sha\n", nil
		case "git ls-tree -r --name-only -z HEAD -- contrib/":
			return strings.Join([]string{
				"contrib/envconfig/go.mod",
				"contrib/envconfig/CHANGELOG.md",
				"contrib/fragments/go.mod",
				"contrib/fragments/changelog/README.md",
			}, "\x00") + "\x00", nil
		case "git diff --name-only --no-renames base-sha HEAD -- ./ :(exclude,glob)**/go.mod :(exclude,glob)**/go.sum :(exclude,glob)**/README.md :(exclude,literal)contrib/envconfig/ :(exclude,literal)contrib/fragments/":
			// Only report the SDK's test-only changes.
			return "internal/sdk_test.go\ninternal/testdata/history.json\ntest/nexusclient/client.go\n", nil
		case "git diff --name-only --no-renames base-sha HEAD -- contrib/envconfig/ :(exclude,glob)contrib/envconfig/**/go.mod :(exclude,glob)contrib/envconfig/**/go.sum :(exclude,glob)contrib/envconfig/**/README.md :(exclude,glob)contrib/envconfig/**/*_test.go :(exclude,glob)contrib/envconfig/**/test/** :(exclude,glob)contrib/envconfig/**/testdata/**":
			return "contrib/envconfig/envconfig.go\ncontrib/envconfig/changelog/added/helpful-hippo.md\n", nil
		case "git diff --name-only --no-renames base-sha HEAD -- contrib/fragments/ :(exclude,glob)contrib/fragments/**/go.mod :(exclude,glob)contrib/fragments/**/go.sum :(exclude,glob)contrib/fragments/**/README.md :(exclude,glob)contrib/fragments/**/*_test.go :(exclude,glob)contrib/fragments/**/test/** :(exclude,glob)contrib/fragments/**/testdata/**":
			return "contrib/fragments/feature.go\n", nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /repo --fragments contrib/fragments/changelog --base base-sha --require-new":
			return "", errors.New("add a new changelog fragment")
		}
		return "", nil
	})
	c := gateApp{app: *a, baseCommit: "base"}
	err := c.run()
	testEqual(t, fmt.Sprint(err), "check changelog for contrib/fragments: changelog-tool check: add a new changelog fragment")
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git rev-parse --verify --end-of-options base^{commit}
		base-sha

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git ls-tree -r --name-only -z HEAD -- contrib/
		contrib/envconfig/go.mod`+"\x00"+`contrib/envconfig/CHANGELOG.md`+"\x00"+`contrib/fragments/go.mod`+"\x00"+`contrib/fragments/changelog/README.md`+"\x00"+`

		# Running in /repo:
		$ git diff --name-only --no-renames base-sha HEAD -- ./ :(exclude,glob)**/go.mod :(exclude,glob)**/go.sum :(exclude,glob)**/README.md :(exclude,glob)**/*_test.go :(exclude,glob)**/test/** :(exclude,glob)**/testdata/** :(exclude,literal)contrib/envconfig/ :(exclude,literal)contrib/fragments/

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /repo --fragments changelog --base base-sha --changelog CHANGELOG.md

		# Running in /repo:
		$ git diff --name-only --no-renames base-sha HEAD -- contrib/envconfig/ :(exclude,glob)contrib/envconfig/**/go.mod :(exclude,glob)contrib/envconfig/**/go.sum :(exclude,glob)contrib/envconfig/**/README.md :(exclude,glob)contrib/envconfig/**/*_test.go :(exclude,glob)contrib/envconfig/**/test/** :(exclude,glob)contrib/envconfig/**/testdata/**
		contrib/envconfig/envconfig.go
		contrib/envconfig/changelog/added/helpful-hippo.md

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /repo --fragments contrib/envconfig/changelog --base base-sha --require-new --changelog contrib/envconfig/CHANGELOG.md

		# Running in /repo:
		$ git diff --name-only --no-renames base-sha HEAD -- contrib/fragments/ :(exclude,glob)contrib/fragments/**/go.mod :(exclude,glob)contrib/fragments/**/go.sum :(exclude,glob)contrib/fragments/**/README.md :(exclude,glob)contrib/fragments/**/*_test.go :(exclude,glob)contrib/fragments/**/test/** :(exclude,glob)contrib/fragments/**/testdata/**
		contrib/fragments/feature.go

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /repo --fragments contrib/fragments/changelog --base base-sha --require-new
		add a new changelog fragment
	`)
	testEqual(t, eff.output.String(), "")
	testEqualMaps(t, eff.files, output)
}

func TestGateSkipChangelog(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["/repo/CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.48.0] - 2026-08-04
	`)
	input["/repo/contrib/envconfig/CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.0.3] - 2026-08-04
	`)
	output := maps.Clone(input)
	a, eff := newMockApp(app{}, input, func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse --verify --end-of-options base^{commit}":
			return "base-sha\n", nil
		case "git ls-tree -r --name-only -z HEAD -- contrib/":
			return "contrib/envconfig/go.mod\x00contrib/envconfig/CHANGELOG.md\x00", nil
		}
		return "", nil
	})
	c := gateApp{app: *a, baseCommit: "base", skipChangelog: true}
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git rev-parse --verify --end-of-options base^{commit}
		base-sha

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git ls-tree -r --name-only -z HEAD -- contrib/
		contrib/envconfig/go.mod`+"\x00"+`contrib/envconfig/CHANGELOG.md`+"\x00"+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /repo --fragments changelog --base base-sha --changelog CHANGELOG.md

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /repo --fragments contrib/envconfig/changelog --base base-sha --changelog contrib/envconfig/CHANGELOG.md
	`)
	testEqual(t, eff.output.String(), "")
	testEqualMaps(t, eff.files, output)
}

// -- FIND ---------------------------------------

func TestFindNoChanges(t *testing.T) {
	a, eff := newMockApp(app{}, nil, func(cmd string) (string, error) {
		if cmd == "git rev-parse --verify --end-of-options origin/main^{commit}" {
			return strings.Repeat("a", 40), nil
		}
		return "", nil
	})
	c := stewardApp{app: *a}
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	testEqual(t, eff.output.String(), "")
}

func TestFindReleasableModules(t *testing.T) {
	input := make(map[string]string)
	input["go.mod"] = stripIndentation(`
		module go.temporal.io/sdk
	`)
	input["contrib/envconfig/go.mod"] = stripIndentation(`
		module go.temporal.io/sdk/contrib/envconfig
	`)
	input["contrib/fragments/go.mod"] = stripIndentation(`
		module go.temporal.io/sdk/contrib/fragments
	`)
	paths := []string{
		"CHANGELOG.md",
		"contrib/envconfig/go.mod",
		"contrib/envconfig/CHANGELOG.md",
		"contrib/envconfig/test/go.mod",
		"contrib/fragments/go.mod",
		"contrib/fragments/changelog/added/new-module.md",
		"contrib/test-only/go.mod",
	}
	a, eff := newMockApp(app{}, input, func(cmd string) (string, error) {
		switch {
		case cmd == "git ls-tree -r --name-only -z HEAD -- contrib/":
			return strings.Join(paths, "\x00") + "\x00", nil
		case strings.HasPrefix(cmd, "git rev-parse"):
			return strings.Repeat("a", 40), nil
		case strings.HasPrefix(cmd, "git log"):
			if strings.Contains(cmd, ":(exclude,glob)") {
				t.Fatalf("unexpected glob exclusion in release discovery: %s", cmd)
			}
			return strings.Repeat("b", 40), nil
		default:
			return "", nil
		}
	})
	eff.input = "mmm"
	c := stewardApp{app: *a}
	batches, err := c.findReleases()
	if err != nil {
		t.Fatal(err)
	}
	var releases []pure.VersionedModule
	for _, batch := range batches {
		releases = append(releases, batch...)
	}
	testEqual(t, pure.FormatVersionedModules(releases), "sdk=0.1.0 contrib/envconfig=0.1.0 contrib/fragments=0.1.0")
	output := eff.output.String()
	if strings.Contains(output, "contrib/envconfig/test") || strings.Contains(output, "contrib/test-only") {
		t.Fatalf("offered a module without a changelog:\n%s", output)
	}
	if eff.input != "" {
		t.Fatalf("not all eligible modules were offered: unused input %q", eff.input)
	}
	if strings.Contains(eff.audit.String(), ":(exclude,literal)contrib/envconfig/test/") {
		t.Fatalf("nested test module was excluded from parent changes:\n%s", eff.audit.String())
	}
}

func TestStewardRetryPrompt(t *testing.T) {
	attempts := 0
	a, eff := newMockApp(app{}, nil, func(cmd string) (string, error) {
		testEqual(t, cmd, "go run ./internal/cmd/publisher vet origin/release sdk=1.48.0")
		attempts++
		if attempts == 1 {
			return "Checking release readiness\n", errors.Join(
				errors.New("validation failed"),
				errors.New("dependency is not published"),
			)
		}
		return "Validation passed\n", nil
	})
	eff.input = "\n\n"
	c := stewardApp{app: *a}
	if err := c.waitForEnter("go", "run", "./internal/cmd/publisher", "vet", "origin/release", "sdk=1.48.0"); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("expected two command attempts, got %d", attempts)
	}
	testEqual(t, eff.output.String(), `
		Next command:
		      go run ./internal/cmd/publisher vet origin/release sdk=1.48.0

		Press Enter to run.

		╔═══ Subcommand output ═════════════════════
		$ go run ./internal/cmd/publisher vet origin/release sdk=1.48.0
		Checking release readiness

		║═══ Subcommand failed ═════════════════════
		║ validation failed
		║ dependency is not published
		╚═══════════════════════════════════════════

		Retry command:
		      go run ./internal/cmd/publisher vet origin/release sdk=1.48.0

		Press Enter to run.

		╔═══ Subcommand output ═════════════════════
		$ go run ./internal/cmd/publisher vet origin/release sdk=1.48.0
		Validation passed

		╚═══ Subcommand succeeded ══════════════════
	`)
	if eff.input != "" {
		t.Fatalf("retry did not consume its own Enter: unused input %q", eff.input)
	}
}

func TestStewardReleasesBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const branch = "chore/release-2026-08-04-abc234de"
		sdkCommit := strings.Repeat("a", 40)
		contribCommit := strings.Repeat("b", 40)
		sdkMergedOutput := fmt.Sprintf(`{"state":"MERGED","mergeCommit":{"oid":%q}}`, sdkCommit)
		calls := []struct {
			command string
			output  string
			err     error
		}{
			{"go run ./internal/cmd/publisher stage -branch " + branch + " sdk=1.48.0", "", nil},
			{"go run ./internal/cmd/publisher vet origin/" + branch + " sdk=1.48.0", "", nil},
			{"gh pr merge " + branch + " --squash", "", nil},
			{"gh pr view " + branch + " --json state,mergeCommit", "", errors.New("network unavailable")},
			{"gh pr view " + branch + " --json state,mergeCommit", `{"state":"OPEN","mergeCommit":null}`, nil},
			{"gh pr view " + branch + " --json state,mergeCommit", "invalid JSON", nil},
			{"gh pr view " + branch + " --json state,mergeCommit", `{"state":"MERGED","mergeCommit":null}`, nil},
			{"gh pr view " + branch + " --json state,mergeCommit", sdkMergedOutput + "\n", nil},
			{"go run ./internal/cmd/publisher tag " + sdkCommit + " sdk=1.48.0", "", nil},
			{"gh release edit v1.48.0 --draft=false --latest=true", "", nil},
			{"check go.temporal.io/sdk@v1.48.0", "", nil},
			{"check go.temporal.io/sdk@v1.48.0", "published", nil},
			{"go run ./internal/cmd/publisher stage -branch " + branch + " contrib/envconfig=1.0.4 contrib/tally=1.0.1", "", nil},
			{"go run ./internal/cmd/publisher vet origin/" + branch + " contrib/envconfig=1.0.4 contrib/tally=1.0.1", "", nil},
			{"gh pr merge " + branch + " --squash", "", nil},
			{"gh pr view " + branch + " --json state,mergeCommit", fmt.Sprintf(`{"state":"MERGED","mergeCommit":{"oid":%q}}`, contribCommit), nil},
			{"go run ./internal/cmd/publisher tag " + contribCommit + " contrib/envconfig=1.0.4 contrib/tally=1.0.1", "", nil},
			{"gh release edit contrib/envconfig/v1.0.4 --draft=false --latest=false", "", nil},
			{"gh release edit contrib/tally/v1.0.1 --draft=false --latest=false", "", nil},
			{"check go.temporal.io/sdk/contrib/envconfig@v1.0.4", "published", nil},
			{"check go.temporal.io/sdk/contrib/tally@v1.0.1", "published", nil},
		}
		nextCall := func(command string) (string, error) {
			if len(calls) == 0 {
				t.Fatalf("unexpected command: %s", command)
			}
			call := calls[0]
			calls = calls[1:]
			testEqual(t, command, call.command)
			return call.output, call.err
		}
		input := map[string]string{
			"go.mod": "module go.temporal.io/sdk\n",
			"contrib/envconfig/go.mod": stripIndentation(`
			module go.temporal.io/sdk/contrib/envconfig
			require go.temporal.io/sdk v1.47.0
		`),
			"contrib/tally/go.mod": stripIndentation(`
			module go.temporal.io/sdk/contrib/tally
			require go.temporal.io/sdk v1.47.0
		`),
		}
		a, eff := newMockApp(app{}, input, func(cmd string) (string, error) {
			switch {
			case cmd == "git ls-tree -r --name-only -z HEAD -- contrib/":
				return "contrib/envconfig/go.mod\x00contrib/envconfig/CHANGELOG.md\x00contrib/tally/go.mod\x00contrib/tally/CHANGELOG.md\x00", nil
			case cmd == "git tag --list v*":
				return "v1.47.0", nil
			case cmd == "git tag --list contrib/envconfig/v*":
				return "contrib/envconfig/v1.0.3", nil
			case cmd == "git tag --list contrib/tally/v*":
				return "contrib/tally/v1.0.0", nil
			case strings.HasPrefix(cmd, "git log"):
				return strings.Repeat("c", 40), nil
			case strings.HasPrefix(cmd, "git "):
				return "", nil
			default:
				return nextCall(cmd)
			}
		})
		eff.moduleLookupHandler = func(modulePath, version string) (bool, error) {
			status, err := nextCall("check " + modulePath + "@" + version)
			return status == "published", err
		}
		eff.input = "mpp" + strings.Repeat("\n", 11)
		c := stewardApp{app: *a}
		if err := c.run(); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 0 {
			t.Fatalf("release walkthrough stopped before %s", calls[0].command)
		}
		if eff.input != "" {
			t.Fatalf("unused release confirmations: %q", eff.input)
		}
		var progress []string
		for line := range strings.SplitSeq(eff.output.String(), "\n") {
			if strings.HasPrefix(line, "[") ||
				line == "Fetching the merge commit..." ||
				line == "Done." ||
				line == "Waiting for released modules to be available..." {
				progress = append(progress, line)
			}
		}
		testEqual(t, strings.Join(progress, "\n"), `
		[1/10] Create a release PR
		[2/10] Check the PR for common mistakes
		[3/10] Mark the PR ready for review, then squash merge it once approved
		Fetching the merge commit...
		Done.
		[4/10] Create draft GitHub releases
		[5/10] Review the draft releases, then publish them
		Waiting for released modules to be available...
		[6/10] Create a release PR
		[7/10] Check the PR for common mistakes
		[8/10] Mark the PR ready for review, then squash merge it once approved
		Fetching the merge commit...
		Done.
		[9/10] Create draft GitHub releases
		[10/10] Review the draft releases, then publish them
		Waiting for released modules to be available...
	`)
	})
}

func TestStewardWaitForMergeBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delays := []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
		lastCall := time.Now()
		attempts := 0
		commit := strings.Repeat("a", 40)
		a, _ := newMockApp(app{}, nil, func(cmd string) (string, error) {
			testEqual(t, cmd, "gh pr view release --json state,mergeCommit")
			if attempts >= len(delays) {
				t.Fatal("queried PR status after confirming the merge")
			}
			if elapsed := time.Since(lastCall); elapsed != delays[attempts] {
				t.Fatalf("attempt %d: delay %s, want %s", attempts+1, elapsed, delays[attempts])
			}
			lastCall = time.Now()
			attempts++
			if attempts < len(delays) {
				return `{"state":"OPEN","mergeCommit":null}`, nil
			}
			return fmt.Sprintf(`{"state":"MERGED","mergeCommit":{"oid":" %s "}}`, commit), nil
		})
		c := stewardApp{app: *a}
		testEqual(t, c.waitForMerge("release"), commit)
		if attempts != len(delays) {
			t.Fatalf("queried PR status %d times, want %d", attempts, len(delays))
		}
	})
}

func TestStewardWaitForPublicationBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delays := []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
		lastCall := time.Now()
		attempts := 0
		a, eff := newMockApp(app{}, nil, func(cmd string) (string, error) {
			t.Fatalf("unexpected command: %s", cmd)
			return "", nil
		})
		eff.moduleLookupHandler = func(modulePath, version string) (bool, error) {
			switch modulePath {
			case "go.temporal.io/sdk":
				testEqual(t, version, "v1.48.0")
				return true, nil
			case "go.temporal.io/sdk/contrib/envconfig":
				testEqual(t, version, "v1.0.4")
			default:
				t.Fatalf("unexpected module: %s", modulePath)
			}
			if attempts >= len(delays) {
				t.Fatal("queried module availability after publication completed")
			}
			if elapsed := time.Since(lastCall); elapsed != delays[attempts] {
				t.Fatalf("attempt %d: delay %s, want %s", attempts+1, elapsed, delays[attempts])
			}
			lastCall = time.Now()
			attempts++
			if attempts == 1 {
				return false, errors.New("network unavailable")
			}
			return attempts == len(delays), nil
		}
		c := stewardApp{app: *a}
		c.waitForPublication([]pure.VersionedModule{
			{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
			{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 4}},
		})
		if attempts != len(delays) {
			t.Fatalf("queried module availability %d times, want %d", attempts, len(delays))
		}
		for _, want := range []string{
			"Still waiting on https://proxy.golang.org: go.temporal.io/sdk/contrib/envconfig@v1.0.4 (network unavailable). Retrying in 1s.",
			"Still waiting on https://proxy.golang.org: go.temporal.io/sdk/contrib/envconfig@v1.0.4. Retrying in 2s.",
		} {
			if !strings.Contains(eff.output.String(), want) {
				t.Errorf("publication output does not contain %q:\n%s", want, eff.output.String())
			}
		}
	})
}

// -- STAGE -------------------------------------------------

func TestStage(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	modules := []pure.VersionedModule{
		{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
		{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 3}},
	}
	input := make(map[string]string)
	input["go.mod"] = stripIndentation(`
		module go.temporal.io/sdk
		require go.temporal.io/api v1.63.4
	`)
	input["internal/version.go"] = stripIndentation(`
		const (
			SDKVersion = "1.47.0"
		)
	`)
	input["CHANGELOG.md"] = "# Changelog\n"
	input["changelog/fixed/dancing-duck.md"] = "An SDK fix.\n"
	input["contrib/envconfig/go.mod"] = stripIndentation(`
		module go.temporal.io/sdk/contrib/envconfig
		require go.temporal.io/sdk v1.47.0
	`)
	input["contrib/envconfig/changelog/added/singing-swan.md"] = "A contrib feature.\n"
	input["contrib/tally/changelog/fixed/patient-panda.md"] = "An unrelated fix.\n"

	output := maps.Clone(input)
	output["CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.48.0] - 2026-08-04

		### Fixed

		- An SDK fix.
	`) + "\n"
	output["contrib/envconfig/CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.0.3] - 2026-08-04

		### Added

		- A contrib feature.
	`) + "\n"
	output["internal/version.go"] = stripIndentation(`
		const (
			SDKVersion = "1.48.0"
		)
	`)
	delete(output, "changelog/fixed/dancing-duck.md")
	delete(output, "contrib/envconfig/changelog/added/singing-swan.md")

	prBody := stripIndentation(`
		Prepare release files for:

		- Go SDK v1.48.0
		- contrib/envconfig v1.0.3

		## Checklist

		- [ ] Validate the release before marking this PR ready: ` + "`go run ./internal/cmd/publisher vet origin/chore/release-2026-08-04-abc234de sdk=1.48.0 contrib/envconfig=1.0.3`." + `
		- [x] Update module changelogs.
	`)
	prCommand := formatCommand("gh", "pr", "create", "--draft", "--base", "main",
		"--head", "chore/release-2026-08-04-abc234de", "--label", "skip-changelog",
		"--label", "release", "--title", "Release Go SDK v1.48.0 and contrib/envconfig", "--body", prBody,
		"--label", "Release: sdk", "--label", "Release: contrib/envconfig")
	a, eff := newMockStage(stageApp{modules: modules}, input, nil)
	eff.commandHandler = func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse HEAD":
			return strings.TrimSpace(sdkRustRevision), nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo " + mockTempDir + " --version 1.48.0 --date 2026-08-04 --changelog CHANGELOG.md --fragments changelog":
			testEqual(t, eff.files["CHANGELOG.md"], input["CHANGELOG.md"])
			testEqual(t, eff.files["changelog/fixed/dancing-duck.md"], input["changelog/fixed/dancing-duck.md"])
			eff.files["CHANGELOG.md"] = output["CHANGELOG.md"]
			delete(eff.files, "changelog/fixed/dancing-duck.md")
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo " + mockTempDir + " --version 1.0.3 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog":
			testEqual(t, eff.files["contrib/envconfig/CHANGELOG.md"], "# Changelog\n")
			testEqual(t, eff.files["contrib/envconfig/changelog/added/singing-swan.md"], input["contrib/envconfig/changelog/added/singing-swan.md"])
			eff.files["contrib/envconfig/CHANGELOG.md"] = output["contrib/envconfig/CHANGELOG.md"]
			delete(eff.files, "contrib/envconfig/changelog/added/singing-swan.md")
		case "git diff --name-only --diff-filter=D -z -- changelog/":
			return "changelog/fixed/dancing-duck.md\x00", nil
		case "git diff --name-only --diff-filter=D -z -- contrib/envconfig/changelog/":
			return "contrib/envconfig/changelog/added/singing-swan.md\x00", nil
		case `git commit -m "Prepare release 2026-08-04\n\nsdk=1.48.0 contrib/envconfig=1.0.3"`:
			testEqualMaps(t, eff.files, output)
		case prCommand:
			return "https://github.com/temporalio/sdk-go/pull/123\n", nil
		}
		return "", nil
	}
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	testEqualMaps(t, eff.files, output)
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git worktree add -b chore/release-2026-08-04-abc234de /tmp/prepare-go-release-123456 origin/main

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo /tmp/prepare-go-release-123456 --version 1.48.0 --date 2026-08-04 --changelog CHANGELOG.md --fragments changelog

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo /tmp/prepare-go-release-123456 --version 1.0.3 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog

		# Running in /tmp/prepare-go-release-123456:
		$ git diff --name-only --diff-filter=D -z -- changelog/
		changelog/fixed/dancing-duck.md`+"\x00"+`

		# Running in /tmp/prepare-go-release-123456:
		$ git diff --name-only --diff-filter=D -z -- contrib/envconfig/changelog/
		contrib/envconfig/changelog/added/singing-swan.md`+"\x00"+`

		# Running in /tmp/prepare-go-release-123456:
		$ git add -A -- CHANGELOG.md internal/version.go changelog/fixed/dancing-duck.md contrib/envconfig/CHANGELOG.md contrib/envconfig/changelog/added/singing-swan.md

		# Running in /tmp/prepare-go-release-123456:
		$ git commit -m "Prepare release 2026-08-04\n\nsdk=1.48.0 contrib/envconfig=1.0.3"

		# Running in /tmp/prepare-go-release-123456:
		$ git push --set-upstream origin chore/release-2026-08-04-abc234de

		# Running in /tmp/prepare-go-release-123456:
		$ gh label create release --color 0e8a16 --description "Run release CI" --force

		# Running in /tmp/prepare-go-release-123456:
		$ gh label create "Release: sdk" --color 0e8a16 --description "Run release CI for sdk" --force

		# Running in /tmp/prepare-go-release-123456:
		$ gh label create "Release: contrib/envconfig" --color 0e8a16 --description "Run release CI for contrib/envconfig" --force

		# Running in /tmp/prepare-go-release-123456:
		$ `+prCommand+`
		https://github.com/temporalio/sdk-go/pull/123

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456
	`)
	testEqual(t, eff.output.String(), `
		Preparing release PR

		[1/3] Fetch origin, prepare changelog tool, and create worktree
		[2/3] Update release files
		[3/3] Commit and publish draft PR
		      Draft PR: https://github.com/temporalio/sdk-go/pull/123
	`)
}

func TestStageWorktreeCreationFailed(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	a, eff := newMockStage(stageApp{branch: "dplyukhin/custom-release", modules: []pure.VersionedModule{
		{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
	}}, nil, func(cmd string) (string, error) {
		if cmd == "git worktree add -b dplyukhin/custom-release "+mockTempDir+" origin/main" {
			return "", errors.New("command failed")
		}
		return "", nil
	})
	err := a.run()
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git worktree add -b dplyukhin/custom-release /tmp/prepare-go-release-123456 origin/main
		command failed
	`)
	testEqual(t, eff.output.String(), `
		Preparing release PR

		[1/3] Fetch origin, prepare changelog tool, and create worktree
	`)
	testEqual(t, fmt.Sprint(err), "create worktree: command failed")
	testEqualMaps(t, eff.files, map[string]string{})
}

func TestStageReleaseFilesCannotBeComputed(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["go.mod"] = "module go.temporal.io/sdk\n"
	input["CHANGELOG.md"] = "# Changelog\n"
	input["changelog/fixed/dancing-duck.md"] = "A fix.\n"
	a, eff := newMockStage(stageApp{modules: []pure.VersionedModule{
		{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
	}}, input, nil)
	err := a.run()
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git worktree add -b chore/release-2026-08-04-abc234de /tmp/prepare-go-release-123456 origin/main

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456

		# Running in /repo:
		$ git branch -D -- chore/release-2026-08-04-abc234de
	`)
	testEqual(t, eff.output.String(), `
		Preparing release PR

		[1/3] Fetch origin, prepare changelog tool, and create worktree
		[2/3] Update release files
	`)
	testEqual(t, fmt.Sprint(err), "read /tmp/prepare-go-release-123456/internal/version.go: file does not exist")
	testEqualMaps(t, eff.files, input)
}

func TestStageCommitFailed(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["go.mod"] = "module go.temporal.io/sdk\nrequire go.temporal.io/api v1.63.4\n"
	input["internal/version.go"] = "const (\n\tSDKVersion = \"1.47.0\"\n)"
	input["changelog/fixed/dancing-duck.md"] = "A fix.\n"
	input["CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.47.0] - 2026-07-28

		### Added

		- A previous feature.
	`) + "\n"
	output := maps.Clone(input)
	output["CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.48.0] - 2026-08-04

		### Fixed

		- A fix.

		## [1.47.0] - 2026-07-28

		### Added

		- A previous feature.
	`) + "\n"
	output["internal/version.go"] = "const (\n\tSDKVersion = \"1.48.0\"\n)"
	delete(output, "changelog/fixed/dancing-duck.md")
	a, eff := newMockStage(stageApp{modules: []pure.VersionedModule{
		{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
	}}, input, nil)
	eff.commandHandler = func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse HEAD":
			return strings.TrimSpace(sdkRustRevision), nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo " + mockTempDir + " --version 1.48.0 --date 2026-08-04 --changelog CHANGELOG.md --fragments changelog":
			eff.files["CHANGELOG.md"] = output["CHANGELOG.md"]
			delete(eff.files, "changelog/fixed/dancing-duck.md")
		case "git diff --name-only --diff-filter=D -z -- changelog/":
			return "changelog/fixed/dancing-duck.md\x00", nil
		case `git commit -m "Prepare release 2026-08-04\n\nsdk=1.48.0"`:
			testEqualMaps(t, eff.files, output)
			return "", errors.New("command failed")
		}
		return "", nil
	}
	err := a.run()
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git worktree add -b chore/release-2026-08-04-abc234de /tmp/prepare-go-release-123456 origin/main

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo /tmp/prepare-go-release-123456 --version 1.48.0 --date 2026-08-04 --changelog CHANGELOG.md --fragments changelog

		# Running in /tmp/prepare-go-release-123456:
		$ git diff --name-only --diff-filter=D -z -- changelog/
		changelog/fixed/dancing-duck.md`+"\x00"+`

		# Running in /tmp/prepare-go-release-123456:
		$ git add -A -- CHANGELOG.md internal/version.go changelog/fixed/dancing-duck.md

		# Running in /tmp/prepare-go-release-123456:
		$ git commit -m "Prepare release 2026-08-04\n\nsdk=1.48.0"
		command failed

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456

		# Running in /repo:
		$ git branch -D -- chore/release-2026-08-04-abc234de
	`)
	testEqual(t, eff.output.String(), `
		Preparing release PR

		[1/3] Fetch origin, prepare changelog tool, and create worktree
		[2/3] Update release files
		[3/3] Commit and publish draft PR
	`)
	testEqual(t, fmt.Sprint(err), "commit release files: command failed")
	testEqualMaps(t, eff.files, output)
}

func TestStageWorktreeCleanupFailed(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n"
	input["contrib/envconfig/changelog/fixed/empty-otter.md"] = ""
	a, eff := newMockStage(stageApp{modules: []pure.VersionedModule{
		{Module: contribEnvconfig(t), Version: pure.Version{0, 1, 0}},
	}}, input, func(cmd string) (string, error) {
		switch cmd {
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo " + mockTempDir + " --version 0.1.0 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog":
			return "", errors.New("empty fragment: /tmp/prepare-go-release-123456/contrib/envconfig/changelog/fixed/empty-otter.md")
		case "git worktree remove --force " + mockTempDir:
			return "", errors.New("cleanup failed")
		}
		return "", nil
	})
	err := a.run()
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git worktree add -b chore/release-2026-08-04-abc234de /tmp/prepare-go-release-123456 origin/main

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo /tmp/prepare-go-release-123456 --version 0.1.0 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog
		empty fragment: /tmp/prepare-go-release-123456/contrib/envconfig/changelog/fixed/empty-otter.md

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456
		cleanup failed
	`)
	testEqual(t, eff.output.String(), `
		Preparing release PR

		[1/3] Fetch origin, prepare changelog tool, and create worktree
		[2/3] Update release files
	`)
	testEqual(t, fmt.Sprint(err), `
		changelog-tool prepare: empty fragment: /tmp/prepare-go-release-123456/contrib/envconfig/changelog/fixed/empty-otter.md
		remove worktree: cleanup failed
	`)
	testEqualMaps(t, eff.files, input)
}

func TestStageChangelogFragmentValidationFailed(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n"
	input["contrib/envconfig/changelog/fixed/empty-otter.md"] = ""
	a, eff := newMockStage(stageApp{modules: []pure.VersionedModule{
		{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 3}},
	}}, input, func(cmd string) (string, error) {
		if cmd == "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo "+mockTempDir+" --version 1.0.3 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog" {
			return "", errors.New("empty fragment: /tmp/prepare-go-release-123456/contrib/envconfig/changelog/fixed/empty-otter.md")
		}
		return "", nil
	})
	err := a.run()
	testEqual(t, fmt.Sprint(err), "changelog-tool prepare: empty fragment: /tmp/prepare-go-release-123456/contrib/envconfig/changelog/fixed/empty-otter.md")
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git worktree add -b chore/release-2026-08-04-abc234de /tmp/prepare-go-release-123456 origin/main

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo /tmp/prepare-go-release-123456 --version 1.0.3 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog
		empty fragment: /tmp/prepare-go-release-123456/contrib/envconfig/changelog/fixed/empty-otter.md

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456

		# Running in /repo:
		$ git branch -D -- chore/release-2026-08-04-abc234de
	`)
	testEqual(t, eff.output.String(), `
		Preparing release PR

		[1/3] Fetch origin, prepare changelog tool, and create worktree
		[2/3] Update release files
	`)
	testEqualMaps(t, eff.files, input)
}

func TestStageChangelogPreparationFailed(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n"
	input["contrib/envconfig/changelog/fixed/dancing-duck.md"] = "A fix.\n"
	a, eff := newMockStage(stageApp{modules: []pure.VersionedModule{
		{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 3}},
	}}, input, func(cmd string) (string, error) {
		if cmd == "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo "+mockTempDir+" --version 1.0.3 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog" {
			return "", errors.New("command failed")
		}
		return "", nil
	})
	err := a.run()
	testEqual(t, fmt.Sprint(err), "changelog-tool prepare: command failed")
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git worktree add -b chore/release-2026-08-04-abc234de /tmp/prepare-go-release-123456 origin/main

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo /tmp/prepare-go-release-123456 --version 1.0.3 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog
		command failed

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456

		# Running in /repo:
		$ git branch -D -- chore/release-2026-08-04-abc234de
	`)
	testEqual(t, eff.output.String(), `
		Preparing release PR

		[1/3] Fetch origin, prepare changelog tool, and create worktree
		[2/3] Update release files
	`)
	testEqualMaps(t, eff.files, input)
}

func TestStageStagingFailed(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n"
	input["contrib/envconfig/changelog/fixed/dancing-duck.md"] = "A fix.\n"
	output := maps.Clone(input)
	output["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n\n## [1.0.3] - 2026-08-04\n\n### Fixed\n\n- A fix.\n"
	delete(output, "contrib/envconfig/changelog/fixed/dancing-duck.md")
	a, eff := newMockStage(stageApp{modules: []pure.VersionedModule{
		{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 3}},
	}}, input, nil)
	eff.commandHandler = func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse HEAD":
			return strings.TrimSpace(sdkRustRevision), nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo " + mockTempDir + " --version 1.0.3 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog":
			eff.files["contrib/envconfig/CHANGELOG.md"] = output["contrib/envconfig/CHANGELOG.md"]
			delete(eff.files, "contrib/envconfig/changelog/fixed/dancing-duck.md")
		case "git diff --name-only --diff-filter=D -z -- contrib/envconfig/changelog/":
			return "contrib/envconfig/changelog/fixed/dancing-duck.md\x00", nil
		case "git add -A -- contrib/envconfig/CHANGELOG.md contrib/envconfig/changelog/fixed/dancing-duck.md":
			return "", errors.New("command failed")
		}
		return "", nil
	}
	err := a.run()
	testEqual(t, fmt.Sprint(err), "stage release files: command failed")
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git worktree add -b chore/release-2026-08-04-abc234de /tmp/prepare-go-release-123456 origin/main

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- prepare --repo /tmp/prepare-go-release-123456 --version 1.0.3 --date 2026-08-04 --changelog contrib/envconfig/CHANGELOG.md --fragments contrib/envconfig/changelog

		# Running in /tmp/prepare-go-release-123456:
		$ git diff --name-only --diff-filter=D -z -- contrib/envconfig/changelog/
		contrib/envconfig/changelog/fixed/dancing-duck.md`+"\x00"+`

		# Running in /tmp/prepare-go-release-123456:
		$ git add -A -- contrib/envconfig/CHANGELOG.md contrib/envconfig/changelog/fixed/dancing-duck.md
		command failed

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456

		# Running in /repo:
		$ git branch -D -- chore/release-2026-08-04-abc234de
	`)
	testEqual(t, eff.output.String(), `
		Preparing release PR

		[1/3] Fetch origin, prepare changelog tool, and create worktree
		[2/3] Update release files
		[3/3] Commit and publish draft PR
	`)
	testEqualMaps(t, eff.files, output)
}

// -- VET ---------------------------------------

func TestVetCommit(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	commit := "1234567890abcdef1234567890abcdef12345678"
	input := make(map[string]string)
	input["go.mod"] = stripIndentation(`
		module go.temporal.io/sdk
		require go.temporal.io/api v1.63.4
	`)
	input["CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.48.0] - 2026-08-04

		### Fixed

		- A fix reviewed in the PR.
	`) + "\n"
	input["internal/version.go"] = stripIndentation(`
		const (
			SDKVersion = "1.48.0"
		)
	`)
	input["/repo/CHANGELOG.md"] = "Local edits must not be inspected.\n"
	input["contrib/envconfig/changelog/fixed/late-llama.md"] = "A fix for an unreleased module.\n"
	output := maps.Clone(input)
	a, eff := newMockVet(vetApp{commit: "1234567", modules: []pure.VersionedModule{
		{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
	}}, input, func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse --verify --end-of-options 1234567^{commit}":
			return commit + "\n", nil
		case "git tag --list v*":
			return "v1.47.2\n", nil
		}
		return "", nil
	})
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	testEqualMaps(t, eff.files, output)
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git rev-parse --verify --end-of-options 1234567^{commit}
		`+commit+`

		# Running in /repo:
		$ git worktree add --detach /tmp/prepare-go-release-123456 `+commit+`

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list v*
		v1.47.2

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.48.0 --changelog CHANGELOG.md

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments changelog --require-no-fragments

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456
	`)
	testEqual(t, eff.output.String(), `
		Checking release readiness

		[1/2] Fetch origin, prepare changelog tool, and create worktree
		[2/2] Validate release files
		      go.temporal.io/sdk: validate new version number
		      go.temporal.io/sdk: validate go.mod
		      go.temporal.io/sdk: verify that go.mod requirements are published
		      go.temporal.io/sdk: validate version.go
		      go.temporal.io/sdk: validate changelog
		      go.temporal.io/sdk: passed inspection ✔
	`)
}

func TestVetReportsAllBlockedModules(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	tally, err := pure.ContribModule("contrib/tally")
	if err != nil {
		t.Fatal(err)
	}
	input := make(map[string]string)
	input["contrib/envconfig/go.mod"] = stripIndentation(`
		module go.temporal.io/sdk/contrib/envconfig
		require (
			go.temporal.io/api v1.63.4
			go.temporal.io/sdk v1.47.0
		)
	`)
	input["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n\n## [0.0.1] - 2026-07-28\n"
	a, eff := newMockVet(vetApp{commit: "abc123", modules: []pure.VersionedModule{
		{Module: contribEnvconfig(t), Version: pure.Version{0, 2, 0}},
		{Module: tally, Version: pure.Version{0, 1, 0}},
	}}, input, func(cmd string) (string, error) {
		switch cmd {
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo " + mockTempDir + " --version 0.2.0 --changelog contrib/envconfig/CHANGELOG.md":
			return "", errors.New("missing release section for 0.2.0")
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo " + mockTempDir + " --version 0.1.0 --changelog contrib/tally/CHANGELOG.md":
			return "", errors.New("missing changelog")
		case "git rev-parse --verify --end-of-options abc123^{commit}":
			return "abc123\n", nil
		}
		return "", nil
	})
	lookupErr := errors.New("look up go.temporal.io/sdk v1.47.0: proxy unavailable")
	eff.moduleLookupHandler = func(modulePath, version string) (bool, error) {
		if modulePath == "go.temporal.io/sdk" {
			return false, lookupErr
		}
		return false, nil
	}
	err = a.run()
	if !errors.Is(err, lookupErr) {
		t.Fatalf("expected the dependency lookup error, got %v", err)
	}
	testEqual(t, eff.output.String(), `
		Checking release readiness

		[1/2] Fetch origin, prepare changelog tool, and create worktree
		[2/2] Validate release files
		      go.temporal.io/sdk/contrib/envconfig: validate new version number
		      go.temporal.io/sdk/contrib/envconfig: validate go.mod
		      go.temporal.io/sdk/contrib/envconfig: verify that go.mod requirements are published
		      go.temporal.io/sdk/contrib/envconfig: validate changelog
		      go.temporal.io/sdk/contrib/tally: validate new version number
		      go.temporal.io/sdk/contrib/tally: validate go.mod
		      go.temporal.io/sdk/contrib/tally: validate changelog
		      go.temporal.io/sdk/contrib/envconfig: failed inspection ✘
		      go.temporal.io/sdk/contrib/tally: failed inspection ✘
	`)
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git rev-parse --verify --end-of-options abc123^{commit}
		abc123

		# Running in /repo:
		$ git worktree add --detach /tmp/prepare-go-release-123456 abc123

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list contrib/envconfig/v*

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 0.2.0 --changelog contrib/envconfig/CHANGELOG.md
		missing release section for 0.2.0

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments contrib/envconfig/changelog --require-no-fragments

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list contrib/tally/v*

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 0.1.0 --changelog contrib/tally/CHANGELOG.md
		missing changelog

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments contrib/tally/changelog --require-no-fragments

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456
	`)
	testEqual(t, fmt.Sprint(err), `
		go.temporal.io/sdk/contrib/envconfig: proposed version 0.2.0 must be a major, minor, or patch increment of 0.0.0; choose 1.0.0, 0.1.0, or 0.0.1
		go.temporal.io/sdk/contrib/envconfig: go.temporal.io/api v1.63.4 is not published on the Go module proxy
		go.temporal.io/sdk/contrib/envconfig: look up go.temporal.io/sdk v1.47.0: proxy unavailable
		go.temporal.io/sdk/contrib/envconfig: changelog-tool release-notes: missing release section for 0.2.0
		go.temporal.io/sdk/contrib/tally: read /tmp/prepare-go-release-123456/contrib/tally/go.mod: file does not exist
		go.temporal.io/sdk/contrib/tally: changelog-tool release-notes: missing changelog
	`)
	testEqualMaps(t, eff.files, input)
}

// -- TAG -------------------------------------------------

func TestTag(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	commit := "1234567890abcdef1234567890abcdef12345678"
	modules := []pure.VersionedModule{
		{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
		{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 3}},
	}
	input := make(map[string]string)
	input["CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.48.0] - 2026-08-02

		### Fixed

		- An SDK fix.
	`) + "\n"
	input["contrib/envconfig/CHANGELOG.md"] = stripIndentation(`
		# Changelog

		## [1.0.3] - 2026-08-04

		### Added

		- A contrib feature.
	`) + "\n"
	input["go.mod"] = stripIndentation(`
		module go.temporal.io/sdk
		require go.temporal.io/api v1.63.4
	`)
	input["contrib/envconfig/go.mod"] = stripIndentation(`
		module go.temporal.io/sdk/contrib/envconfig
		require go.temporal.io/sdk v1.47.0
	`)
	input["internal/version.go"] = stripIndentation(`
		const (
			SDKVersion = "1.48.0"
		)
	`)
	sdkNotes := stripIndentation(`
		## Notable Changes

		### Fixed

		- An SDK fix.
	`) + "\n"
	contribNotes := stripIndentation(`
		## Notable Changes

		### Added

		- A contrib feature.
	`) + "\n"
	output := maps.Clone(input)
	output["prepare-release-notes.md"] = contribNotes
	sdkOutput := maps.Clone(input)
	sdkOutput["prepare-release-notes.md"] = sdkNotes

	a, eff := newMockTag(tagApp{modules: modules, commit: "1234567"}, input, nil)
	eff.commandHandler = func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse HEAD":
			return strings.TrimSpace(sdkRustRevision), nil
		case "git rev-parse --verify --end-of-options 1234567^{commit}":
			return commit + "\n", nil
		case "git tag --list v*":
			return "v1.47.2\n", nil
		case "git tag --list contrib/envconfig/v*":
			return "contrib/envconfig/v1.0.2\n", nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo " + mockTempDir + " --version 1.48.0 --changelog CHANGELOG.md":
			return sdkNotes, nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo " + mockTempDir + " --version 1.0.3 --changelog contrib/envconfig/CHANGELOG.md":
			return contribNotes, nil
		case "gh release create v1.48.0 --draft --target " + commit + " --title v1.48.0 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --generate-notes":
			testEqualMaps(t, eff.files, sdkOutput)
			return "https://github.com/temporalio/sdk-go/releases/tag/untagged-sdk\n", nil
		case "gh release create contrib/envconfig/v1.0.3 --draft --target " + commit + " --title contrib/envconfig/v1.0.3 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --latest=false":
			testEqualMaps(t, eff.files, output)
			return "https://github.com/temporalio/sdk-go/releases/tag/untagged-contrib\n", nil
		}
		return "", nil
	}
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	testEqualMaps(t, eff.files, output)
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ gh api repos/{owner}/{repo}/releases?per_page=100 --paginate --jq ".[] | [.tag_name, .html_url] | @tsv"

		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git rev-parse --verify --end-of-options 1234567^{commit}
		`+commit+`

		# Running in /repo:
		$ git worktree add --detach /tmp/prepare-go-release-123456 `+commit+`

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list v*
		v1.47.2

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.48.0 --changelog CHANGELOG.md
		## Notable Changes

		### Fixed

		- An SDK fix.

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments changelog --require-no-fragments

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list contrib/envconfig/v*
		contrib/envconfig/v1.0.2

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.0.3 --changelog contrib/envconfig/CHANGELOG.md
		## Notable Changes

		### Added

		- A contrib feature.

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments contrib/envconfig/changelog --require-no-fragments

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.48.0 --changelog CHANGELOG.md
		## Notable Changes

		### Fixed

		- An SDK fix.

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.0.3 --changelog contrib/envconfig/CHANGELOG.md
		## Notable Changes

		### Added

		- A contrib feature.

		# Running in /tmp/prepare-go-release-123456:
		$ gh release create v1.48.0 --draft --target `+commit+` --title v1.48.0 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --generate-notes
		https://github.com/temporalio/sdk-go/releases/tag/untagged-sdk

		# Running in /tmp/prepare-go-release-123456:
		$ gh release create contrib/envconfig/v1.0.3 --draft --target `+commit+` --title contrib/envconfig/v1.0.3 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --latest=false
		https://github.com/temporalio/sdk-go/releases/tag/untagged-contrib

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456
	`)
	testEqual(t, eff.output.String(), `
		Creating draft releases for sdk=1.48.0 contrib/envconfig=1.0.3

		[1/4] Fetch origin, prepare changelog tool, and create worktree
		[2/4] Vet released modules
		      go.temporal.io/sdk: validate new version number
		      go.temporal.io/sdk: validate go.mod
		      go.temporal.io/sdk: verify that go.mod requirements are published
		      go.temporal.io/sdk: validate version.go
		      go.temporal.io/sdk: validate changelog
		      go.temporal.io/sdk/contrib/envconfig: validate new version number
		      go.temporal.io/sdk/contrib/envconfig: validate go.mod
		      go.temporal.io/sdk/contrib/envconfig: verify that go.mod requirements are published
		      go.temporal.io/sdk/contrib/envconfig: validate changelog
		      go.temporal.io/sdk: passed inspection ✔
		      go.temporal.io/sdk/contrib/envconfig: passed inspection ✔
		[3/4] Get release notes
		[4/4] Create draft release(s)
		      Draft release: https://github.com/temporalio/sdk-go/releases/tag/untagged-sdk
		      Draft release: https://github.com/temporalio/sdk-go/releases/tag/untagged-contrib
		      WARNING: Editing on GitHub enables "Set as the latest release". Make sure to toggle it back off when you release contrib/envconfig/v1.0.3.
	`)
}

func TestTagEmpty(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["contrib/envconfig/go.mod"] = "module go.temporal.io/sdk/contrib/envconfig\n"
	input["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n\n## [1.0.3] - 2026-08-04\n"
	output := maps.Clone(input)
	output["prepare-release-notes.md"] = "## Notable Changes\n\n"
	a, eff := newMockTag(tagApp{commit: "abc123", modules: []pure.VersionedModule{
		{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 3}},
	}}, input, func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse --verify --end-of-options abc123^{commit}":
			return "abc123\n", nil
		case "git tag --list contrib/envconfig/v*":
			return "contrib/envconfig/v1.0.2\n", nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo " + mockTempDir + " --version 1.0.3 --changelog contrib/envconfig/CHANGELOG.md":
			return "## Notable Changes\n\n", nil
		case "gh release create contrib/envconfig/v1.0.3 --draft --target abc123 --title contrib/envconfig/v1.0.3 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --latest=false":
			return "https://github.com/temporalio/sdk-go/releases/tag/draft\n", nil
		}
		return "", nil
	})
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	testEqualMaps(t, eff.files, output)
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ gh api repos/{owner}/{repo}/releases?per_page=100 --paginate --jq ".[] | [.tag_name, .html_url] | @tsv"

		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git rev-parse --verify --end-of-options abc123^{commit}
		abc123

		# Running in /repo:
		$ git worktree add --detach /tmp/prepare-go-release-123456 abc123

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list contrib/envconfig/v*
		contrib/envconfig/v1.0.2

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.0.3 --changelog contrib/envconfig/CHANGELOG.md
		## Notable Changes

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments contrib/envconfig/changelog --require-no-fragments

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.0.3 --changelog contrib/envconfig/CHANGELOG.md
		## Notable Changes

		# Running in /tmp/prepare-go-release-123456:
		$ gh release create contrib/envconfig/v1.0.3 --draft --target abc123 --title contrib/envconfig/v1.0.3 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --latest=false
		https://github.com/temporalio/sdk-go/releases/tag/draft

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456
	`)
	testEqual(t, eff.output.String(), `
		Creating draft releases for contrib/envconfig=1.0.3

		[1/4] Fetch origin, prepare changelog tool, and create worktree
		[2/4] Vet released modules
		      go.temporal.io/sdk/contrib/envconfig: validate new version number
		      go.temporal.io/sdk/contrib/envconfig: validate go.mod
		      go.temporal.io/sdk/contrib/envconfig: verify that go.mod requirements are published
		      go.temporal.io/sdk/contrib/envconfig: validate changelog
		      go.temporal.io/sdk/contrib/envconfig: passed inspection ✔
		[3/4] Get release notes
		[4/4] Create draft release(s)
		      Draft release: https://github.com/temporalio/sdk-go/releases/tag/draft
		      WARNING: Editing on GitHub enables "Set as the latest release". Make sure to toggle it back off when you release contrib/envconfig/v1.0.3.
	`)
}

func TestTagVetBeforePublish(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	input := make(map[string]string)
	input["go.mod"] = "module incorrect\n"
	input["CHANGELOG.md"] = "# Changelog\n\n## [1.48.0] - 2026-08-04\n\n### Fixed\n\n- A fix.\n"
	input["contrib/envconfig/go.mod"] = "module go.temporal.io/sdk/contrib/envconfig\n"
	input["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n\n## [1.0.3] - 2026-08-03\n"
	input["contrib/envconfig/changelog/fixed/late-llama.md"] = "A fix merged during review.\n"
	a, eff := newMockTag(tagApp{commit: "abc123", modules: []pure.VersionedModule{
		{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
		{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 3}},
	}}, input, func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse --verify --end-of-options abc123^{commit}":
			return "abc123\n", nil
		case "git tag --list v*":
			return "v1.47.2\n", nil
		case "git tag --list contrib/envconfig/v*":
			return "contrib/envconfig/v1.0.2\n", nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo " + mockTempDir + " --fragments contrib/envconfig/changelog --require-no-fragments":
			return "", errors.New("unmerged fragment: contrib/envconfig/changelog/fixed/late-llama.md")
		}
		return "", nil
	})
	err := a.run()
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ gh api repos/{owner}/{repo}/releases?per_page=100 --paginate --jq ".[] | [.tag_name, .html_url] | @tsv"

		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git rev-parse --verify --end-of-options abc123^{commit}
		abc123

		# Running in /repo:
		$ git worktree add --detach /tmp/prepare-go-release-123456 abc123

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list v*
		v1.47.2

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.48.0 --changelog CHANGELOG.md

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments changelog --require-no-fragments

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list contrib/envconfig/v*
		contrib/envconfig/v1.0.2

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 1.0.3 --changelog contrib/envconfig/CHANGELOG.md

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments contrib/envconfig/changelog --require-no-fragments
		unmerged fragment: contrib/envconfig/changelog/fixed/late-llama.md

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456
	`)
	testEqual(t, eff.output.String(), `
		Creating draft releases for sdk=1.48.0 contrib/envconfig=1.0.3

		[1/4] Fetch origin, prepare changelog tool, and create worktree
		[2/4] Vet released modules
		      go.temporal.io/sdk: validate new version number
		      go.temporal.io/sdk: validate go.mod
		      go.temporal.io/sdk: validate version.go
		      go.temporal.io/sdk: validate changelog
		      go.temporal.io/sdk/contrib/envconfig: validate new version number
		      go.temporal.io/sdk/contrib/envconfig: validate go.mod
		      go.temporal.io/sdk/contrib/envconfig: verify that go.mod requirements are published
		      go.temporal.io/sdk/contrib/envconfig: validate changelog
		      go.temporal.io/sdk: failed inspection ✘
		      go.temporal.io/sdk/contrib/envconfig: failed inspection ✘
	`)
	testEqual(t, fmt.Sprint(err), `
		go.temporal.io/sdk: go.mod declares module "incorrect", expected "go.temporal.io/sdk"
		go.temporal.io/sdk: read /tmp/prepare-go-release-123456/internal/version.go: file does not exist
		go.temporal.io/sdk/contrib/envconfig: changelog-tool check: unmerged fragment: contrib/envconfig/changelog/fixed/late-llama.md
	`)
	testEqualMaps(t, eff.files, input)
}

func TestTagStillReportsCreatedDraftsOnFailure(t *testing.T) {
	t.Setenv("PUBLISHER_SDK_RUST", "/sdk-rust")
	tally, err := pure.ContribModule("contrib/tally")
	if err != nil {
		t.Fatal(err)
	}
	input := make(map[string]string)
	input["contrib/envconfig/go.mod"] = "module go.temporal.io/sdk/contrib/envconfig\n"
	input["contrib/tally/go.mod"] = "module go.temporal.io/sdk/contrib/tally\n"
	input["contrib/envconfig/CHANGELOG.md"] = "# Changelog\n\n## [0.1.0] - 2026-08-04\n\n### Added\n\n- A feature.\n"
	input["contrib/tally/CHANGELOG.md"] = "# Changelog\n\n## [0.1.0] - 2026-08-04\n\n### Added\n\n- A feature.\n"
	notes := "## Notable Changes\n\n### Added\n\n- A feature.\n"
	output := maps.Clone(input)
	output["prepare-release-notes.md"] = notes
	a, eff := newMockTag(tagApp{commit: "abc123", modules: []pure.VersionedModule{
		{Module: contribEnvconfig(t), Version: pure.Version{0, 1, 0}},
		{Module: tally, Version: pure.Version{0, 1, 0}},
	}}, input, func(cmd string) (string, error) {
		switch cmd {
		case "git rev-parse --verify --end-of-options abc123^{commit}":
			return "abc123\n", nil
		case "cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo " + mockTempDir + " --version 0.1.0 --changelog contrib/envconfig/CHANGELOG.md",
			"cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo " + mockTempDir + " --version 0.1.0 --changelog contrib/tally/CHANGELOG.md":
			return notes, nil
		case "gh release create contrib/envconfig/v0.1.0 --draft --target abc123 --title contrib/envconfig/v0.1.0 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --latest=false":
			return "https://github.com/temporalio/sdk-go/releases/tag/untagged-envconfig\n", nil
		case "gh release create contrib/tally/v0.1.0 --draft --target abc123 --title contrib/tally/v0.1.0 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --latest=false":
			return "", errors.New("command failed")
		}
		return "", nil
	})
	err = a.run()
	testEqualMaps(t, eff.files, output)
	testEqual(t, eff.audit.String(), `
		# Running in /repo:
		$ gh api repos/{owner}/{repo}/releases?per_page=100 --paginate --jq ".[] | [.tag_name, .html_url] | @tsv"

		# Running in /repo:
		$ git fetch --tags origin

		# Running in /sdk-rust:
		$ git rev-parse HEAD
		`+strings.TrimSpace(sdkRustRevision)+`

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- --help --repo /repo

		# Running in /repo:
		$ git rev-parse --verify --end-of-options abc123^{commit}
		abc123

		# Running in /repo:
		$ git worktree add --detach /tmp/prepare-go-release-123456 abc123

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list contrib/envconfig/v*

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 0.1.0 --changelog contrib/envconfig/CHANGELOG.md
		## Notable Changes

		### Added

		- A feature.

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments contrib/envconfig/changelog --require-no-fragments

		# Running in /tmp/prepare-go-release-123456:
		$ git tag --list contrib/tally/v*

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 0.1.0 --changelog contrib/tally/CHANGELOG.md
		## Notable Changes

		### Added

		- A feature.

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- check --repo /tmp/prepare-go-release-123456 --fragments contrib/tally/changelog --require-no-fragments

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 0.1.0 --changelog contrib/envconfig/CHANGELOG.md
		## Notable Changes

		### Added

		- A feature.

		# Running in /sdk-rust:
		$ cargo run --quiet --manifest-path /sdk-rust/crates/changelog-release-notes/Cargo.toml --bin changelog-tool -- release-notes --repo /tmp/prepare-go-release-123456 --version 0.1.0 --changelog contrib/tally/CHANGELOG.md
		## Notable Changes

		### Added

		- A feature.

		# Running in /tmp/prepare-go-release-123456:
		$ gh release create contrib/envconfig/v0.1.0 --draft --target abc123 --title contrib/envconfig/v0.1.0 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --latest=false
		https://github.com/temporalio/sdk-go/releases/tag/untagged-envconfig

		# Running in /tmp/prepare-go-release-123456:
		$ gh release create contrib/tally/v0.1.0 --draft --target abc123 --title contrib/tally/v0.1.0 --notes-file /tmp/prepare-go-release-123456/prepare-release-notes.md --latest=false
		command failed

		# Running in /repo:
		$ git worktree remove --force /tmp/prepare-go-release-123456
	`)
	testEqual(t, eff.output.String(), `
		Creating draft releases for contrib/envconfig=0.1.0 contrib/tally=0.1.0

		[1/4] Fetch origin, prepare changelog tool, and create worktree
		[2/4] Vet released modules
		      go.temporal.io/sdk/contrib/envconfig: validate new version number
		      go.temporal.io/sdk/contrib/envconfig: validate go.mod
		      go.temporal.io/sdk/contrib/envconfig: verify that go.mod requirements are published
		      go.temporal.io/sdk/contrib/envconfig: validate changelog
		      go.temporal.io/sdk/contrib/tally: validate new version number
		      go.temporal.io/sdk/contrib/tally: validate go.mod
		      go.temporal.io/sdk/contrib/tally: verify that go.mod requirements are published
		      go.temporal.io/sdk/contrib/tally: validate changelog
		      go.temporal.io/sdk/contrib/envconfig: passed inspection ✔
		      go.temporal.io/sdk/contrib/tally: passed inspection ✔
		[3/4] Get release notes
		[4/4] Create draft release(s)
		      Draft release: https://github.com/temporalio/sdk-go/releases/tag/untagged-envconfig
		      WARNING: Editing on GitHub enables "Set as the latest release". Make sure to toggle it back off when you release contrib/envconfig/v0.1.0.
	`)
	testEqual(t, fmt.Sprint(err), "create draft release contrib/tally/v0.1.0: command failed")

	eff.commandHandler = func(cmd string) (string, error) {
		testEqual(t, cmd, `gh api repos/{owner}/{repo}/releases?per_page=100 --paginate --jq ".[] | [.tag_name, .html_url] | @tsv"`)
		return "v1.0.0\thttps://example.com/old\ncontrib/envconfig/v0.1.0\thttps://example.com/untagged-envconfig\n", nil
	}
	testEqual(t, fmt.Sprint(a.run()), "GitHub release already exists for contrib/envconfig/v0.1.0, delete it and try again: https://example.com/untagged-envconfig")
}

func TestCoreToolSetupFailure(t *testing.T) {
	modules := []pure.VersionedModule{
		{Module: pure.SDKModule(), Version: pure.Version{1, 48, 0}},
		{Module: contribEnvconfig(t), Version: pure.Version{1, 0, 3}},
	}
	for _, name := range []string{"stage", "vet", "tag"} {
		t.Run(name, func(t *testing.T) {
			a, eff := newMockApp(app{}, nil, nil)
			eff.commandHandler = func(cmd string) (string, error) {
				if cmd == "git rev-parse HEAD" {
					return "wrong-revision\n", nil
				}
				return "", nil
			}
			var c command
			switch name {
			case "stage":
				c = &stageApp{app: *a, modules: modules}
			case "vet":
				c = &vetApp{app: *a, modules: modules, commit: "abc123"}
			case "tag":
				c = &tagApp{app: *a, modules: modules, commit: "abc123"}
			}
			err := c.run()
			if err == nil || !strings.Contains(err.Error(), "wrong-revision") {
				t.Fatalf("expected a tool setup error, got %v", err)
			}
			audit := eff.audit.String()
			if count := strings.Count(audit, "$ git rev-parse HEAD\n"); count != 1 {
				t.Fatalf("verified the tool checkout %d times, want 1", count)
			}
			if strings.Contains(audit, "git worktree add") || strings.Contains(audit, "cargo ") {
				t.Fatalf("started release work after a tool setup failure:\n%s", audit)
			}
			if strings.Contains(eff.output.String(), "validate new version number") {
				t.Fatal("reported a global setup failure during per-module validation")
			}
		})
	}
}

// -- COMMANDS ---------------------------------------

func TestNewCommand(t *testing.T) {
	tests := []struct {
		name            string
		args            []string
		wantDirs        []string
		wantErr         string
		wantVetOverride bool
	}{
		{name: "gate changelog", args: []string{"gate", "abc123"}},
		{name: "skip changelog", args: []string{"gate", "-skip-changelog=true", "abc123"}},
		{name: "missing changelog base", args: []string{"gate"}, wantErr: "usage: publisher gate [-skip-changelog] BASE_COMMIT"},
		{name: "extra changelog argument", args: []string{"gate", "abc123", "extra"}, wantErr: "usage: publisher gate [-skip-changelog] BASE_COMMIT"},
		{name: "find releases", args: []string{"steward"}},
		{name: "stage SDK", args: []string{"stage", "sdk=1.48.0"}},
		{name: "explicit stage branch", args: []string{"stage", "-branch", "dplyukhin/custom-release", "sdk=1.48.0"}},
		{name: "stage contrib", args: []string{"stage", "contrib/envconfig=1.0.3"}, wantDirs: []string{"contrib/envconfig"}},
		{name: "nested contrib module", args: []string{"stage", "contrib/aws/s3driver/awssdkv2=0.2.2"}, wantDirs: []string{"contrib/aws/s3driver/awssdkv2"}},
		{name: "trailing slash", args: []string{"stage", "contrib/envconfig/=1.0.3"}, wantDirs: []string{"contrib/envconfig"}},
		{name: "vet release commit", args: []string{"vet", "abc123", "sdk=1.48.0"}},
		{name: "tag SDK", args: []string{"tag", "abc123", "sdk=1.48.0"}},
		{name: "tag with vet override", args: []string{"tag", "-vet-override", "abc123", "sdk=1.48.0"}, wantVetOverride: true},
		{name: "tag without vet override", args: []string{"tag", "-vet-override=false", "abc123", "sdk=1.48.0"}},
		{name: "tag contrib", args: []string{"tag", "abc123", "contrib/envconfig=1.0.3"}, wantDirs: []string{"contrib/envconfig"}},
		{name: "unknown command", args: []string{"unknown"}, wantErr: "unknown command \"unknown\"\n" + usage},
		{name: "old invocation", args: []string{"1.48.0"}, wantErr: "unknown command \"1.48.0\"\n" + usage},
		{name: "multiple stage assignments", args: []string{"stage", "sdk=1.48.0", "contrib/envconfig=1.0.3"}, wantDirs: []string{"", "contrib/envconfig"}},
		{name: "multiple tag assignments", args: []string{"tag", "abc123", "sdk=1.48.0", "contrib/envconfig=1.0.3"}, wantDirs: []string{"", "contrib/envconfig"}},
		{name: "duplicate SDK", args: []string{"stage", "sdk=1.48.0", "sdk=1.48.1"}, wantErr: `module "go.temporal.io/sdk" is specified more than once`},
		{name: "duplicate contrib", args: []string{"stage", "contrib/envconfig=1.0.3", "./contrib/envconfig/=1.1.0"}, wantErr: `module "go.temporal.io/sdk/contrib/envconfig" is specified more than once`},
		{name: "duplicate release module", args: []string{"tag", "abc123", "sdk=1.48.0", "sdk=1.48.0"}, wantErr: `module "go.temporal.io/sdk" is specified more than once`},
		{name: "invalid second version", args: []string{"stage", "sdk=1.48.0", "contrib/envconfig=bad"}, wantErr: `invalid version "bad"; expected a version like '1.48.0'`},
		{name: "release kind", args: []string{"stage", "sdk=minor"}, wantErr: `invalid version "minor"; expected a version like '1.48.0'`},
		{name: "non-contrib module", args: []string{"stage", "internal=1.0.3"}, wantErr: `invalid module "internal"; expected a slash-separated contrib module directory such as 'contrib/envconfig'`},
		{name: "escaping module", args: []string{"stage", "contrib/../internal=1.0.3"}, wantErr: `invalid module "contrib/../internal"; expected a slash-separated contrib module directory such as 'contrib/envconfig'`},
		{name: "missing equals", args: []string{"stage", "contrib/envconfig"}, wantErr: `invalid release "contrib/envconfig"; expected MODULE=VERSION, such as 'sdk=1.48.0'`},
		{name: "empty module", args: []string{"stage", "=1.0.3"}, wantErr: `invalid module ""; expected a slash-separated contrib module directory such as 'contrib/envconfig'`},
		{name: "empty version", args: []string{"stage", "contrib/envconfig="}, wantErr: `invalid version ""; expected a version like '1.48.0'`},
		{name: "extra equals", args: []string{"stage", "sdk=1.48.0=1.49.0"}, wantErr: `invalid version "1.48.0=1.49.0"; expected a version like '1.48.0'`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := newCommand(&mockEffects{}, test.args)
			if test.wantErr != "" {
				testEqual(t, fmt.Sprint(err), test.wantErr)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var name, commit string
			var modules []pure.VersionedModule
			switch got := got.(type) {
			case *gateApp:
				testEqual(t, got.baseCommit, "abc123")
				if want := test.name == "skip changelog"; got.skipChangelog != want {
					t.Fatalf("skip-changelog: got %t, want %t", got.skipChangelog, want)
				}
				return
			case *stewardApp:
				return
			case *stageApp:
				name, modules = "stage", got.modules
				if test.name == "explicit stage branch" {
					testEqual(t, got.branch, "dplyukhin/custom-release")
				}
			case *vetApp:
				name, commit, modules = "vet", got.commit, got.modules
			case *tagApp:
				name, commit, modules = "tag", got.commit, got.modules
				if got.vetOverride != test.wantVetOverride {
					t.Fatalf("vet-override: got %t, want %t", got.vetOverride, test.wantVetOverride)
				}
			default:
				t.Fatalf("unexpected command type: %T", got)
			}
			if name != test.args[0] {
				t.Fatalf("unexpected command: got %q, want %q", name, test.args[0])
			}
			if (name == "tag" || name == "vet") && commit != "abc123" {
				t.Fatalf("unexpected commit: %q", commit)
			}
			wantDirs := test.wantDirs
			if wantDirs == nil {
				wantDirs = []string{""}
			}
			if len(modules) != len(wantDirs) {
				t.Fatalf("unexpected module count: got %d, want %d", len(modules), len(wantDirs))
			}
			for i, module := range modules {
				if gotDir := module.Module.Dir; gotDir != wantDirs[i] {
					t.Fatalf("unexpected module directory: got %q, want %q", gotDir, wantDirs[i])
				}
			}
		})
	}
}
