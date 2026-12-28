Workflow Task heartbeats for Local Activities are now timed from when the Worker starts handling the task, including the time spent downloading externally stored payloads, so a slow download no longer delays the heartbeat past the Workflow Task timeout.
A Workflow Task that fails after a Local Activity heartbeat is now reported against the current task rather than the one before the heartbeat.
