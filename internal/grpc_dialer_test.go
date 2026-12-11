package internal

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/errordetails/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/internal/common/metrics"
	"go.temporal.io/sdk/internal/common/retry"
	grpcerrdetails "google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestErrorWrapper_SimpleError(t *testing.T) {
	require := require.New(t)

	svcerr := errorInterceptor(t.Context(), "method", "request", "reply", nil,
		func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
			return status.Error(codes.NotFound, "Something not found")
		})

	require.IsType(&serviceerror.NotFound{}, svcerr)
	require.Equal("Something not found", svcerr.Error())
}

func TestErrorWrapper_ErrorWithFailure(t *testing.T) {
	require := require.New(t)

	svcerr := errorInterceptor(t.Context(), "method", "request", "reply", nil,
		func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
			st, _ := status.New(codes.AlreadyExists, "Something started").WithDetails(&errordetails.WorkflowExecutionAlreadyStartedFailure{
				StartRequestId: "srId",
				RunId:          "rId",
			})

			return st.Err()
		})

	require.IsType(&serviceerror.WorkflowExecutionAlreadyStarted{}, svcerr)
	require.Equal("Something started", svcerr.Error())
	weasErr := svcerr.(*serviceerror.WorkflowExecutionAlreadyStarted)
	require.Equal("rId", weasErr.RunId)
	require.Equal("srId", weasErr.StartRequestId)
}

type authHeadersProvider struct {
	token string
	err   error
}

func (a authHeadersProvider) GetHeaders(context.Context) (map[string]string, error) {
	if a.err != nil {
		return nil, a.err
	}
	headers := make(map[string]string)
	headers["authorization"] = a.token
	return headers, nil
}

func TestHeadersProvider_PopulateAuthToken(t *testing.T) {
	require.NoError(t, headersProviderInterceptor(authHeadersProvider{token: "test-auth-token"})(t.Context(), "method", "request", "reply", nil,
		func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
			md, ok := metadata.FromOutgoingContext(ctx)
			if !ok {
				return errors.New("unable to get outgoing context metadata")
			}
			require.Equal(t, 1, len(md.Get("authorization")))
			if md.Get("authorization")[0] != "test-auth-token" {
				return errors.New("auth token hasn't been set")
			}
			return nil
		}))
}

func TestHeadersProvider_Error(t *testing.T) {
	require.Error(t, headersProviderInterceptor(authHeadersProvider{err: errors.New("failed to populate headers")})(t.Context(), "method", "request", "reply", nil,
		func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
			return nil
		}))
}

func TestHeadersProvider_NotIncludedWhenNil(t *testing.T) {
	interceptors := requiredInterceptors(&ClientOptions{}, nil)
	require.Equal(t, 7, len(interceptors))
}

func TestHeadersProvider_IncludedWithHeadersProvider(t *testing.T) {
	opts := &ClientOptions{HeadersProvider: authHeadersProvider{token: "test-auth-token"}}
	interceptors := requiredInterceptors(opts, nil)
	require.Equal(t, 8, len(interceptors))
}

func TestMissingGetServerInfo(t *testing.T) {
	// Make a gRPC server that responds like an older server missing GetSystemInfo.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, _ grpc.ServerStream) error {
		return status.Error(codes.Unimplemented, "unknown method GetSystemInfo")
	}))
	defer srv.Stop()
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Fatal(err)
		}
	}()

	// Wait until it is responding with a 404
	var lastErr error
	for range 20 {
		lastErr = nil
		conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			lastErr = err
		} else {
			_, err := workflowservice.NewWorkflowServiceClient(conn).GetSystemInfo(
				t.Context(),
				&workflowservice.GetSystemInfoRequest{},
			)
			_ = conn.Close()
			if status.Code(err) != codes.Unimplemented {
				lastErr = fmt.Errorf("expected unimplemented, got: %w", err)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(t, lastErr)

	// Create a new client and confirm client has empty capabilities set
	client, err := DialClient(t.Context(), ClientOptions{HostPort: l.Addr().String()})
	require.NoError(t, err)
	workflowClient := client.(*WorkflowClient)
	require.True(t, proto.Equal(&workflowservice.GetSystemInfoResponse_Capabilities{}, workflowClient.capabilities))
}

func TestInternalErrorRetry(t *testing.T) {
	// Build a common retry policy that will retry 2 times (so 3 attempts total)
	retryConfig := retry.NewGrpcRetryConfig(10 * time.Nanosecond)
	retryConfig.SetMaximumAttempts(3)
	ctx := context.WithValue(t.Context(), retry.ConfigKey, retryConfig)

	// Start a server that wants you to retry internal errors (the default)
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()

	// Set it to return an internal error on signal workflow
	srv.signalWorkflowExecutionResponseError = status.Error(codes.Internal, "oh no, an internal error")

	// Create client and make call
	client, err := DialClient(t.Context(), ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer client.Close()
	_, err = client.WorkflowService().SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{})
	// Confirm it made 3 calls
	_, isInternalError := err.(*serviceerror.Internal)
	require.True(t, isInternalError)
	require.Equal(t, 3, srv.signalWorkflowInvokeCount())

	// Now make a server that does not retry internal errors
	srv, err = startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	srv.getSystemInfoResponse.Capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{
		InternalErrorDifferentiation: true,
	}

	// Set it to return an internal error on signal workflow
	srv.signalWorkflowExecutionResponseError = status.Error(codes.Internal, "oh no, an internal error")

	// Create client and make call
	client, err = DialClient(t.Context(), ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer client.Close()
	_, err = client.WorkflowService().SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{})
	// Confirm it only made 1 call because it doesn't retry internal
	_, isInternalError = err.(*serviceerror.Internal)
	require.True(t, isInternalError)
	require.Equal(t, 1, srv.signalWorkflowInvokeCount())
}

func TestResourceExhaustedRetryInfoDelayFloor(t *testing.T) {
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	srv.signalWorkflowExecutionInvocationTimes = make(chan time.Time, 2)

	responseStatus, err := status.New(codes.ResourceExhausted, "namespace rate limited").WithDetails(
		&errordetails.ResourceExhaustedFailure{
			Cause: enums.RESOURCE_EXHAUSTED_CAUSE_RPS_LIMIT,
			Scope: enums.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE,
		},
		&grpcerrdetails.RetryInfo{RetryDelay: durationpb.New(100 * time.Millisecond)},
	)
	require.NoError(t, err)
	srv.signalWorkflowExecutionResponseError = responseStatus.Err()

	client, err := DialClient(t.Context(), ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer client.Close()

	retryConfig := retry.NewGrpcRetryConfig(time.Millisecond)
	retryConfig.SetBackoffCoefficient(1)
	retryConfig.SetMaximumInterval(time.Millisecond)
	retryConfig.SetMaximumAttempts(2)
	retryConfig.SetJitter(0)
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), retry.ConfigKey, retryConfig), 5*time.Second)
	defer cancel()
	_, err = client.WorkflowService().SignalWorkflowExecution(ctx, &workflowservice.SignalWorkflowExecutionRequest{})
	require.Error(t, err)
	require.Equal(t, 2, srv.signalWorkflowInvokeCount())

	firstAttempt := <-srv.signalWorkflowExecutionInvocationTimes
	secondAttempt := <-srv.signalWorkflowExecutionInvocationTimes
	require.GreaterOrEqual(t, secondAttempt.Sub(firstAttempt), 100*time.Millisecond)
	var resourceExhausted *serviceerror.ResourceExhausted
	require.ErrorAs(t, err, &resourceExhausted)
	require.Equal(t, enums.RESOURCE_EXHAUSTED_CAUSE_RPS_LIMIT, resourceExhausted.Cause)
	require.Equal(t, enums.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE, resourceExhausted.Scope)

	gotDetails := serviceerror.ToStatus(err).Details()
	require.Len(t, gotDetails, 2)
	require.IsType(t, &errordetails.ResourceExhaustedFailure{}, gotDetails[0])
	require.IsType(t, &grpcerrdetails.RetryInfo{}, gotDetails[1])
}

func TestInternalErrorRetryFromExistingClient(t *testing.T) {
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	srv.getSystemInfoResponse.Capabilities = &workflowservice.GetSystemInfoResponse_Capabilities{
		InternalErrorDifferentiation: true,
	}

	client, err := DialClient(t.Context(), ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer client.Close()
	require.True(t, client.(*WorkflowClient).excludeInternalFromRetry.Load())

	// A client sharing the connection must share the capability-derived flag too,
	// otherwise e.g. activity heartbeats on its workers treat Internal as retryable.
	fromExisting, err := NewClientFromExisting(t.Context(), client, ClientOptions{Namespace: "other"})
	require.NoError(t, err)
	defer fromExisting.Close()
	require.True(t, fromExisting.(*WorkflowClient).excludeInternalFromRetry.Load())
}

func TestEagerAndLazyClient(t *testing.T) {
	// Start a server that always returns an error on get system info
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	srv.getSystemInfoResponseError = fmt.Errorf("some server failure")

	// Confirm eager dial fails
	_, err = DialClient(t.Context(), ClientOptions{HostPort: srv.addr})
	require.EqualError(t, err, "failed reaching server: some server failure")

	// Confirm lazy dial succeeds but fails signal workflow
	c, err := NewLazyClient(ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer c.Close()
	err = c.SignalWorkflow(t.Context(), "workflow1", "", "my-signal", nil)
	require.EqualError(t, err, "failed reaching server: some server failure")

	// But if we call again without a sys info response error, it will succeed
	srv.getSystemInfoResponseError = nil
	err = c.SignalWorkflow(t.Context(), "workflow1", "", "my-signal", nil)
	require.NoError(t, err)
	// Verify version headers are set
	require.Equal(
		t,
		[]string{SDKVersion},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, clientVersionHeaderName),
	)
	require.Equal(
		t,
		[]string{clientNameHeaderValue},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, clientNameHeaderName),
	)

	// Now that there's no sys info response error, eager should succeed
	c, err = DialClient(t.Context(), ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer c.Close()
	// Verify version headers are set
	require.Equal(
		t,
		[]string{SDKVersion},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, clientVersionHeaderName),
	)
	require.Equal(
		t,
		[]string{clientNameHeaderValue},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, clientNameHeaderName),
	)

	// And even if it starts erroring, the success was memoized so calls succeed
	srv.getSystemInfoResponseError = fmt.Errorf("some server failure")
	err = c.SignalWorkflow(t.Context(), "workflow1", "", "my-signal", nil)
	require.NoError(t, err)
}

func TestCheckHealth(t *testing.T) {
	// Start a gRPC server and lazy client
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	c, err := NewLazyClient(ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer c.Close()

	// Confirm fail if can't init
	srv.getSystemInfoResponseError = fmt.Errorf("some server failure")
	_, err = c.CheckHealth(t.Context(), nil)
	require.EqualError(t, err, "failed reaching server: some server failure")

	// Now if it can init, but health not registered
	srv.getSystemInfoResponseError = nil
	_, err = c.CheckHealth(t.Context(), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "health check error")

	// Now register the service but set it as bad
	srv.healthServer.SetServingStatus("temporal.api.workflowservice.v1.WorkflowService",
		grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	_, err = c.CheckHealth(t.Context(), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "NOT_SERVING")

	// Now set as serving and succeed
	srv.healthServer.SetServingStatus("temporal.api.workflowservice.v1.WorkflowService",
		grpc_health_v1.HealthCheckResponse_SERVING)
	_, err = c.CheckHealth(t.Context(), nil)
	require.NoError(t, err)
}

func TestDialOptions(t *testing.T) {
	// Start an unimplemented gRPC server
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()

	// Connect with unary outer and unary inner interceptors
	var trace []string
	tracer := func(name string) grpc.UnaryClientInterceptor {
		return func(
			ctx context.Context,
			method string,
			req any,
			reply any,
			cc *grpc.ClientConn,
			invoker grpc.UnaryInvoker,
			opts ...grpc.CallOption,
		) error {
			if strings.HasSuffix(method, "/SignalWorkflowExecution") {
				trace = append(trace, "begin "+name)
				defer func() { trace = append(trace, "end "+name) }()
			}
			return invoker(ctx, method, req, reply, cc, opts...)
		}
	}
	client, err := DialClient(t.Context(), ClientOptions{
		HostPort: srv.addr,
		ConnectionOptions: ConnectionOptions{
			DialOptions: []grpc.DialOption{
				grpc.WithUnaryInterceptor(tracer("outer")),
				grpc.WithChainUnaryInterceptor(tracer("inner1"), tracer("inner2")),
			},
		},
	})
	require.NoError(t, err)
	defer client.Close()

	// Make call we know will error (ignore error)
	_, _ = client.WorkflowService().SignalWorkflowExecution(t.Context(),
		&workflowservice.SignalWorkflowExecutionRequest{})

	// Confirm trace
	expected := []string{"begin outer", "begin inner1", "begin inner2", "end inner2", "end inner1", "end outer"}
	require.Equal(t, expected, trace)
}

func TestGrpcCompression(t *testing.T) {
	for _, tc := range []struct {
		name              string
		connectionOptions ConnectionOptions
		wantCompression   string
	}{
		{
			name:            "default",
			wantCompression: "gzip",
		},
		{
			name: "explicit gzip",
			connectionOptions: ConnectionOptions{
				GrpcCompression: &GrpcCompressionGzip{},
			},
			wantCompression: "gzip",
		},
		{
			name: "none",
			connectionOptions: ConnectionOptions{
				GrpcCompression: &GrpcCompressionNone{},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := startTestGRPCServer()
			require.NoError(t, err)
			defer srv.Stop()

			client, err := DialClient(t.Context(), ClientOptions{
				HostPort:          srv.addr,
				ConnectionOptions: tc.connectionOptions,
			})
			require.NoError(t, err)
			defer client.Close()

			_, err = client.WorkflowService().SignalWorkflowExecution(t.Context(),
				&workflowservice.SignalWorkflowExecutionRequest{
					Namespace:  "test-namespace",
					SignalName: strings.Repeat("test-signal", 100),
				},
			)
			require.NoError(t, err)

			require.Equal(t,
				tc.wantCompression,
				srv.statsHandler.compressionForMethod(
					"/"+workflowservice.WorkflowService_ServiceDesc.ServiceName+"/SignalWorkflowExecution",
				),
			)
		})
	}
}

func TestGrpcCompressionDowngradesUnsupportedMethod(t *testing.T) {
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	srv.rejectGzipGetSystemInfo = true
	srv.statsHandler.reset()

	client, err := DialClient(t.Context(), ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer client.Close()

	getSystemInfoMethod := workflowServiceMethod("GetSystemInfo")
	getSystemInfoHistory := srv.statsHandler.compressionHistoryForMethod(getSystemInfoMethod)
	require.Len(t, getSystemInfoHistory, 2)
	require.Equal(t, grpcgzip.Name, getSystemInfoHistory[0])
	require.NotEqual(t, grpcgzip.Name, getSystemInfoHistory[1])

	_, err = client.WorkflowService().GetSystemInfo(t.Context(), &workflowservice.GetSystemInfoRequest{})
	require.NoError(t, err)
	getSystemInfoHistory = srv.statsHandler.compressionHistoryForMethod(getSystemInfoMethod)
	require.Len(t, getSystemInfoHistory, 3)
	require.Equal(t, 1, countCompression(getSystemInfoHistory, grpcgzip.Name))
	require.NotEqual(t, grpcgzip.Name, getSystemInfoHistory[2])

	_, err = client.WorkflowService().SignalWorkflowExecution(t.Context(),
		&workflowservice.SignalWorkflowExecutionRequest{
			Namespace:  "test-namespace",
			SignalName: strings.Repeat("test-signal", 100),
		},
	)
	require.NoError(t, err)
	require.Equal(t,
		grpcgzip.Name,
		srv.statsHandler.compressionForMethod(workflowServiceMethod("SignalWorkflowExecution")),
	)
}

func TestGrpcCompressionNoneDoesNotInstallDowngrade(t *testing.T) {
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	srv.rejectGzipGetSystemInfo = true
	srv.statsHandler.reset()

	client, err := DialClient(t.Context(), ClientOptions{
		HostPort: srv.addr,
		ConnectionOptions: ConnectionOptions{
			GrpcCompression: &GrpcCompressionNone{},
		},
	})
	require.NoError(t, err)
	defer client.Close()

	getSystemInfoHistory := srv.statsHandler.compressionHistoryForMethod(workflowServiceMethod("GetSystemInfo"))
	require.Len(t, getSystemInfoHistory, 1)
	require.NotEqual(t, grpcgzip.Name, getSystemInfoHistory[0])
}

func TestGrpcCompressionDoesNotDowngradeGenericUnimplemented(t *testing.T) {
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	srv.getSystemInfoResponseError = status.Error(codes.Unimplemented, "gzip feature is not implemented")
	srv.statsHandler.reset()

	client, err := NewLazyClient(ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer client.Close()

	_, err = client.WorkflowService().GetSystemInfo(t.Context(), &workflowservice.GetSystemInfoRequest{})
	require.Error(t, err)

	getSystemInfoHistory := srv.statsHandler.compressionHistoryForMethod(workflowServiceMethod("GetSystemInfo"))
	require.Len(t, getSystemInfoHistory, 1)
	require.Equal(t, grpcgzip.Name, getSystemInfoHistory[0])
}

func TestCustomResolver(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Create two gRPC servers
	s1, err := startTestGRPCServer()
	require.NoError(t, err)
	defer s1.Stop()
	s2, err := startTestGRPCServer()
	require.NoError(t, err)
	defer s2.Stop()

	// Register resolver for both IPs and create client using it
	scheme := "test-resolve-" + uuid.NewString()
	builder := manual.NewBuilderWithScheme(scheme)
	builder.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: s1.addr}, {Addr: s2.addr}}})
	resolver.Register(builder)
	client, err := DialClient(t.Context(), ClientOptions{HostPort: scheme + ":///whatever"})
	require.NoError(t, err)
	defer client.Close()

	// Round-robin appears to apply to transport _connections_ rather than just
	// addresses. As such we spin here until we have round-tripped an RPC to
	// both servers to guarantee that connections to both have been established.
	// This test can fail spuriously without this section as the calls to
	// SignalWorkflow below will race with grpc-go's connection establishment.
	// This technique is consistent with the approach used in the grpc-go
	// codebase itself:
	// https://github.com/grpc/grpc-go/blob/bd7076973b45b81e37a45eb761efb789e2001618/balancer/roundrobin/roundrobin_test.go#L196-L212
	connected := map[net.Addr]struct{}{}
	req := workflowservice.SignalWorkflowExecutionRequest{
		WorkflowExecution: &common.WorkflowExecution{WorkflowId: "workflowid", RunId: "runid"},
		SignalName:        "signal",
		Namespace:         DefaultNamespace,
		Identity:          t.Name(),
	}
	var peerOut peer.Peer
	for len(connected) < 2 {
		req.RequestId = uuid.NewString()
		_, err := client.WorkflowService().SignalWorkflowExecution(t.Context(), &req, grpc.Peer(&peerOut))
		if err == nil {
			connected[peerOut.Addr] = struct{}{}
		}
	}

	// reset invocation counts to initial state
	s1.resetSignalWorkflowInvokeCount()
	s2.resetSignalWorkflowInvokeCount()

	// Confirm round robin'd
	require.NoError(t, client.SignalWorkflow(ctx, "workflowid", "runid", "signalname", nil))
	require.NoError(t, client.SignalWorkflow(ctx, "workflowid", "runid", "signalname", nil))
	require.Equal(t, 1, s1.signalWorkflowInvokeCount())
	require.Equal(t, 1, s2.signalWorkflowInvokeCount())
	require.NoError(t, client.SignalWorkflow(ctx, "workflowid", "runid", "signalname", nil))
	require.NoError(t, client.SignalWorkflow(ctx, "workflowid", "runid", "signalname", nil))
	require.Equal(t, 2, s1.signalWorkflowInvokeCount())
	require.Equal(t, 2, s2.signalWorkflowInvokeCount())

	// Now shutdown the first one and confirm second now receives requests
	s1.Stop()
	require.NoError(t, client.SignalWorkflow(ctx, "workflowid", "runid", "signalname", nil))
	require.Equal(t, 2, s1.signalWorkflowInvokeCount())
	require.Equal(t, 3, s2.signalWorkflowInvokeCount())
	require.NoError(t, client.SignalWorkflow(ctx, "workflowid", "runid", "signalname", nil))
	require.Equal(t, 2, s1.signalWorkflowInvokeCount())
	require.Equal(t, 4, s2.signalWorkflowInvokeCount())
}

func TestResourceExhaustedCause(t *testing.T) {
	// Start gRPC server
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()
	handler := metrics.NewCapturingHandler()

	// Attempt dial with a resource exhausted cause
	s, _ := status.New(codes.ResourceExhausted, "some resource exhausted").WithDetails(&errordetails.ResourceExhaustedFailure{
		Cause: enums.RESOURCE_EXHAUSTED_CAUSE_CONCURRENT_LIMIT,
	})
	srv.getSystemInfoResponseError = s.Err()
	_, err = DialClient(t.Context(), ClientOptions{HostPort: srv.addr, MetricsHandler: handler})
	require.Error(t, err)

	// Attempt dial with a cause-less resource exhausted
	srv.getSystemInfoResponseError = status.New(codes.ResourceExhausted, "some resource exhausted").Err()
	_, err = DialClient(t.Context(), ClientOptions{HostPort: srv.addr, MetricsHandler: handler})
	require.Error(t, err)

	// Make sure we have 1 metric with cause and 1 without
	var foundWithCause, foundWithoutCause bool
	for _, counter := range handler.Counters() {
		t.Logf("%+v", counter)
		if counter.Tags["operation"] == "GetSystemInfo" && counter.Tags["cause"] == "ConcurrentLimit" {
			foundWithCause = true
		} else if counter.Tags["operation"] == "GetSystemInfo" && counter.Tags["cause"] == "Unspecified" {
			foundWithoutCause = true
		}
	}
	assert.True(t, foundWithCause)
	assert.True(t, foundWithoutCause)
}

func TestCredentialsAPIKey(t *testing.T) {
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()

	// Fixed string
	client, err := DialClient(t.Context(), ClientOptions{
		HostPort:    srv.addr,
		Credentials: NewAPIKeyStaticCredentials("my-api-key"),
		ConnectionOptions: ConnectionOptions{
			TLSDisabled: true, // Test server doesn't use TLS
		},
	})
	require.NoError(t, err)
	defer client.Close()
	require.Equal(
		t,
		[]string{"Bearer my-api-key"},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, "Authorization"),
	)
	// Verify version headers are set
	require.Equal(
		t,
		[]string{SDKVersion},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, clientVersionHeaderName),
	)
	require.Equal(
		t,
		[]string{clientNameHeaderValue},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, clientNameHeaderName),
	)

	// Overwrite via context
	_, err = client.WorkflowService().GetSystemInfo(
		metadata.AppendToOutgoingContext(t.Context(), "authorization", "overridden value"),
		&workflowservice.GetSystemInfoRequest{},
	)
	require.NoError(t, err)
	require.Equal(
		t,
		[]string{"overridden value"},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, "Authorization"),
	)

	// Callback
	client, err = DialClient(t.Context(), ClientOptions{
		HostPort: srv.addr,
		Credentials: NewAPIKeyDynamicCredentials(func(ctx context.Context) (string, error) {
			return "my-callback-api-key", nil
		}),
		ConnectionOptions: ConnectionOptions{
			TLSDisabled: true,
		},
	})
	require.NoError(t, err)
	defer client.Close()
	require.Equal(
		t,
		[]string{"Bearer my-callback-api-key"},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, "Authorization"),
	)

	// Verify version headers are set
	require.Equal(
		t,
		[]string{SDKVersion},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, clientVersionHeaderName),
	)
	require.Equal(
		t,
		[]string{clientNameHeaderValue},
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, clientNameHeaderName),
	)
}

func TestExistingContextMetadataJoinedWithSDKHeaders(t *testing.T) {
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()

	client, err := DialClient(t.Context(), ClientOptions{HostPort: srv.addr})
	require.NoError(t, err)
	defer client.Close()

	// Create a context with existing metadata
	ctxWithMD := metadata.NewOutgoingContext(
		t.Context(),
		metadata.New(map[string]string{"custom-header": "custom-value"}),
	)

	// Make a call with the context
	err = client.SignalWorkflow(ctxWithMD, "workflow1", "", "my-signal", nil)
	require.NoError(t, err)

	// Verify custom header is preserved
	require.Equal(t,
		[]string{"custom-value"},
		metadata.ValueFromIncomingContext(srv.lastSignalWorkflowExecutionContext, "custom-header"),
	)
	// Verify SDK headers are also present
	require.Equal(t,
		[]string{SDKVersion},
		metadata.ValueFromIncomingContext(srv.lastSignalWorkflowExecutionContext, clientVersionHeaderName),
	)
	require.Equal(t,
		[]string{clientNameHeaderValue},
		metadata.ValueFromIncomingContext(srv.lastSignalWorkflowExecutionContext, clientNameHeaderName),
	)
}

func TestTemporalHeaderInterceptor(t *testing.T) {
	srv, err := startTestGRPCServer()
	require.NoError(t, err)
	defer srv.Stop()

	// Fixed string
	client, err := DialClient(t.Context(), ClientOptions{
		Namespace: "test-namespace",
		HostPort:  srv.addr,
	})
	require.NoError(t, err)
	defer client.Close()
	// Verify namespace header is not set in the context
	require.Equal(
		t,
		[]string(nil),
		metadata.ValueFromIncomingContext(srv.getSystemInfoRequestContext, temporalNamespaceHeaderKey),
	)
	// Verify namespace header is set on a request that does have namespace on the request
	require.NoError(t, client.SignalWorkflow(t.Context(), "test-workflow-id", "runid", "signalname", nil))
	require.Equal(
		t,
		[]string{"test-namespace"},
		metadata.ValueFromIncomingContext(srv.lastSignalWorkflowExecutionContext, temporalNamespaceHeaderKey),
	)
	// Verify resource-id header is also set
	require.Equal(
		t,
		[]string{"workflow:test-workflow-id"},
		metadata.ValueFromIncomingContext(srv.lastSignalWorkflowExecutionContext, "temporal-resource-id"),
	)

	// A space is printable ASCII and must still be sent as the routing key.
	require.NoError(t, client.SignalWorkflow(t.Context(), "order 1", "runid", "signalname", nil))
	require.Equal(
		t,
		[]string{"workflow:order 1"},
		metadata.ValueFromIncomingContext(srv.lastSignalWorkflowExecutionContext, "temporal-resource-id"),
	)

	// Bytes outside 0x20-0x7E cannot ride in a gRPC header. The call still
	// reaches the server, with the namespace and without temporal-resource-id.
	before := srv.signalWorkflowInvokeCount()
	require.NoError(t, client.SignalWorkflow(t.Context(), "order-Bestätigung", "runid", "signalname", nil))
	require.Equal(t, before+1, srv.signalWorkflowInvokeCount())
	require.Equal(
		t,
		[]string{"test-namespace"},
		metadata.ValueFromIncomingContext(srv.lastSignalWorkflowExecutionContext, temporalNamespaceHeaderKey),
	)
	require.Equal(
		t,
		[]string(nil),
		metadata.ValueFromIncomingContext(srv.lastSignalWorkflowExecutionContext, "temporal-resource-id"),
	)
}

func TestCredentialsMTLS(t *testing.T) {
	// Just confirming option is set, not full end-to-end mTLS test

	// No TLS set
	var clientOptions ClientOptions
	creds := NewMTLSCredentials(tls.Certificate{Certificate: [][]byte{[]byte("somedata1")}})
	require.NoError(t, creds.applyToOptions(&clientOptions.ConnectionOptions))
	require.Equal(t, "somedata1", string(clientOptions.ConnectionOptions.TLS.Certificates[0].Certificate[0]))

	// TLS already set
	clientOptions = ClientOptions{}
	clientOptions.ConnectionOptions.TLS = &tls.Config{ServerName: "my-server-name"}
	creds = NewMTLSCredentials(tls.Certificate{Certificate: [][]byte{[]byte("somedata2")}})
	require.NoError(t, creds.applyToOptions(&clientOptions.ConnectionOptions))
	require.Equal(t, "my-server-name", clientOptions.ConnectionOptions.TLS.ServerName)
	require.Equal(t, "somedata2", string(clientOptions.ConnectionOptions.TLS.Certificates[0].Certificate[0]))

	// Fail with existing cert
	clientOptions = ClientOptions{}
	clientOptions.ConnectionOptions.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{[]byte("somedata3")}}},
	}
	creds = NewMTLSCredentials(tls.Certificate{Certificate: [][]byte{[]byte("somedata4")}})
	require.Error(t, creds.applyToOptions(&clientOptions.ConnectionOptions))
}

type testGRPCServer struct {
	workflowservice.UnimplementedWorkflowServiceServer
	*grpc.Server
	addr                                   string
	healthServer                           *health.Server
	statsHandler                           *compressionStatsHandler
	sigWfCount                             int32
	rejectGzipGetSystemInfo                bool
	getSystemInfoRequestContext            context.Context
	getSystemInfoResponse                  workflowservice.GetSystemInfoResponse
	getSystemInfoResponseError             error
	lastSignalWorkflowExecutionContext     context.Context
	signalWorkflowExecutionResponse        workflowservice.SignalWorkflowExecutionResponse
	signalWorkflowExecutionResponseError   error
	signalWorkflowExecutionInvocationTimes chan time.Time
}

func startTestGRPCServer() (*testGRPCServer, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	statsHandler := &compressionStatsHandler{}
	t := &testGRPCServer{
		Server:       grpc.NewServer(grpc.StatsHandler(statsHandler)),
		addr:         l.Addr().String(),
		healthServer: health.NewServer(),
		statsHandler: statsHandler,
	}
	workflowservice.RegisterWorkflowServiceServer(t.Server, t)
	grpc_health_v1.RegisterHealthServer(t.Server, t.healthServer)
	go func() {
		if err := t.Serve(l); err != nil {
			log.Fatal(err)
		}
	}()

	// Wait until get-system-info reports serving
	return t, t.waitUntilServing()
}

func (t *testGRPCServer) waitUntilServing() error {
	// Try 20 times, waiting 100ms between
	var lastErr error
	for range 20 {
		conn, err := grpc.NewClient(t.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			lastErr = err
		} else {
			_, err := workflowservice.NewWorkflowServiceClient(conn).GetSystemInfo(
				context.Background(),
				&workflowservice.GetSystemInfoRequest{},
			)
			_ = conn.Close()
			if err != nil {
				lastErr = err
			} else {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("failed waiting, last error: %w", lastErr)
}

func (t *testGRPCServer) GetSystemInfo(
	ctx context.Context,
	req *workflowservice.GetSystemInfoRequest,
) (*workflowservice.GetSystemInfoResponse, error) {
	t.getSystemInfoRequestContext = ctx
	if t.rejectGzipGetSystemInfo &&
		t.statsHandler.compressionForMethod(workflowServiceMethod("GetSystemInfo")) == grpcgzip.Name {
		return nil, status.Error(codes.Unimplemented, `grpc: Decompressor is not installed for grpc-encoding "gzip"`)
	}
	return &t.getSystemInfoResponse, t.getSystemInfoResponseError
}

func (t *testGRPCServer) SignalWorkflowExecution(
	ctx context.Context,
	_ *workflowservice.SignalWorkflowExecutionRequest,
) (*workflowservice.SignalWorkflowExecutionResponse, error) {
	atomic.AddInt32(&t.sigWfCount, 1)
	if t.signalWorkflowExecutionInvocationTimes != nil {
		t.signalWorkflowExecutionInvocationTimes <- time.Now()
	}
	t.lastSignalWorkflowExecutionContext = ctx
	return &t.signalWorkflowExecutionResponse, t.signalWorkflowExecutionResponseError
}

func (t *testGRPCServer) signalWorkflowInvokeCount() int {
	return int(atomic.LoadInt32(&t.sigWfCount))
}

func (t *testGRPCServer) resetSignalWorkflowInvokeCount() {
	atomic.StoreInt32(&t.sigWfCount, 0)
}

type compressionStatsHandler struct {
	mu                         sync.Mutex
	compressionByMethod        map[string]string
	compressionHistoryByMethod map[string][]string
}

func (h *compressionStatsHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (h *compressionStatsHandler) HandleRPC(_ context.Context, s stats.RPCStats) {
	inHeader, ok := s.(*stats.InHeader)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.compressionByMethod == nil {
		h.compressionByMethod = make(map[string]string)
	}
	if h.compressionHistoryByMethod == nil {
		h.compressionHistoryByMethod = make(map[string][]string)
	}
	h.compressionByMethod[inHeader.FullMethod] = inHeader.Compression
	h.compressionHistoryByMethod[inHeader.FullMethod] = append(
		h.compressionHistoryByMethod[inHeader.FullMethod],
		inHeader.Compression,
	)
}

func (h *compressionStatsHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (h *compressionStatsHandler) HandleConn(context.Context, stats.ConnStats) {}

func (h *compressionStatsHandler) compressionForMethod(method string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.compressionByMethod[method]
}

func (h *compressionStatsHandler) compressionHistoryForMethod(method string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.compressionHistoryByMethod[method]...)
}

func (h *compressionStatsHandler) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.compressionByMethod = nil
	h.compressionHistoryByMethod = nil
}

func workflowServiceMethod(method string) string {
	return "/" + workflowservice.WorkflowService_ServiceDesc.ServiceName + "/" + method
}

func countCompression(history []string, compression string) int {
	var count int
	for _, c := range history {
		if c == compression {
			count++
		}
	}
	return count
}
