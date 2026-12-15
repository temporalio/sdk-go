After detecting a workflow deadlock, the dispatcher waits for the timed-out coroutine to exit before running other workflow coroutines' deferred functions.
