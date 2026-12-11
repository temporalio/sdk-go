Fixed a race when a workflow goroutine created another coroutine after the deadlock detector fired. Dispatcher shutdown also releases pending high-priority coroutines.
