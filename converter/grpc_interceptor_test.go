package converter

import (
	"context"
	"fmt"
	"log"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/history/v1"
	sdkpb "go.temporal.io/api/sdk/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/internal/extstore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

var zlibDataConverter = NewCodecDataConverter(
	defaultDataConverter,
	NewZlibCodec(ZlibCodecOptions{AlwaysEncode: true}),
)

func unencodedPayloads() *commonpb.Payloads {
	p, _ := defaultDataConverter.ToPayloads("test")
	return p
}

func encodedPayloads() *commonpb.Payloads {
	p, _ := zlibDataConverter.ToPayloads("test")
	return p
}

func payloadEncoding(payloads *commonpb.Payloads) string {
	return string(payloads.Payloads[0].Metadata[MetadataEncoding])
}

func TestPayloadCodecGRPCClientInterceptor(t *testing.T) {
	require := require.New(t)

	server, err := startTestGRPCServer()
	require.NoError(err)

	interceptor, err := NewPayloadCodecGRPCClientInterceptor(
		PayloadCodecGRPCClientInterceptorOptions{
			Codecs: []PayloadCodec{NewZlibCodec(ZlibCodecOptions{AlwaysEncode: true})},
		},
	)
	require.NoError(err)

	c, err := grpc.NewClient(
		server.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(interceptor),
	)
	require.NoError(err)

	client := workflowservice.NewWorkflowServiceClient(c)

	_, err = client.StartWorkflowExecution(
		t.Context(),
		&workflowservice.StartWorkflowExecutionRequest{
			Input: unencodedPayloads(),
		},
	)
	require.NoError(err)

	require.Equal("binary/zlib", payloadEncoding(server.startWorkflowExecutionRequest.Input))

	response, err := client.PollActivityTaskQueue(
		t.Context(),
		&workflowservice.PollActivityTaskQueueRequest{},
	)
	require.NoError(err)

	require.Equal("json/plain", payloadEncoding(response.Input))
}

func storageReference(t *testing.T, marked bool) *commonpb.Payload {
	t.Helper()
	p, err := NewProtoJSONPayloadConverter().ToPayload(&sdkpb.ExternalStorageReference{
		DriverName: "driver",
		ClaimData:  map[string]string{"key": "value"},
	})
	require.NoError(t, err)
	p.ExternalPayloads = []*commonpb.Payload_ExternalPayloadDetails{{SizeBytes: 1234}}
	if marked {
		p = extstore.WithReferenceDetails(p, p)
	}
	return p
}

func TestPayloadCodecGRPCClientInterceptorKeepsReferenceDetails(t *testing.T) {
	require := require.New(t)

	codec := NewZlibCodec(ZlibCodecOptions{AlwaysEncode: true})
	encode := func(p *commonpb.Payload) *commonpb.Payload {
		encoded, err := codec.Encode([]*commonpb.Payload{p})
		require.NoError(err)
		return encoded[0]
	}
	// asReference adds the reference marker and ExternalPayloads that an encoded
	// storage reference has in history.
	asReference := func(p *commonpb.Payload) *commonpb.Payload {
		return extstore.WithReferenceDetails(p, storageReference(t, false))
	}

	server, err := startTestGRPCServer()
	require.NoError(err)
	// A codec that does not keep ExternalPayloads encoded the first reference.
	// The second payload is a reference that the codec decodes to the stored
	// payload. A codec server with external storage does this.
	unsizedReference := storageReference(t, true)
	unsizedReference.ExternalPayloads = nil
	server.activityTaskInput = &commonpb.Payloads{Payloads: []*commonpb.Payload{
		asReference(encode(unsizedReference)),
		asReference(encode(unencodedPayloads().Payloads[0])),
		encode(unencodedPayloads().Payloads[0]),
	}}

	// Make sure that the codec does not copy the reference marker or
	// ExternalPayloads from the payload that it gets to the payload that it
	// returns. If it copies them, this test passes without the interceptor.
	bare := encode(storageReference(t, true))
	require.False(extstore.HasReferenceMarker(bare))
	require.Empty(bare.ExternalPayloads)
	decoded, err := codec.Decode(server.activityTaskInput.Payloads[:1])
	require.NoError(err)
	require.Empty(decoded[0].ExternalPayloads)

	interceptor, err := NewPayloadCodecGRPCClientInterceptor(
		PayloadCodecGRPCClientInterceptorOptions{Codecs: []PayloadCodec{codec}},
	)
	require.NoError(err)

	c, err := grpc.NewClient(
		server.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(interceptor),
	)
	require.NoError(err)

	client := workflowservice.NewWorkflowServiceClient(c)

	_, err = client.StartWorkflowExecution(
		t.Context(),
		&workflowservice.StartWorkflowExecutionRequest{
			Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{
				unencodedPayloads().Payloads[0],
				storageReference(t, true),
				storageReference(t, false),
			}},
		},
	)
	require.NoError(err)

	sent := server.startWorkflowExecutionRequest.Input.Payloads
	require.Len(sent, 3)
	require.Equal("binary/zlib", string(sent[0].Metadata[MetadataEncoding]))
	require.False(extstore.HasReferenceMarker(sent[0]))
	require.Empty(sent[0].ExternalPayloads)
	for _, p := range sent[1:] {
		require.Equal("binary/zlib", string(p.Metadata[MetadataEncoding]))
		require.True(extstore.HasReferenceMarker(p))
		require.Len(p.ExternalPayloads, 1)
		require.Equal(int64(1234), p.ExternalPayloads[0].GetSizeBytes())
	}

	response, err := client.PollActivityTaskQueue(
		t.Context(),
		&workflowservice.PollActivityTaskQueueRequest{},
	)
	require.NoError(err)

	received := response.Input.Payloads
	require.Len(received, 3)
	require.True(extstore.IsStorageReference(received[0]))
	require.Len(received[0].ExternalPayloads, 1)
	require.Equal(int64(1234), received[0].ExternalPayloads[0].GetSizeBytes())
	for _, p := range received[1:] {
		require.Equal(MetadataEncodingJSON, string(p.Metadata[MetadataEncoding]))
		require.Empty(p.ExternalPayloads)
	}
}

// passThroughCodec returns the payloads that it gets. ZlibCodec does this when
// compression does not make a payload smaller.
type passThroughCodec struct{}

func (passThroughCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, nil
}

func (passThroughCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	return payloads, nil
}

// cachingCodec returns the same slice and payloads from each call, as a codec
// that keeps its results in a cache can do.
type cachingCodec struct {
	encoded []*commonpb.Payload
	decoded []*commonpb.Payload
}

func (c cachingCodec) Encode([]*commonpb.Payload) ([]*commonpb.Payload, error) {
	return c.encoded, nil
}

func (c cachingCodec) Decode([]*commonpb.Payload) ([]*commonpb.Payload, error) {
	return c.decoded, nil
}

// callConcurrently calls call with each index from 0 to n-1 at the same time.
// The race detector finds writes to data that the calls share.
func callConcurrently(t *testing.T, n int, call func(i int) error) {
	t.Helper()
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = call(i) })
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
}

func TestPayloadCodecGRPCClientInterceptorDoesNotChangeSharedPayloads(t *testing.T) {
	const requestCount = 4
	newInterceptor := func(t *testing.T, codec PayloadCodec) grpc.UnaryClientInterceptor {
		interceptor, err := NewPayloadCodecGRPCClientInterceptor(
			PayloadCodecGRPCClientInterceptorOptions{Codecs: []PayloadCodec{codec}},
		)
		require.NoError(t, err)
		return interceptor
	}
	noResponse := func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
		return nil
	}
	// Each request has its own Payloads message, because the interceptor puts
	// the encoded payloads into that message.
	startWorkflows := func(
		t *testing.T,
		interceptor grpc.UnaryClientInterceptor,
		input []*commonpb.Payload,
	) []*workflowservice.StartWorkflowExecutionRequest {
		requests := make([]*workflowservice.StartWorkflowExecutionRequest, requestCount)
		for i := range requests {
			requests[i] = &workflowservice.StartWorkflowExecutionRequest{
				Input: &commonpb.Payloads{Payloads: input},
			}
		}
		callConcurrently(t, requestCount, func(i int) error {
			return interceptor(
				t.Context(),
				workflowservice.WorkflowService_StartWorkflowExecution_FullMethodName,
				requests[i],
				&workflowservice.StartWorkflowExecutionResponse{},
				nil,
				noResponse,
			)
		})
		return requests
	}

	t.Run("CodecReturnsItsInput", func(t *testing.T) {
		require := require.New(t)
		marked := storageReference(t, true)
		unmarked := storageReference(t, false)
		wantMarked := proto.Clone(marked)
		wantUnmarked := proto.Clone(unmarked)
		shared := []*commonpb.Payload{marked, unmarked}

		requests := startWorkflows(t, newInterceptor(t, passThroughCodec{}), shared)

		require.Same(marked, shared[0])
		require.Same(unmarked, shared[1])
		require.True(proto.Equal(wantMarked, marked))
		require.True(proto.Equal(wantUnmarked, unmarked))
		for _, req := range requests {
			for _, p := range req.Input.Payloads {
				require.True(extstore.HasReferenceMarker(p))
				require.Len(p.ExternalPayloads, 1)
				require.Equal(int64(1234), p.ExternalPayloads[0].GetSizeBytes())
			}
		}
	})

	t.Run("CodecKeepsPackedPayload", func(t *testing.T) {
		require := require.New(t)
		packed := &commonpb.Payload{
			Metadata: map[string][]byte{MetadataEncoding: []byte(packedEncoding)},
			Data:     []byte("packed"),
		}
		codec := cachingCodec{encoded: []*commonpb.Payload{packed}}
		value, err := defaultDataConverter.ToPayload("value")
		require.NoError(err)

		requests := startWorkflows(t, newInterceptor(t, codec), []*commonpb.Payload{value, storageReference(t, true)})

		require.Same(packed, codec.encoded[0])
		require.Empty(packed.ExternalPayloads)
		for _, req := range requests {
			require.Len(req.Input.Payloads, 1)
			p := req.Input.Payloads[0]
			require.Equal(packedEncoding, string(p.Metadata[MetadataEncoding]))
			require.Len(p.ExternalPayloads, 1)
			require.Equal(int64(1234), p.ExternalPayloads[0].GetSizeBytes())
		}
	})

	t.Run("CodecKeepsDecodedReference", func(t *testing.T) {
		require := require.New(t)
		// A codec that does not keep ExternalPayloads decoded this reference.
		decoded := storageReference(t, false)
		decoded.ExternalPayloads = nil
		codec := cachingCodec{decoded: []*commonpb.Payload{decoded}}
		interceptor := newInterceptor(t, codec)
		encoded := storageReference(t, true)
		// Each response has its own Payloads message, because the interceptor
		// puts the decoded payloads into that message.
		receive := func(_ context.Context, _ string, _, reply any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			reply.(*workflowservice.PollActivityTaskQueueResponse).Input = &commonpb.Payloads{
				Payloads: []*commonpb.Payload{encoded},
			}
			return nil
		}

		responses := make([]*workflowservice.PollActivityTaskQueueResponse, requestCount)
		for i := range responses {
			responses[i] = &workflowservice.PollActivityTaskQueueResponse{}
		}
		callConcurrently(t, requestCount, func(i int) error {
			return interceptor(
				t.Context(),
				workflowservice.WorkflowService_PollActivityTaskQueue_FullMethodName,
				&workflowservice.PollActivityTaskQueueRequest{},
				responses[i],
				nil,
				receive,
			)
		})

		require.Same(decoded, codec.decoded[0])
		require.Empty(decoded.ExternalPayloads)
		for _, resp := range responses {
			require.Len(resp.Input.Payloads, 1)
			p := resp.Input.Payloads[0]
			require.True(extstore.IsStorageReference(p))
			require.Len(p.ExternalPayloads, 1)
			require.Equal(int64(1234), p.ExternalPayloads[0].GetSizeBytes())
		}
	})
}

const packedEncoding = "binary/packed"

// packingCodec encodes all of the payloads in a batch into one payload.
type packingCodec struct{}

func (packingCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	data, err := proto.Marshal(&commonpb.Payloads{Payloads: payloads})
	if err != nil {
		return nil, err
	}
	return []*commonpb.Payload{{
		Metadata: map[string][]byte{MetadataEncoding: []byte(packedEncoding)},
		Data:     data,
	}}, nil
}

func (packingCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	var result []*commonpb.Payload
	for _, p := range payloads {
		if string(p.Metadata[MetadataEncoding]) != packedEncoding {
			result = append(result, p)
			continue
		}
		var packed commonpb.Payloads
		if err := proto.Unmarshal(p.Data, &packed); err != nil {
			return nil, err
		}
		result = append(result, packed.Payloads...)
	}
	return result, nil
}

func TestPayloadCodecGRPCClientInterceptorRoundTripsPackedPayloadWithSizes(t *testing.T) {
	require := require.New(t)

	server, err := startTestGRPCServer()
	require.NoError(err)

	interceptor, err := NewPayloadCodecGRPCClientInterceptor(
		PayloadCodecGRPCClientInterceptorOptions{Codecs: []PayloadCodec{packingCodec{}}},
	)
	require.NoError(err)

	c, err := grpc.NewClient(
		server.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(interceptor),
	)
	require.NoError(err)

	client := workflowservice.NewWorkflowServiceClient(c)

	first, err := defaultDataConverter.ToPayload("first")
	require.NoError(err)
	second, err := defaultDataConverter.ToPayload("second")
	require.NoError(err)
	otherReference := storageReference(t, false)
	otherReference.ExternalPayloads[0].SizeBytes = 5678
	input := []*commonpb.Payload{first, storageReference(t, true), second, otherReference}
	var expected []*commonpb.Payload
	for _, p := range input {
		expected = append(expected, proto.Clone(p).(*commonpb.Payload))
	}

	_, err = client.StartWorkflowExecution(
		t.Context(),
		&workflowservice.StartWorkflowExecutionRequest{
			Input: &commonpb.Payloads{Payloads: input},
		},
	)
	require.NoError(err)

	sent := server.startWorkflowExecutionRequest.Input.Payloads
	require.Len(sent, 1)
	require.False(extstore.HasReferenceMarker(sent[0]))
	require.Len(sent[0].ExternalPayloads, 2)
	require.Equal(int64(1234), sent[0].ExternalPayloads[0].GetSizeBytes())
	require.Equal(int64(5678), sent[0].ExternalPayloads[1].GetSizeBytes())

	server.activityTaskInput = server.startWorkflowExecutionRequest.Input
	response, err := client.PollActivityTaskQueue(
		t.Context(),
		&workflowservice.PollActivityTaskQueueRequest{},
	)
	require.NoError(err)

	received := response.Input.Payloads
	require.Len(received, len(expected))
	for i := range expected {
		require.True(proto.Equal(expected[i], received[i]), "payload %d", i)
	}
}

func TestFailureGRPCClientInterceptor(t *testing.T) {
	require := require.New(t)

	server, err := startTestGRPCServer()
	require.NoError(err)

	interceptor, err := NewFailureGRPCClientInterceptor(
		NewFailureGRPCClientInterceptorOptions{
			EncodeCommonAttributes: true,
		},
	)
	require.NoError(err)

	c, err := grpc.NewClient(
		server.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(interceptor),
	)
	require.NoError(err)

	client := workflowservice.NewWorkflowServiceClient(c)

	_, err = client.RespondWorkflowTaskFailed(
		t.Context(),
		&workflowservice.RespondWorkflowTaskFailedRequest{
			Failure: &failure.Failure{
				Message:    "internal error: code 123",
				StackTrace: "internal_file:12",
			},
		},
	)
	require.NoError(err)

	require.Equal("Encoded failure", server.respondWorkflowTaskFailedRequest.Failure.Message)
	require.Equal("", server.respondWorkflowTaskFailedRequest.Failure.StackTrace)

	res, err := client.PollWorkflowTaskQueue(
		t.Context(),
		&workflowservice.PollWorkflowTaskQueueRequest{},
	)
	require.NoError(err)

	attrs, ok := res.History.Events[0].Attributes.(*history.HistoryEvent_ChildWorkflowExecutionFailedEventAttributes)
	require.True(ok)
	f := attrs.ChildWorkflowExecutionFailedEventAttributes.Failure

	require.Equal("internal error: code 123", f.Message)
	require.Equal("internal_file:12", f.StackTrace)
}

type testGRPCServer struct {
	workflowservice.UnimplementedWorkflowServiceServer
	*grpc.Server
	addr                             string
	startWorkflowExecutionRequest    *workflowservice.StartWorkflowExecutionRequest
	respondWorkflowTaskFailedRequest *workflowservice.RespondWorkflowTaskFailedRequest
	// If activityTaskInput is not nil, PollActivityTaskQueue returns it as the
	// activity task input.
	activityTaskInput *commonpb.Payloads
}

func startTestGRPCServer() (*testGRPCServer, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	t := &testGRPCServer{Server: grpc.NewServer(), addr: l.Addr().String()}
	workflowservice.RegisterWorkflowServiceServer(t.Server, t)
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
			_, err := workflowservice.NewWorkflowServiceClient(conn).GetClusterInfo(
				context.Background(),
				&workflowservice.GetClusterInfoRequest{},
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

func (t *testGRPCServer) GetClusterInfo(
	context.Context,
	*workflowservice.GetClusterInfoRequest,
) (*workflowservice.GetClusterInfoResponse, error) {
	return &workflowservice.GetClusterInfoResponse{}, nil
}

func (t *testGRPCServer) StartWorkflowExecution(
	ctx context.Context,
	req *workflowservice.StartWorkflowExecutionRequest,
) (*workflowservice.StartWorkflowExecutionResponse, error) {
	t.startWorkflowExecutionRequest = req
	return &workflowservice.StartWorkflowExecutionResponse{}, nil
}

func (t *testGRPCServer) RespondWorkflowTaskFailed(
	ctx context.Context,
	req *workflowservice.RespondWorkflowTaskFailedRequest,
) (*workflowservice.RespondWorkflowTaskFailedResponse, error) {
	t.respondWorkflowTaskFailedRequest = req
	return &workflowservice.RespondWorkflowTaskFailedResponse{}, nil
}

func (t *testGRPCServer) PollWorkflowTaskQueue(
	ctx context.Context,
	req *workflowservice.PollWorkflowTaskQueueRequest,
) (*workflowservice.PollWorkflowTaskQueueResponse, error) {
	f := failure.Failure{
		Message:    "internal error: code 123",
		StackTrace: "internal_file:12",
	}
	err := EncodeCommonFailureAttributes(GetDefaultDataConverter(), &f)
	if err != nil {
		return nil, err
	}

	return &workflowservice.PollWorkflowTaskQueueResponse{
		History: &history.History{
			Events: []*history.HistoryEvent{
				{
					EventType: enums.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_FAILED,
					Attributes: &history.HistoryEvent_ChildWorkflowExecutionFailedEventAttributes{
						ChildWorkflowExecutionFailedEventAttributes: &history.ChildWorkflowExecutionFailedEventAttributes{
							Failure: &f,
						},
					},
				},
			},
		},
	}, nil
}

func (t *testGRPCServer) PollActivityTaskQueue(
	ctx context.Context,
	req *workflowservice.PollActivityTaskQueueRequest,
) (*workflowservice.PollActivityTaskQueueResponse, error) {
	input := t.activityTaskInput
	if input == nil {
		input = encodedPayloads()
	}
	return &workflowservice.PollActivityTaskQueueResponse{
		Input: input,
	}, nil
}
