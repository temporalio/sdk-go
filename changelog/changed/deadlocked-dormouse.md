Under the `FailWorkflow` policy, a deadlock timeout (TMPRL1101) now fails the workflow without sending back any other commands. Queries on the task fail without running their handlers.
