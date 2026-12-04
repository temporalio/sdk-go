RPC metrics now include `worker_commands=true` for worker-command polls and replies and `false` for other RPCs. Command poll metrics omit the per-worker control queue, reducing cardinality.
