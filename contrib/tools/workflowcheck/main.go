package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"go.temporal.io/sdk/contrib/tools/workflowcheck/workflow"
	"golang.org/x/tools/go/analysis/singlechecker"
)

const modulePath = "go.temporal.io/sdk/contrib/tools/workflowcheck"

func main() {
	// singlechecker only registers its own -V flag when none exists, so this
	// one replaces it.
	flag.Var(versionFlag{}, "V", "print version and exit")
	singlechecker.Main(workflow.NewChecker(workflow.Config{}).NewAnalyzer())
}

// versionFlag implements the -V=full protocol that "go vet -vettool" uses to
// key its cache, adding the workflowcheck module version to the output.
type versionFlag struct{}

func (versionFlag) IsBoolFlag() bool { return true }
func (versionFlag) Get() any         { return nil }
func (versionFlag) String() string   { return "" }
func (versionFlag) Set(s string) error {
	if s != "full" {
		return fmt.Errorf("unsupported flag value: -V=%s (use -V=full)", s)
	}
	progname, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding executable for -V=full: %w", err)
	}
	f, err := os.Open(progname)
	if err != nil {
		return fmt.Errorf("opening executable for -V=full: %w", err)
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("hashing executable for -V=full: %w", err)
	}
	info, _ := debug.ReadBuildInfo()
	fmt.Println(versionLine(progname, moduleVersion(info), h.Sum(nil)))
	os.Exit(0)
	return nil
}

// versionLine keeps the "devel ... buildID=" shape so the go command keys its
// vet cache on the executable hash rather than on the version, which can be
// shared by builds with different dependencies or local changes.
func versionLine(progname, version string, buildID []byte) string {
	return fmt.Sprintf("%s version devel %s buildID=%x", progname, version, buildID)
}

// moduleVersion returns the workflowcheck module version recorded in info. The
// module is the main module for "go install" and a dependency for "go tool".
func moduleVersion(info *debug.BuildInfo) string {
	if info == nil {
		return "unknown"
	}
	mod := &info.Main
	if mod.Path != modulePath {
		mod = nil
		for _, dep := range info.Deps {
			if dep.Path == modulePath {
				mod = dep
				break
			}
		}
		if mod == nil {
			return "unknown"
		}
	}
	if mod.Replace != nil {
		mod = mod.Replace
	}
	if mod.Version == "" {
		return "(devel)"
	}
	return mod.Version
}
