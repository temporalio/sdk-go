package main

import (
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
)

func newTestApp(t *testing.T) app {
	t.Helper()
	root := t.TempDir()
	a := app{
		sdk: sdkDir(filepath.Join(root, "sdk")),
		api: apiDir(filepath.Join(root, "api")),
		tmp: buildDir(filepath.Join(root, "build")),
	}
	for _, dir := range []string{a.api.witDir(), string(a.tmp)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func writeTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireTestFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}

func TestUpdateGeneratedFiles(t *testing.T) {
	for _, check := range []bool{false, true} {
		name := "write"
		if check {
			name = "check"
		}
		t.Run(name, func(t *testing.T) {
			a := newTestApp(t)
			a.options.check = check
			files := []struct{ generated, destination, contents string }{
				{"workflowservice.go", "internal/workflowservice.go", "workflow implementation"},
				{"workflowservice_facade.go", "workflow/workflowservice.go", "workflow facade"},
				{"notificationservice.go", "internal/notificationservice.go", "notification implementation"},
				{"notificationservice_facade.go", "temporalnexus/notificationservice.go", "notification facade"},
			}
			for _, file := range files {
				writeTestFile(t, filepath.Join(a.tmp.generatedDir(), file.generated), file.contents)
				contents := "stale"
				if check {
					contents = file.contents
				}
				writeTestFile(t, filepath.Join(string(a.sdk), file.destination), contents)
			}

			if err := a.updateGeneratedFiles(); err != nil {
				t.Fatal(err)
			}
			for _, file := range files {
				requireTestFile(t, filepath.Join(string(a.sdk), file.destination), file.contents)
				requireTestFile(t, filepath.Join(a.tmp.generatedDir(), file.generated), file.contents)
			}
		})
	}
}

func TestCheckGeneratedFacadeIsOutOfDate(t *testing.T) {
	a := newTestApp(t)
	a.options.check = true
	writeTestFile(t, filepath.Join(a.tmp.generatedDir(), "workflowservice.go"), "implementation")
	writeTestFile(t, filepath.Join(a.tmp.generatedDir(), "workflowservice_facade.go"), "new facade")
	writeTestFile(t, filepath.Join(string(a.sdk), "internal/workflowservice.go"), "implementation")
	facade := filepath.Join(string(a.sdk), "workflow/workflowservice.go")
	writeTestFile(t, facade, "old facade")

	err := a.updateGeneratedFiles()
	if err == nil || err.Error() != facade+" is out of date" {
		t.Fatalf("check generated facade: got %v, want out-of-date error for %s", err, facade)
	}
	requireTestFile(t, facade, "old facade")
}

// -----------------------------------------------------------------------------
// WIT STAGING
// -----------------------------------------------------------------------------

func TestStageWitFiles(t *testing.T) {
	a := newTestApp(t)
	workflow := filepath.FromSlash(workflowServiceWIT)
	notification := filepath.FromSlash("notificationservice/v1/notification-service.wit")
	dependency := filepath.FromSlash("deps/nexus-temporal-types/model.wit")
	const storageDirective = `/// @nexus.storage-target python="workflow_storage_target"`
	const upstream = storageDirective + ` go="SignalWithStartWorkflowStorageTarget"`
	writeTestFile(t, filepath.Join(a.api.witDir(), workflow), upstream)
	writeTestFile(t, filepath.Join(a.api.witDir(), notification), "notification")
	writeTestFile(t, filepath.Join(a.api.witDir(), dependency), "dependency")

	if err := a.stageWitFiles(); err != nil {
		t.Fatal(err)
	}

	requireTestFile(t, filepath.Join(a.tmp.witDir(), workflow), storageDirective)
	requireTestFile(t, filepath.Join(a.tmp.witDir(), notification), "notification")
	requireTestFile(t, filepath.Join(a.tmp.witDir(), dependency), "dependency")
	requireTestFile(t, filepath.Join(a.api.witDir(), workflow), upstream)
}

// -----------------------------------------------------------------------------
// PROTO DESCRIPTORS
// -----------------------------------------------------------------------------

func TestGenProtoDescriptors(t *testing.T) {
	a := app{tmp: buildDir(t.TempDir())}
	if err := a.genProtoDescriptors(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(a.tmp.descriptorsFile())
	if err != nil {
		t.Fatal(err)
	}
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(contents, &set); err != nil {
		t.Fatal(err)
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := files.FindDescriptorByName("temporal.api.workflowservice.v1.SignalWithStartWorkflowExecutionRequest"); err != nil {
		t.Fatal(err)
	}
	if _, err := files.FindDescriptorByName("temporal.api.notificationservice.v1.OnCompleteRequest"); err != nil {
		t.Fatal(err)
	}
}
