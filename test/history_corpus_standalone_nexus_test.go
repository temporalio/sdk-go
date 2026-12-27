package test_test

import (
	"fmt"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/worker"
)

const historyCorpusStandaloneNexusFactory = "go.temporal.io/sdk/test:newStandaloneNexusHistoryReplayer"

func init() {
	historyCorpusFactories[historyCorpusStandaloneNexusFactory] = newStandaloneNexusHistoryReplayer
}

// Original registration helpers use require.Assertions for constructor failures.
// Reconstruct registrations without running a test method or a Nexus handler.
type historyCorpusRegistrationAssertions struct{}

func (historyCorpusRegistrationAssertions) Errorf(format string, args ...interface{}) {
	panic(fmt.Sprintf(format, args...))
}

func (historyCorpusRegistrationAssertions) FailNow() {
	panic("original replay registration helper failed")
}

func newStandaloneNexusHistoryReplayer() worker.WorkflowReplayer {
	r := worker.NewWorkflowReplayer()
	registrations := &historyCorpusRegistrationAdapter{Replayer: r, Aliases: map[string]string{}}
	original := &IntegrationTestSuite{Assertions: require.New(historyCorpusRegistrationAssertions{})}
	original.registerStandaloneNexusOperations(registrations)
	return r
}
