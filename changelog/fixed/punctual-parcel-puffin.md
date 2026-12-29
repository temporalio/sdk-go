Time spent downloading externally stored payloads now counts toward the Workflow Task heartbeat deadline for Local Activities, which is measured from when the Worker starts handling the task. Previously the deadline was measured from after the download.
A Workflow Task that fails after a Local Activity heartbeat is now reported against the current task rather than the one before the heartbeat.
