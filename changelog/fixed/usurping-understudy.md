The workflow test environment now honors `WORKFLOW_ID_REUSE_POLICY_TERMINATE_IF_RUNNING` when a child workflow reuses the ID of a running child started by a different parent, instead of failing with an already started error.
The workflow test environment no longer reruns a terminated child workflow on its cron schedule, including one terminated by its parent close policy.
