package test_test

import (
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type historyCorpusDeclaration struct {
	owner     *testing.T
	recipe    string
	capturing atomic.Bool
}

var historyCorpusDeclarations sync.Map

func declareHistoryCorpus(t *testing.T, defaultRecipe string, recipes ...string) {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return
	}
	if len(recipes) > 1 {
		t.Fatal("exportHistory accepts at most one explicit replay recipe")
	}
	recipe := defaultRecipe
	if len(recipes) == 1 {
		recipe = recipes[0]
	}
	if _, known := historyCorpusFactories[recipe]; !known {
		t.Fatalf("exportHistory: unknown replay recipe %q", recipe)
	}
	declaration := &historyCorpusDeclaration{owner: t, recipe: recipe}
	if prior, loaded := historyCorpusDeclarations.LoadOrStore(t.Name(), declaration); loaded {
		if prior.(*historyCorpusDeclaration).recipe != recipe {
			t.Fatal("exportHistory cannot change the replay recipe within a declared test scope")
		}
		return
	}
	t.Cleanup(func() {
		historyCorpusDeclarations.Delete(t.Name())
		if !t.Failed() && !t.Skipped() && !declaration.capturing.Load() {
			t.Error("exportHistory: no client was observed for this declaration")
		}
	})
}

func historyCorpusDeclarationFor(t *testing.T) (*historyCorpusDeclaration, bool) {
	name := t.Name()
	for {
		if declaration, ok := historyCorpusDeclarations.Load(name); ok {
			return declaration.(*historyCorpusDeclaration), true
		}
		index := strings.LastIndexByte(name, '/')
		if index < 0 {
			return nil, false
		}
		name = name[:index]
	}
}

func (ts *IntegrationTestSuite) exportHistory(recipes ...string) {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return
	}
	declareHistoryCorpus(ts.T(), historyCorpusIntegrationFactory, recipes...)
	if ts.historyCorpus != nil {
		ts.historyCorpus.activate(ts.T())
	}
}

func (ts *WorkerHeartbeatTestSuite) exportHistory(recipes ...string) {
	if os.Getenv("TEMPORAL_TEST_HISTORY_DIR") == "" {
		return
	}
	declareHistoryCorpus(ts.T(), historyCorpusHeartbeatFactory, recipes...)
	if ts.historyCorpus != nil {
		ts.historyCorpus.activate(ts.T())
	}
}

func exportHistory(t *testing.T, recipe string) {
	declareHistoryCorpus(t, recipe)
}
