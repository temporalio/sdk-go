package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

func TestModuleVersion(t *testing.T) {
	tests := []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{name: "no build info", info: nil, want: "unknown"},
		{
			name: "main module from go install",
			info: &debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: "v0.7.0"}},
			want: "v0.7.0",
		},
		{
			name: "dependency from go tool",
			info: &debug.BuildInfo{
				Main: debug.Module{Path: "example.com/app", Version: "(devel)"},
				Deps: []*debug.Module{
					{Path: "golang.org/x/tools", Version: "v0.39.0"},
					{Path: modulePath, Version: "v0.7.0"},
				},
			},
			want: "v0.7.0",
		},
		{
			name: "replaced with a local directory",
			info: &debug.BuildInfo{
				Main: debug.Module{Path: "example.com/app"},
				Deps: []*debug.Module{{
					Path: modulePath, Version: "v0.7.0",
					Replace: &debug.Module{Path: "../workflowcheck"},
				}},
			},
			want: "(devel)",
		},
		{
			name: "module not in build",
			info: &debug.BuildInfo{Main: debug.Module{Path: "example.com/app"}},
			want: "unknown",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := moduleVersion(tt.info); got != tt.want {
				t.Fatalf("moduleVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestVersionFlagGoVetProtocol builds the binary and checks its -V=full output
// against the rules the go command uses to parse vet tool versions.
func TestVersionFlagGoVetProtocol(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the workflowcheck binary")
	}
	bin := filepath.Join(t.TempDir(), "workflowcheck")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("building workflowcheck: %v", err)
	}

	out, err := exec.Command(bin, "-V=full").Output()
	if err != nil {
		t.Fatalf("running workflowcheck -V=full: %v", err)
	}
	f := strings.Fields(string(out))
	if len(f) != 5 || f[0] != bin || f[1] != "version" || f[2] != "devel" ||
		f[3] == "unknown" || !strings.HasPrefix(f[4], "buildID=") {
		t.Fatalf("unexpected -V=full output: %q", out)
	}

	vetOut, err := exec.Command("go", "vet", "-vettool="+bin, "./workflow/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go vet with workflowcheck as vettool: %v\n%s", err, vetOut)
	}
}
