package test_test

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nexus-rpc/sdk-go/nexus"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/api/proxy"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/internal/extstore"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/temporalnexus"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const (
	referenceRecordingEncoding = "binary/reference-recording"
	referenceMarker            = "__temporal_external_storage_reference"
)

// referenceRecordingCodec wraps every payload, and records the serialization
// context it was given whenever it decodes a storage reference, encoded or not.
type referenceRecordingCodec struct {
	sc       converter.SerializationContext
	recorder *referenceContextRecorder
}

type referenceContextRecorder struct {
	mu       sync.Mutex
	contexts []converter.SerializationContext
}

func (r *referenceContextRecorder) record(sc converter.SerializationContext) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.contexts = append(r.contexts, sc)
}

func (r *referenceContextRecorder) recorded() []converter.SerializationContext {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]converter.SerializationContext(nil), r.contexts...)
}

func (c referenceRecordingCodec) WithSerializationContext(sc converter.SerializationContext) converter.PayloadCodec {
	return referenceRecordingCodec{sc: sc, recorder: c.recorder}
}

func (c referenceRecordingCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		data, err := proto.Marshal(p)
		if err != nil {
			return nil, err
		}
		result[i] = &commonpb.Payload{
			Metadata: map[string][]byte{converter.MetadataEncoding: []byte(referenceRecordingEncoding)},
			Data:     data,
		}
	}
	return result, nil
}

func (c referenceRecordingCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		if string(p.GetMetadata()[converter.MetadataEncoding]) != referenceRecordingEncoding {
			if extstore.IsStorageReference(p) {
				c.recorder.record(c.sc)
			}
			result[i] = p
			continue
		}
		result[i] = &commonpb.Payload{}
		if err := proto.Unmarshal(p.GetData(), result[i]); err != nil {
			return nil, err
		}
		if extstore.IsStorageReference(result[i]) {
			c.recorder.record(c.sc)
		}
	}
	return result, nil
}

// plainReferenceInterceptor rewrites the storage references in every outgoing
// request as unmarked references that the codec never saw, as in histories
// written before references were encoded.
func plainReferenceInterceptor(codec converter.PayloadCodec) grpc.UnaryClientInterceptor {
	decoder := extstore.NewReferenceOnlyDecodingVisitor(func(context.Context) extstore.ReferenceCodec { return codec })
	visit := func(ctx *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
		decoded, err := decoder.Visit(ctx, payloads)
		if err != nil {
			return nil, err
		}
		for _, p := range decoded {
			if extstore.IsStorageReference(p) {
				delete(p.Metadata, referenceMarker)
			}
		}
		return decoded, nil
	}
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if msg, ok := req.(proto.Message); ok {
			if err := proxy.VisitPayloads(ctx, msg, proxy.VisitPayloadsOptions{Visitor: visit, SkipSearchAttributes: true}); err != nil {
				return err
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func extStoreEncodedReferencesWorkflow(ctx workflow.Context, input string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	var activityResult string
	if err := workflow.ExecuteActivity(ctx, extStoreLargeResultActivity).Get(ctx, &activityResult); err != nil {
		return "", err
	}
	ctx = workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		ScheduleToCloseTimeout: 10 * time.Second,
		RetryPolicy:            &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	var localActivityResult string
	if err := workflow.ExecuteLocalActivity(ctx, extStoreLargeResultActivity).Get(ctx, &localActivityResult); err != nil {
		return "", err
	}
	ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID:         workflow.GetInfo(ctx).WorkflowExecution.ID + "-child",
		WorkflowRunTimeout: time.Minute,
	})
	var childResult string
	if err := workflow.ExecuteChildWorkflow(ctx, intTestChildWorkflow, input).Get(ctx, &childResult); err != nil {
		return "", err
	}
	return input + activityResult + localActivityResult + childResult, nil
}

type historyReferenceCounts struct {
	// plain references are unencoded and unmarked.
	plain int
	// encoded references are marked and no longer readable as references.
	encoded int
}

// runReferencesWorkflow runs and replays extStoreEncodedReferencesWorkflow with
// codec on every payload, and counts the references in the workflow's history.
func (s *ExternalStorageTestSuite) runReferencesWorkflow(codec converter.PayloadCodec, dialOptions ...grpc.DialOption) (string, historyReferenceCounts) {
	externalStorage := converter.ExternalStorage{
		Drivers:              []converter.StorageDriver{s.driver},
		PayloadSizeThreshold: extStoreThreshold,
	}
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)

	c, err := s.newDefaultClient(func(options *client.Options) {
		options.WorkerHeartbeatInterval = -1
		options.DataConverter = dataConverter
		options.ExternalStorage = externalStorage
		options.ConnectionOptions.DialOptions = append(options.ConnectionOptions.DialOptions, dialOptions...)
	})
	s.NoError(err)
	defer c.Close()
	w := worker.New(c, s.taskQueueName, worker.Options{WorkflowPanicPolicy: worker.FailWorkflow})
	w.RegisterWorkflow(extStoreEncodedReferencesWorkflow)
	w.RegisterWorkflow(intTestChildWorkflow)
	w.RegisterActivity(extStoreLargeResultActivity)
	s.NoError(w.Start())
	defer w.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	wfID := "ext-encoded-refs-" + uuid.NewString()
	input := oversized(10)
	run, err := c.ExecuteWorkflow(ctx, s.startOpts(wfID), extStoreEncodedReferencesWorkflow, input)
	s.NoError(err)
	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(input+oversized(72)+oversized(72)+"child:"+input, result)

	replayer, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		DataConverter:   dataConverter,
		ExternalStorage: externalStorage,
	})
	s.NoError(err)
	replayer.RegisterWorkflow(extStoreEncodedReferencesWorkflow)
	replayer.RegisterWorkflow(intTestChildWorkflow)
	s.NoError(replayer.ReplayWorkflowExecution(ctx, c.WorkflowService(), nil, s.config.Namespace,
		workflow.Execution{ID: wfID, RunID: run.GetRunID()}))

	var counts historyReferenceCounts
	history := c.GetWorkflowHistory(ctx, wfID, run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for history.HasNext() {
		event, err := history.Next()
		s.NoError(err)
		s.NoError(proxy.VisitPayloads(ctx, event, proxy.VisitPayloadsOptions{
			Visitor: func(_ *proxy.VisitPayloadsContext, payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
				for _, p := range payloads {
					switch {
					case extstore.HasReferenceMarker(p) && !extstore.IsStorageReference(p):
						counts.encoded++
					case extstore.IsStorageReference(p) && !extstore.HasReferenceMarker(p):
						counts.plain++
					case extstore.IsStorageReference(p):
						s.Failf("marked but unencoded reference", "event %d", event.GetEventId())
					}
				}
				return payloads, nil
			},
			SkipSearchAttributes: true,
		}))
	}
	return wfID, counts
}

// TestEncodedReferencesDecodedWithPayloadContext verifies that every encoded
// storage reference is decoded with the serialization context of the payload it
// replaces: on the worker, in the client, and on replay.
func (s *ExternalStorageTestSuite) TestEncodedReferencesDecodedWithPayloadContext() {
	recorder := &referenceContextRecorder{}
	wfID, counts := s.runReferencesWorkflow(referenceRecordingCodec{recorder: recorder})
	s.Positive(counts.encoded)
	s.Zero(counts.plain)

	workflowContext := converter.WorkflowSerializationContext{Namespace: s.config.Namespace, WorkflowID: wfID}
	activityContext := converter.ActivitySerializationContext{
		Namespace:    s.config.Namespace,
		WorkflowID:   wfID,
		WorkflowType: "extStoreEncodedReferencesWorkflow",
		ActivityType: "extStoreLargeResultActivity",
		TaskQueue:    s.taskQueueName,
	}
	childContext := converter.WorkflowSerializationContext{Namespace: s.config.Namespace, WorkflowID: wfID + "-child"}
	// Workflow input on the worker, workflow result in the client, the activity
	// result on the worker, which arrives in a later workflow task, and the child
	// workflow's input on the worker and its result in the parent.
	s.Contains(recorder.recorded(), converter.SerializationContext(workflowContext))
	s.Contains(recorder.recorded(), converter.SerializationContext(activityContext))
	s.Contains(recorder.recorded(), converter.SerializationContext(childContext))
	// Replay decodes the local activity marker, whose result reference uses the
	// local activity's context.
	localActivityContext := activityContext
	localActivityContext.IsLocal = true
	s.Contains(recorder.recorded(), converter.SerializationContext(localActivityContext))
}

const extStoreNexusBackingQuery = "ext-nexus-backing-query"

func extStoreNexusBackingWorkflow(ctx workflow.Context, input string) (string, error) {
	if err := workflow.SetQueryHandler(ctx, extStoreNexusBackingQuery, func() (string, error) {
		return "queried", nil
	}); err != nil {
		return "", err
	}
	return input, nil
}

// TestNexusStartedWorkflowCloseEventDecodedWithNexusContext verifies that a worker
// decodes the encoded reference in the close event of a workflow that a Nexus
// operation handler started with the operation's Nexus context, which the workflow
// encoded it with for the caller: when the closed workflow is queried, and on replay.
func (s *ExternalStorageTestSuite) TestNexusStartedWorkflowCloseEventDecodedWithNexusContext() {
	if os.Getenv("DISABLE_NEXUS_SERIALIZATION_CONTEXT_TESTS") != "" {
		s.T().Skip("server does not support propagated Nexus serialization context")
	}
	skipOnCloud(s.T(), cloudRequiresProvisioning, "test creates a Nexus endpoint through Operator Service")

	externalStorage := converter.ExternalStorage{
		Drivers:              []converter.StorageDriver{s.driver},
		PayloadSizeThreshold: extStoreThreshold,
	}
	// The codec rejects a payload decoded with any context other than the one that encoded it.
	dataConverter := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &nexusContextSigningCodec{})
	c, err := s.newDefaultClient(func(options *client.Options) {
		options.WorkerHeartbeatInterval = -1
		options.DataConverter = dataConverter
		options.ExternalStorage = externalStorage
	})
	s.NoError(err)
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	endpoint := "ext-nexus-close-event-" + uuid.NewString()
	created, err := c.OperatorService().CreateNexusEndpoint(ctx, &operatorservice.CreateNexusEndpointRequest{
		Spec: &nexuspb.EndpointSpec{
			Name: endpoint,
			Target: &nexuspb.EndpointTarget{Variant: &nexuspb.EndpointTarget_Worker_{
				Worker: &nexuspb.EndpointTarget_Worker{Namespace: s.config.Namespace, TaskQueue: s.taskQueueName},
			}},
		},
	})
	s.NoError(err)
	defer func() {
		_, err := c.OperatorService().DeleteNexusEndpoint(ctx, &operatorservice.DeleteNexusEndpointRequest{
			Id: created.GetEndpoint().GetId(), Version: created.GetEndpoint().GetVersion(),
		})
		s.NoError(err)
	}()

	backingID := "ext-nexus-backing-" + uuid.NewString()
	op := temporalnexus.NewWorkflowRunOperation("op", extStoreNexusBackingWorkflow,
		func(context.Context, string, nexus.StartOperationOptions) (client.StartWorkflowOptions, error) {
			return client.StartWorkflowOptions{ID: backingID}, nil
		})
	service := nexus.NewService("ext-store-service")
	s.NoError(service.Register(op))
	callerWorkflow := func(ctx workflow.Context, input string) (string, error) {
		var result string
		err := workflow.NewNexusClient(endpoint, service.Name).
			ExecuteOperation(ctx, op, input, workflow.NexusOperationOptions{}).Get(ctx, &result)
		return result, err
	}
	w := worker.New(c, s.taskQueueName, worker.Options{WorkflowPanicPolicy: worker.FailWorkflow})
	w.RegisterNexusService(service)
	w.RegisterWorkflow(extStoreNexusBackingWorkflow)
	w.RegisterWorkflowWithOptions(callerWorkflow, workflow.RegisterOptions{Name: "extStoreNexusCallerWorkflow"})
	s.NoError(w.Start())
	defer w.Stop()

	input := oversized(10)
	run, err := c.ExecuteWorkflow(ctx, s.startOpts("ext-nexus-caller-"+uuid.NewString()), "extStoreNexusCallerWorkflow", input)
	s.NoError(err)
	var result string
	s.NoError(run.Get(ctx, &result))
	s.Equal(input, result)

	// Querying the closed workflow replays its whole history, close event included.
	queried, err := c.QueryWorkflow(ctx, backingID, "", extStoreNexusBackingQuery)
	s.NoError(err)
	var queryResult string
	s.NoError(queried.Get(&queryResult))
	s.Equal("queried", queryResult)

	replayer, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
		DataConverter:   dataConverter,
		ExternalStorage: externalStorage,
	})
	s.NoError(err)
	replayer.RegisterWorkflow(extStoreNexusBackingWorkflow)
	s.NoError(replayer.ReplayWorkflowExecution(ctx, c.WorkflowService(), nil, s.config.Namespace,
		workflow.Execution{ID: backingID}))
}

// TestPlainReferencesResolved verifies that the unmarked references in histories
// written before references were encoded are retrieved without the codec, on the
// worker, in the client, and on replay.
func (s *ExternalStorageTestSuite) TestPlainReferencesResolved() {
	recorder := &referenceContextRecorder{}
	_, counts := s.runReferencesWorkflow(referenceRecordingCodec{recorder: recorder},
		grpc.WithChainUnaryInterceptor(plainReferenceInterceptor(referenceRecordingCodec{recorder: &referenceContextRecorder{}})))
	s.Positive(counts.plain)
	s.Zero(counts.encoded)
	s.Empty(recorder.recorded(), "the codec must not be given a plain reference")
}
