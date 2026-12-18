package internal

import (
	"fmt"
	"time"

	activitypb "go.temporal.io/api/activity/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

// HandoffOptions configures the worker-submission and external-completion phases of an activity.
//
// The server clamps handoff timeouts to the activity's StartToCloseTimeout and
// ScheduleToCloseTimeout.
//
// Exposed as: [go.temporal.io/sdk/temporal.HandoffOptions]
type HandoffOptions struct {
	// StartToHandoffTimeout limits each worker delivery until the server accepts handoff.
	// Zero disables this timeout.
	StartToHandoffTimeout time.Duration
	// HandoffToCloseTimeout limits external completion after the server accepts handoff.
	// Zero disables this timeout.
	HandoffToCloseTimeout time.Duration
	// HeartbeatTimeout is the pre-handoff heartbeat timeout. Zero disables it,
	// independently of the activity's post-handoff heartbeat timeout.
	HeartbeatTimeout time.Duration
	// RetryPolicy applies to pre-handoff failures and heartbeat or StartToHandoff
	// timeouts. Nil uses an independent server default, not the activity retry policy.
	RetryPolicy *RetryPolicy
}

func (o *HandoffOptions) validate() error {
	if o == nil {
		return nil
	}
	for _, field := range []struct {
		name  string
		value time.Duration
	}{
		{"StartToHandoffTimeout", o.StartToHandoffTimeout},
		{"HandoffToCloseTimeout", o.HandoffToCloseTimeout},
		{"HeartbeatTimeout", o.HeartbeatTimeout},
	} {
		if field.value < 0 {
			return fmt.Errorf("negative HandoffOptions.%s", field.name)
		}
	}
	return nil
}

func handoffOptionsToProto(options *HandoffOptions) *activitypb.HandoffOptions {
	if options == nil {
		return nil
	}
	result := &activitypb.HandoffOptions{RetryPolicy: ConvertToPBRetryPolicy(options.RetryPolicy)}
	if options.StartToHandoffTimeout != 0 {
		result.StartToHandoffTimeout = durationpb.New(options.StartToHandoffTimeout)
	}
	if options.HandoffToCloseTimeout != 0 {
		result.HandoffToCloseTimeout = durationpb.New(options.HandoffToCloseTimeout)
	}
	if options.HeartbeatTimeout != 0 {
		result.HeartbeatTimeout = durationpb.New(options.HeartbeatTimeout)
	}
	return result
}

func handoffOptionsFromProto(options *activitypb.HandoffOptions) *HandoffOptions {
	if options == nil {
		return nil
	}
	return &HandoffOptions{
		StartToHandoffTimeout: options.GetStartToHandoffTimeout().AsDuration(),
		HandoffToCloseTimeout: options.GetHandoffToCloseTimeout().AsDuration(),
		HeartbeatTimeout:      options.GetHeartbeatTimeout().AsDuration(),
		RetryPolicy:           convertFromPBRetryPolicy(options.GetRetryPolicy()),
	}
}
