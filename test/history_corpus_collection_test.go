package test_test

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// A receipt distinguishes a completed nonproducing invocation from missing capture plumbing.
// It is local evidence, not a publication manifest or a permanent test exclusion.
type historyCorpusCollection struct {
	TestID               string `json:"test_id"`
	SourceRevision       string `json:"source_revision"`
	FactoryRevision      string `json:"factory_revision"`
	SDKVersion           string `json:"sdk_version"`
	Starts               int    `json:"starts"`
	Schedules            int    `json:"schedules"`
	ScheduleActions      int    `json:"schedule_actions"`
	Executions           int    `json:"executions"`
	WithoutCompletedTask int    `json:"without_completed_task"`
	Histories            int    `json:"histories"`
}

func historyCorpusWriteCollection(dir string, receipt historyCorpusCollection) error {
	dir = filepath.Join(dir, "collection")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "invocation-*.json")
	if err != nil {
		return err
	}
	encodeErr := json.NewEncoder(file).Encode(receipt)
	closeErr := file.Close()
	if encodeErr != nil {
		return encodeErr
	}
	return closeErr
}
