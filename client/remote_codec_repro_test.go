package client_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

type remoteCodecReproServer struct {
	workflowservice.UnimplementedWorkflowServiceServer
	historyCalls atomic.Int32
}

func (s *remoteCodecReproServer) GetSystemInfo(
	context.Context,
	*workflowservice.GetSystemInfoRequest,
) (*workflowservice.GetSystemInfoResponse, error) {
	return &workflowservice.GetSystemInfoResponse{}, nil
}

func (s *remoteCodecReproServer) GetWorkflowExecutionHistory(
	context.Context,
	*workflowservice.GetWorkflowExecutionHistoryRequest,
) (*workflowservice.GetWorkflowExecutionHistoryResponse, error) {
	s.historyCalls.Add(1)
	return &workflowservice.GetWorkflowExecutionHistoryResponse{
		History: &historypb.History{
			Events: []*historypb.HistoryEvent{
				{
					EventId:   1,
					EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
					Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
						WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
							Input: &commonpb.Payloads{
								Payloads: []*commonpb.Payload{
									{
										Metadata: map[string][]byte{
											converter.MetadataEncoding: []byte("binary/encrypted"),
										},
										Data: []byte("ciphertext"),
									},
								},
							},
						},
					},
				},
			},
		},
	}, nil
}

func TestRemoteCodec401FailsFastWithoutRetryOrSwallowedError(t *testing.T) {
	const responseBody = "invalid codec token"

	var decodeCalls atomic.Int32
	codecServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/decode" {
			decodeCalls.Add(1)
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(responseBody))
	}))
	defer codecServer.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	svc := &remoteCodecReproServer{}
	workflowservice.RegisterWorkflowServiceServer(grpcServer, svc)
	t.Cleanup(grpcServer.Stop)
	go func() {
		if err := grpcServer.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	}()

	codecInterceptor, err := converter.NewPayloadCodecGRPCClientInterceptor(
		converter.PayloadCodecGRPCClientInterceptorOptions{
			Codecs: []converter.PayloadCodec{
				converter.NewRemotePayloadCodec(converter.RemotePayloadCodecOptions{
					Endpoint: codecServer.URL,
				}),
			},
		},
	)
	require.NoError(t, err)

	c, err := client.DialContext(t.Context(), client.Options{
		HostPort: listener.Addr().String(),
		ConnectionOptions: client.ConnectionOptions{
			DialOptions: []grpc.DialOption{
				grpc.WithChainUnaryInterceptor(codecInterceptor),
			},
		},
	})
	require.NoError(t, err)
	defer c.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()

	start := time.Now()
	iter := c.GetWorkflowHistory(ctx, "workflow-id", "run-id", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	require.True(t, iter.HasNext())
	_, err = iter.Next()
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Equal(t, int32(1), decodeCalls.Load(), "remote codec HTTP 401 should not be retried")
	assert.Equal(t, int32(1), svc.historyCalls.Load(), "gRPC RPC should not be retried after remote codec HTTP 401")
	gotCode := serviceerror.ToStatus(err).Code()
	assert.Equal(t, codes.Unauthenticated, gotCode, "expected gRPC code %s, got %s (err=%v)", codes.Unauthenticated, gotCode, err)
	assert.ErrorContains(t, err, "Unauthorized")
	assert.ErrorContains(t, err, responseBody)
	assert.Less(t, elapsed, 300*time.Millisecond)
}
