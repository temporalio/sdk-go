package main

import (
	"bytes"
	"fmt"
	"go/token"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestInspectTestSleeps(t *testing.T) {
	source := []byte(`package sample
import (
	"testing"
	"testing/synctest"
	clock "time"
)

func test(ready <-chan struct{}) {
	clock.Sleep(clock.Second)
	<-clock.After(clock.Second)
	select {
	case <-ready:
	case <-clock.After(clock.Second):
	}
	{
		clock := struct{ Sleep func(int) }{}
		clock.Sleep(1)
	}
}
func testVirtualTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock.Sleep(clock.Second)
		<-clock.After(clock.Second)
	})
}
`)
	var sleeps []string
	err := inspectTestSleeps("sample_test.go", source, func(pos token.Position, key string) {
		sleeps = append(sleeps, fmt.Sprintf("%d %s", pos.Line, key))
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"9 sample_test.go test clock.Sleep(clock.Second)",
		"10 sample_test.go test <-clock.After(clock.Second)",
	}
	if !slices.Equal(sleeps, want) {
		t.Fatalf("fixed sleeps = %q, want %q", sleeps, want)
	}
}

func TestCheckTestSleeps(t *testing.T) {
	source := []byte(`package sample
import "time"
func legacy() {
	time.Sleep(time.Second)
	time.Sleep(time.Second) // test-sleep: exercise a real server timeout
}
`)
	root := fstest.MapFS{
		"test/sample_test.go":      {Data: source},
		"test/sample.go":           {Data: source},
		"testdata/fixture_test.go": {Data: source},
	}
	entry := "test/sample_test.go legacy time.Sleep(time.Second)"
	legacy := "[legacy]\n" + entry + "\n"
	exceptions := "[exceptions]\n"
	var output bytes.Buffer
	if err := checkTestSleeps(root, exceptions+legacy, &output); err == nil {
		t.Fatal("check accepted a second sleep with only an inline comment")
	}
	if got := output.String(); strings.Count(got, "fixed sleep in test") != 1 ||
		!strings.Contains(got, "test/sample_test.go:5:") {
		t.Fatalf("expected exactly one diagnostic for the additional sleep, got %q", got)
	}
	output.Reset()
	exception := entry + "\texercise a real server timeout\n"
	if err := checkTestSleeps(root, exceptions+exception+legacy, &output); err != nil {
		t.Fatalf("check rejected the recorded exception: %v\n%s", err, &output)
	}
	if err := checkTestSleeps(root, exceptions+entry+"\n"+legacy, &output); err == nil ||
		!strings.Contains(err.Error(), "requires a reason") {
		t.Fatalf("expected a missing-reason error, got %v", err)
	}
	if err := checkTestSleeps(root, exceptions+exception+exception+legacy, &output); err == nil ||
		!strings.Contains(err.Error(), "unused exception") {
		t.Fatalf("expected an unused-exception error, got %v", err)
	}
}
