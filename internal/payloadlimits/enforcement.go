package payloadlimits

import (
	"context"
	"errors"
	"sync/atomic"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// PayloadsTooLarge is how a worker sees a request rejected for exceeding the payload error limits.
// Its type name becomes the type of the task failure that replaces the request, so it is kept stable.
type PayloadsTooLarge struct {
	violation *Violation
}

func (e PayloadsTooLarge) Error() string {
	return e.violation.Error()
}

// NewError returns the error a request rejected for violation v fails with.
func NewError(v *Violation) error {
	return PayloadsTooLarge{violation: v}
}

// IsError reports whether err is a request rejected for exceeding the payload error limits.
func IsError(err error) bool {
	return errors.As(err, new(PayloadsTooLarge))
}

// LogTags returns the log tags describing err when it is a request rejected for exceeding the
// payload error limits.
func LogTags(err error) []any {
	var e PayloadsTooLarge
	if !errors.As(err, &e) {
		return nil
	}
	return logTags(e.violation)
}

// conn sends requests with the payload limits that Interceptor checks them against. Each client and
// worker sends through its own, since the warning thresholds and logger are per client and only
// workers enforce the namespace's error limits.
type conn struct {
	grpc.ClientConnInterface
	warningLimits Limits
	// errorLimits is nil for clients, which only warn. A worker stores the namespace's limits once it
	// has described the namespace.
	errorLimits *atomic.Pointer[Limits]
	logger      log.Logger
}

var _ grpc.ClientConnInterface = (*conn)(nil)

// NewConn wraps cc, which must have Interceptor installed, so that requests sent through it are
// validated: violations of the warning thresholds in warningLimits are logged, and violations of the
// error thresholds in errorLimits fail the request without sending it.
func NewConn(
	cc grpc.ClientConnInterface,
	warningLimits Limits,
	errorLimits *atomic.Pointer[Limits],
	logger log.Logger,
) grpc.ClientConnInterface {
	return &conn{
		ClientConnInterface: cc,
		warningLimits:       warningLimits,
		errorLimits:         errorLimits,
		logger:              logger,
	}
}

func (c *conn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	limits := Limits{BlobWarn: c.warningLimits.BlobWarn, MemoWarn: c.warningLimits.MemoWarn}
	if c.errorLimits != nil {
		if errorLimits := c.errorLimits.Load(); errorLimits != nil {
			limits.BlobError = errorLimits.BlobError
			limits.MemoError = errorLimits.MemoError
		}
	}
	call := &callState{limits: limits, logger: c.logger}
	err := c.ClientConnInterface.Invoke(context.WithValue(ctx, callStateKey{}, call), method, args, reply, opts...)
	if err != nil {
		if violation := call.violation.Load(); violation != nil {
			return PayloadsTooLarge{violation: violation}
		}
	}
	return err
}

type callStateKey struct{}

// callState carries a call's limits from conn to Interceptor, and the violation back. The violation
// can't be returned as an error, because the interceptors in between may replace the error.
type callState struct {
	limits Limits
	logger log.Logger
	// attempted is set by the first attempt, so that retries don't repeat its warnings.
	attempted atomic.Bool
	// violation is why the latest attempt was rejected, or nil if it was sent.
	violation atomic.Pointer[Violation]
}

// Interceptor validates requests sent through a NewConn connection. It must be the innermost
// interceptor, so that it measures the request as the other interceptors leave it.
func Interceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	call, _ := ctx.Value(callStateKey{}).(*callState)
	msg, ok := req.(proto.Message)
	if call == nil || !ok {
		return invoker(ctx, method, req, reply, cc, opts...)
	}

	failOversizedQueryResults(msg, call.limits.BlobError)
	logger := call.logger
	if call.attempted.Swap(true) {
		logger = nil
	}
	var violation *Violation
	if err := Validate(msg, call.limits, logger); errors.As(err, &violation) {
		call.violation.Store(violation)
		// The retry interceptor doesn't retry this code.
		return status.Error(codes.InvalidArgument, violation.Error())
	}
	call.violation.Store(nil)
	return invoker(ctx, method, req, reply, cc, opts...)
}

// failOversizedQueryResults replaces each query answer over limit with a failed query result, so an
// oversized answer is not sent.
func failOversizedQueryResults(msg proto.Message, limit int64) {
	if limit <= 0 {
		return
	}
	message := (&Violation{Class: LimitClassBlob, Severity: SeverityError}).Error()
	switch m := msg.(type) {
	case *workflowservice.RespondQueryTaskCompletedRequest:
		if int64(proto.Size(m.GetQueryResult())) > limit {
			m.QueryResult = nil
			m.ErrorMessage = message
			m.CompletedType = enumspb.QUERY_RESULT_TYPE_FAILED
		}
	case *workflowservice.RespondWorkflowTaskCompletedRequest:
		for _, result := range m.GetQueryResults() {
			if int64(proto.Size(result.GetAnswer())) > limit {
				result.Answer = nil
				result.ErrorMessage = message
				result.ResultType = enumspb.QUERY_RESULT_TYPE_FAILED
			}
		}
	}
}
