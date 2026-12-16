Fixed a data race when a workflow goroutine used a replay-aware SDK call, logger, or metrics handler while the worker discarded its state after a deadlock timeout.
