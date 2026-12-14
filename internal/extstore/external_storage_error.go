package extstore

// ExternalStorageError is a failure to store, retrieve, or decode an externally
// stored payload. Workers report a task that fails with one as failed because
// of external storage, and its type name is the reported failure's type.
type ExternalStorageError struct {
	err error
}

func (e *ExternalStorageError) Error() string { return e.err.Error() }

func (e *ExternalStorageError) Unwrap() error { return e.err }
