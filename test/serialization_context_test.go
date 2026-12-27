package test_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	nexuspb "go.temporal.io/api/nexus/v1"
	operatorservice "go.temporal.io/api/operatorservice/v1"
	"google.golang.org/protobuf/proto"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// intTestSigningCodec adds a context-derived signature on Encode and verifies on Decode.
type intTestSigningCodec struct {
	signature string
}

func (c *intTestSigningCodec) WithSerializationContext(ctx converter.SerializationContext) converter.PayloadCodec {
	switch sc := ctx.(type) {
	case converter.WorkflowSerializationContext:
		return &intTestSigningCodec{signature: sc.WorkflowID}
	case converter.ActivitySerializationContext:
		return &intTestSigningCodec{signature: sc.WorkflowID + ":" + sc.ActivityType}
	}
	return c
}

func (c *intTestSigningCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		clone := proto.Clone(p).(*commonpb.Payload)
		if clone.Metadata == nil {
			clone.Metadata = map[string][]byte{}
		}
		clone.Metadata["ctx-signature"] = []byte(c.signature)
		result[i] = clone
	}
	return result, nil
}

func (c *intTestSigningCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		sig := string(p.Metadata["ctx-signature"])
		if sig != c.signature {
			return nil, fmt.Errorf("signature mismatch: got %q, want %q", sig, c.signature)
		}
		clone := proto.Clone(p).(*commonpb.Payload)
		delete(clone.Metadata, "ctx-signature")
		result[i] = clone
	}
	return result, nil
}

func intTestToUpperActivity(_ context.Context, input string) (string, error) {
	return strings.ToUpper(input), nil
}

func intTestChildWorkflow(ctx workflow.Context, input string) (string, error) {
	return "child:" + input, nil
}

func intTestCombinedWorkflow(ctx workflow.Context, input string) (string, error) {
	// Side effect
	var sideEffectVal string
	err := workflow.SideEffect(ctx, func(ctx workflow.Context) any {
		return "side"
	}).Get(&sideEffectVal)
	if err != nil {
		return "", err
	}

	// Activity
	ao := workflow.ActivityOptions{StartToCloseTimeout: 10 * time.Second}
	actCtx := workflow.WithActivityOptions(ctx, ao)
	var actResult string
	err = workflow.ExecuteActivity(actCtx, intTestToUpperActivity, input).Get(ctx, &actResult)
	if err != nil {
		return "", err
	}

	// Child workflow
	cwo := workflow.ChildWorkflowOptions{WorkflowRunTimeout: time.Minute}
	childCtx := workflow.WithChildOptions(ctx, cwo)
	var childResult string
	err = workflow.ExecuteChildWorkflow(childCtx, intTestChildWorkflow, actResult).Get(ctx, &childResult)
	if err != nil {
		return "", err
	}

	return sideEffectVal + "|" + childResult, nil
}

// newSerCtxClientAndWorker creates a client and worker both using a signing codec CDC.
func (ts *IntegrationTestSuite) newSerCtxClientAndWorker(taskQueue string) (client.Client, worker.Worker) {
	codecDC := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &intTestSigningCodec{})

	var c client.Client
	var err error
	c, err = ts.newDefaultClient(func(options *client.Options) {
		options.DataConverter = codecDC
		ts.configureOwnedHistoryClient(options, func() client.Client { return c })
	})
	ts.NoError(err)

	w := worker.New(c, taskQueue, worker.Options{})
	return c, w
}

func (ts *IntegrationTestSuite) TestSerializationContext_EndToEnd() {
	ts.exportHistory(historyCorpusSerializationFactory)
	taskQueue := "test-ser-ctx-combined-" + ts.T().Name()
	c, w := ts.newSerCtxClientAndWorker(taskQueue)
	defer c.Close()
	defer ts.stageHistoryCorpus()

	w.RegisterWorkflow(intTestCombinedWorkflow)
	w.RegisterWorkflow(intTestChildWorkflow)
	w.RegisterActivity(intTestToUpperActivity)
	ts.NoError(w.Start())
	defer w.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        "ser-ctx-combined-" + ts.T().Name(),
		TaskQueue: taskQueue,
	}, intTestCombinedWorkflow, "hello")
	ts.NoError(err)

	var result string
	ts.NoError(run.Get(ctx, &result))
	ts.Equal("side|child:HELLO", result)
}

type intTestNexusInput struct {
	Value string
}

const (
	intTestNexusService       = "serialization-context-service"
	intTestNexusOperationName = "serialization-context-operation"
)

var intTestNexusOperation = nexus.NewSyncOperation(
	intTestNexusOperationName,
	func(_ context.Context, input intTestNexusInput, _ nexus.StartOperationOptions) (string, error) {
		return input.Value, nil
	},
)

// intTestNexusCodecSelector selects a codec using the endpoint, service, and
// resolved operation name. It passes through non-Nexus payloads unchanged.
type intTestNexusCodecSelector struct {
	codecs map[string]converter.PayloadCodec
	err    error
}

type intTestNexusHMACCodec struct {
	key []byte
}

const intTestNexusHMACEncoding = "binary/nexus-hmac-test"

func intTestNexusCodecKey(endpoint, service, operation string) string {
	return "endpoint:" + endpoint + "|service:" + service + "|operation:" + operation
}

func (c *intTestNexusCodecSelector) WithSerializationContext(ctx converter.SerializationContext) converter.PayloadCodec {
	sc, ok := ctx.(converter.NexusSerializationContext)
	if !ok {
		return c
	}
	key := intTestNexusCodecKey(sc.Endpoint, sc.Service, sc.Operation)
	// Select payload codec based on the Nexus service, endpoint, and operation.
	if codec, ok := c.codecs[key]; ok {
		return codec
	}
	return &intTestNexusCodecSelector{err: fmt.Errorf("no Nexus payload codec configured for %q", key)}
}

func (c *intTestNexusCodecSelector) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	if c.err != nil {
		return nil, c.err
	}
	return payloads, nil
}

func (c *intTestNexusCodecSelector) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	if c.err != nil {
		return nil, c.err
	}
	return payloads, nil
}

func (c *intTestNexusHMACCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, payload := range payloads {
		payloadBytes, err := (proto.MarshalOptions{Deterministic: true}).Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal Nexus payload: %w", err)
		}
		mac := hmac.New(sha256.New, c.key)
		_, _ = mac.Write(payloadBytes)
		result[i] = &commonpb.Payload{
			Metadata: map[string][]byte{converter.MetadataEncoding: []byte(intTestNexusHMACEncoding)},
			Data:     append(mac.Sum(nil), payloadBytes...),
		}
	}
	return result, nil
}

func (c *intTestNexusHMACCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, payload := range payloads {
		encoding := string(payload.Metadata[converter.MetadataEncoding])
		if encoding != intTestNexusHMACEncoding {
			return nil, fmt.Errorf("Nexus payload encoding mismatch: got %q, want %q", encoding, intTestNexusHMACEncoding)
		}
		if len(payload.Data) < sha256.Size {
			return nil, fmt.Errorf("Nexus HMAC payload is too short: got %d bytes", len(payload.Data))
		}
		signature, payloadBytes := payload.Data[:sha256.Size], payload.Data[sha256.Size:]
		mac := hmac.New(sha256.New, c.key)
		_, _ = mac.Write(payloadBytes)
		if !hmac.Equal(signature, mac.Sum(nil)) {
			return nil, errors.New("Nexus payload HMAC mismatch")
		}
		result[i] = &commonpb.Payload{}
		if err := proto.Unmarshal(payloadBytes, result[i]); err != nil {
			return nil, fmt.Errorf("unmarshal Nexus payload: %w", err)
		}
	}
	return result, nil
}

type intTestNexusCallerResult struct {
	HMAC string
	Zlib string
}

func intTestNexusCallerWorkflow(ctx workflow.Context, hmacEndpointName, zlibEndpointName string) (intTestNexusCallerResult, error) {
	// Schedule both operations before awaiting either result. Each future must
	// retain the converter selected for its own Nexus operation context.
	hmacFuture := workflow.NewNexusClient(hmacEndpointName, intTestNexusService).ExecuteOperation(
		ctx,
		intTestNexusOperation,
		intTestNexusInput{Value: "result"},
		workflow.NexusOperationOptions{},
	)
	zlibFuture := workflow.NewNexusClient(zlibEndpointName, intTestNexusService).ExecuteOperation(
		ctx,
		intTestNexusOperation.Name(),
		intTestNexusInput{Value: "result"},
		workflow.NexusOperationOptions{},
	)

	var result intTestNexusCallerResult
	if err := hmacFuture.Get(ctx, &result.HMAC); err != nil {
		return result, err
	}
	if err := zlibFuture.Get(ctx, &result.Zlib); err != nil {
		return result, err
	}
	return result, nil
}

func (ts *IntegrationTestSuite) TestSerializationContext_NexusCallerEndpointIsolation() {
	skipOnCloud(ts.T(), cloudRequiresProvisioning, "test creates Nexus endpoints through Operator Service")

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	hmacEndpointName := "nexus-ser-ctx-hmac-" + uuid.NewString()
	zlibEndpointName := "nexus-ser-ctx-zlib-" + uuid.NewString()
	hmacCodec := &intTestNexusHMACCodec{key: []byte("nexus-hmac-key")}
	zlibCodec := converter.NewZlibCodec(converter.ZlibCodecOptions{AlwaysEncode: true})
	codecSelector := &intTestNexusCodecSelector{codecs: map[string]converter.PayloadCodec{
		intTestNexusCodecKey(hmacEndpointName, intTestNexusService, intTestNexusOperation.Name()): hmacCodec,
		intTestNexusCodecKey(zlibEndpointName, intTestNexusService, intTestNexusOperation.Name()): zlibCodec,
	}}

	callerDC := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codecSelector)
	callerClient, err := ts.newDefaultClient(func(options *client.Options) {
		options.DataConverter = callerDC
	})
	ts.NoError(err)
	defer callerClient.Close()

	hmacHandlerTaskQueue := "nexus-ser-ctx-handler-hmac-" + uuid.NewString()
	zlibHandlerTaskQueue := "nexus-ser-ctx-handler-zlib-" + uuid.NewString()
	hmacEndpointResponse, err := callerClient.OperatorService().CreateNexusEndpoint(ctx, &operatorservice.CreateNexusEndpointRequest{
		Spec: &nexuspb.EndpointSpec{
			Name: hmacEndpointName,
			Target: &nexuspb.EndpointTarget{Variant: &nexuspb.EndpointTarget_Worker_{
				Worker: &nexuspb.EndpointTarget_Worker{
					Namespace: ts.config.Namespace,
					TaskQueue: hmacHandlerTaskQueue,
				},
			}},
		},
	})
	ts.NoError(err)
	defer func() {
		_, _ = callerClient.OperatorService().DeleteNexusEndpoint(ctx, &operatorservice.DeleteNexusEndpointRequest{
			Id: hmacEndpointResponse.Endpoint.Id, Version: hmacEndpointResponse.Endpoint.Version,
		})
	}()
	zlibEndpointResponse, err := callerClient.OperatorService().CreateNexusEndpoint(ctx, &operatorservice.CreateNexusEndpointRequest{
		Spec: &nexuspb.EndpointSpec{
			Name: zlibEndpointName,
			Target: &nexuspb.EndpointTarget{Variant: &nexuspb.EndpointTarget_Worker_{
				Worker: &nexuspb.EndpointTarget_Worker{
					Namespace: ts.config.Namespace,
					TaskQueue: zlibHandlerTaskQueue,
				},
			}},
		},
	})
	ts.NoError(err)
	defer func() {
		_, _ = callerClient.OperatorService().DeleteNexusEndpoint(ctx, &operatorservice.DeleteNexusEndpointRequest{
			Id: zlibEndpointResponse.Endpoint.Id, Version: zlibEndpointResponse.Endpoint.Version,
		})
	}()

	// Each handler uses the codec selected for its endpoint. Inputs and results
	// round trip only if the caller selects and retains that same codec.
	hmacHandlerDC := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codecSelector)
	hmacHandlerClient, err := ts.newDefaultClient(func(options *client.Options) {
		options.DataConverter = hmacHandlerDC
	})
	ts.NoError(err)
	defer hmacHandlerClient.Close()
	hmacHandlerWorker := worker.New(hmacHandlerClient, hmacHandlerTaskQueue, worker.Options{DisableWorkflowWorker: true})
	hmacService := nexus.NewService(intTestNexusService)
	ts.NoError(hmacService.Register(intTestNexusOperation))
	hmacHandlerWorker.RegisterNexusService(hmacService)
	ts.NoError(hmacHandlerWorker.Start())
	defer hmacHandlerWorker.Stop()

	zlibHandlerDC := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codecSelector)
	zlibHandlerClient, err := ts.newDefaultClient(func(options *client.Options) {
		options.DataConverter = zlibHandlerDC
	})
	ts.NoError(err)
	defer zlibHandlerClient.Close()
	zlibHandlerWorker := worker.New(zlibHandlerClient, zlibHandlerTaskQueue, worker.Options{DisableWorkflowWorker: true})
	zlibService := nexus.NewService(intTestNexusService)
	ts.NoError(zlibService.Register(intTestNexusOperation))
	zlibHandlerWorker.RegisterNexusService(zlibService)
	ts.NoError(zlibHandlerWorker.Start())
	defer zlibHandlerWorker.Stop()

	callerTaskQueue := "nexus-ser-ctx-caller-" + uuid.NewString()
	callerWorker := worker.New(callerClient, callerTaskQueue, worker.Options{})
	callerWorker.RegisterWorkflow(intTestNexusCallerWorkflow)
	ts.NoError(callerWorker.Start())
	defer callerWorker.Stop()

	run, err := callerClient.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        "nexus-ser-ctx-caller-" + uuid.NewString(),
		TaskQueue: callerTaskQueue,
	}, intTestNexusCallerWorkflow, hmacEndpointName, zlibEndpointName)
	ts.NoError(err)
	var result intTestNexusCallerResult
	ts.NoError(run.Get(ctx, &result))
	// Both endpoint-specific codecs must decode the same logical result.
	ts.Equal(intTestNexusCallerResult{HMAC: "result", Zlib: "result"}, result)

	// Compare the raw results in history to verify that the same logical value
	// was encoded differently for each endpoint.
	scheduledEndpoints := map[int64]string{}
	encodedResults := map[string]*commonpb.Payload{}
	history := callerClient.GetWorkflowHistory(
		ctx, run.GetID(), run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT,
	)
	for history.HasNext() {
		event, err := history.Next()
		ts.Require().NoError(err)
		switch event.GetEventType() {
		case enumspb.EVENT_TYPE_NEXUS_OPERATION_SCHEDULED:
			scheduledEndpoints[event.GetEventId()] = event.GetNexusOperationScheduledEventAttributes().GetEndpoint()
		case enumspb.EVENT_TYPE_NEXUS_OPERATION_COMPLETED:
			attrs := event.GetNexusOperationCompletedEventAttributes()
			encodedResults[scheduledEndpoints[attrs.GetScheduledEventId()]] = attrs.GetResult()
		}
	}
	hmacEncodedResult := encodedResults[hmacEndpointName]
	zlibEncodedResult := encodedResults[zlibEndpointName]
	ts.Require().NotNil(hmacEncodedResult)
	ts.Require().NotNil(zlibEncodedResult)
	// Each endpoint must use the codec selected from its Nexus context.
	ts.Equal(intTestNexusHMACEncoding, string(hmacEncodedResult.Metadata[converter.MetadataEncoding]))
	ts.Equal("binary/zlib", string(zlibEncodedResult.Metadata[converter.MetadataEncoding]))
	// HMAC and zlib must produce different bytes for the same input.
	ts.NotEqual(hmacEncodedResult.Data, zlibEncodedResult.Data)
}

func (ts *IntegrationTestSuite) TestSerializationContext_StandaloneNexusCallerEndpointIsolation() {
	skipOnCloud(ts.T(), cloudRequiresProvisioning, "standalone Nexus tests create namespace endpoints through Operator Service")
	if os.Getenv("DISABLE_STANDALONE_NEXUS_TESTS") != "" {
		ts.T().SkipNow()
	}

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	hmacEndpointName := "nexus-ser-ctx-standalone-hmac-" + uuid.NewString()
	zlibEndpointName := "nexus-ser-ctx-standalone-zlib-" + uuid.NewString()
	hmacCodec := &intTestNexusHMACCodec{key: []byte("nexus-hmac-key")}
	zlibCodec := converter.NewZlibCodec(converter.ZlibCodecOptions{AlwaysEncode: true})
	codecSelector := &intTestNexusCodecSelector{codecs: map[string]converter.PayloadCodec{
		intTestNexusCodecKey(hmacEndpointName, intTestNexusService, intTestNexusOperation.Name()): hmacCodec,
		intTestNexusCodecKey(zlibEndpointName, intTestNexusService, intTestNexusOperation.Name()): zlibCodec,
	}}

	callerDC := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codecSelector)
	callerClient, err := ts.newDefaultClient(func(options *client.Options) {
		options.DataConverter = callerDC
	})
	ts.Require().NoError(err)
	ts.T().Cleanup(callerClient.Close)

	// Each handler uses the codec selected for its endpoint. Inputs and results
	// round trip only if the caller selects and retains that same codec.
	startHandler := func(endpointName string) {
		handlerTaskQueue := "nexus-ser-ctx-standalone-handler-" + uuid.NewString()
		endpointResponse, err := callerClient.OperatorService().CreateNexusEndpoint(ctx, &operatorservice.CreateNexusEndpointRequest{
			Spec: &nexuspb.EndpointSpec{
				Name: endpointName,
				Target: &nexuspb.EndpointTarget{Variant: &nexuspb.EndpointTarget_Worker_{
					Worker: &nexuspb.EndpointTarget_Worker{
						Namespace: ts.config.Namespace,
						TaskQueue: handlerTaskQueue,
					},
				}},
			},
		})
		ts.Require().NoError(err)
		ts.T().Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), ctxTimeout)
			defer cleanupCancel()
			_, _ = callerClient.OperatorService().DeleteNexusEndpoint(cleanupCtx, &operatorservice.DeleteNexusEndpointRequest{
				Id: endpointResponse.Endpoint.Id, Version: endpointResponse.Endpoint.Version,
			})
		})

		handlerDC := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codecSelector)
		handlerClient, err := ts.newDefaultClient(func(options *client.Options) {
			options.DataConverter = handlerDC
		})
		ts.Require().NoError(err)
		ts.T().Cleanup(handlerClient.Close)

		handlerWorker := worker.New(handlerClient, handlerTaskQueue, worker.Options{DisableWorkflowWorker: true})
		service := nexus.NewService(intTestNexusService)
		ts.Require().NoError(service.Register(intTestNexusOperation))
		handlerWorker.RegisterNexusService(service)
		ts.Require().NoError(handlerWorker.Start())
		ts.T().Cleanup(handlerWorker.Stop)
	}
	startHandler(hmacEndpointName)
	startHandler(zlibEndpointName)

	hmacStandaloneClient, err := callerClient.NewNexusClient(client.NexusClientOptions{
		Endpoint: hmacEndpointName,
		Service:  intTestNexusService,
	})
	ts.Require().NoError(err)
	zlibStandaloneClient, err := callerClient.NewNexusClient(client.NexusClientOptions{
		Endpoint: zlibEndpointName,
		Service:  intTestNexusService,
	})
	ts.Require().NoError(err)

	// Standalone starts fail immediately while the eventually consistent endpoint
	// registry propagates, so retry the direct RPC as the other standalone tests do.
	executeOperation := func(
		nexusClient client.NexusClient,
		operation any,
		input any,
		options client.StartNexusOperationOptions,
	) client.NexusOperationHandle {
		ts.T().Helper()
		var handle client.NexusOperationHandle
		require.Eventually(ts.T(), func() bool {
			var executeErr error
			handle, executeErr = nexusClient.ExecuteOperation(ctx, operation, input, options)
			return executeErr == nil
		}, 10*time.Second, 100*time.Millisecond, "timed out waiting for endpoint to propagate")
		return handle
	}

	// Exercise both a typed operation reference and a resolved operation name.
	hmacHandle := executeOperation(
		hmacStandaloneClient,
		intTestNexusOperation,
		intTestNexusInput{Value: "standalone-hmac"},
		client.StartNexusOperationOptions{
			ID:                     "nexus-ser-ctx-standalone-hmac-" + uuid.NewString(),
			ScheduleToCloseTimeout: 10 * time.Second,
		},
	)
	zlibHandle := executeOperation(
		zlibStandaloneClient,
		intTestNexusOperation.Name(),
		intTestNexusInput{Value: "standalone-zlib"},
		client.StartNexusOperationOptions{
			ID:                     "nexus-ser-ctx-standalone-zlib-" + uuid.NewString(),
			ScheduleToCloseTimeout: 10 * time.Second,
		},
	)

	var hmacStandaloneResult, zlibStandaloneResult string
	ts.NoError(hmacHandle.Get(ctx, &hmacStandaloneResult))
	ts.NoError(zlibHandle.Get(ctx, &zlibStandaloneResult))
	// Both endpoint-specific codecs must decode their logical results.
	ts.Equal("standalone-hmac", hmacStandaloneResult)
	ts.Equal("standalone-zlib", zlibStandaloneResult)
}

// intTestStandaloneActivityCodec signs standalone activity payloads with the namespace from the
// ActivitySerializationContext, and verifies the signature on Decode.
// TODO: this should include activity type and task queue when those are plubmed through.
type intTestStandaloneActivityCodec struct {
	signature string
}

func (c *intTestStandaloneActivityCodec) WithSerializationContext(ctx converter.SerializationContext) converter.PayloadCodec {
	if sc, ok := ctx.(converter.ActivitySerializationContext); ok {
		return &intTestStandaloneActivityCodec{signature: sc.Namespace}
	}
	return c
}

func (c *intTestStandaloneActivityCodec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		clone := proto.Clone(p).(*commonpb.Payload)
		if clone.Metadata == nil {
			clone.Metadata = map[string][]byte{}
		}
		clone.Metadata["ctx-signature"] = []byte(c.signature)
		result[i] = clone
	}
	return result, nil
}

func (c *intTestStandaloneActivityCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	result := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		if sig := string(p.Metadata["ctx-signature"]); sig != c.signature {
			return nil, fmt.Errorf("signature mismatch: got %q, want %q", sig, c.signature)
		}
		clone := proto.Clone(p).(*commonpb.Payload)
		delete(clone.Metadata, "ctx-signature")
		result[i] = clone
	}
	return result, nil
}

func (ts *IntegrationTestSuite) TestSerializationContext_StandaloneActivityEndToEnd() {
	taskQueue := "test-ser-ctx-standalone-" + ts.T().Name()
	codecDC := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(), &intTestStandaloneActivityCodec{})
	c, err := ts.newDefaultClient(func(options *client.Options) {
		options.DataConverter = codecDC
	})
	ts.NoError(err)
	defer c.Close()

	w := worker.New(c, taskQueue, worker.Options{})
	w.RegisterActivity(intTestToUpperActivity)
	ts.NoError(w.Start())
	defer w.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	handle, err := c.ExecuteActivity(ctx, client.StartActivityOptions{
		ID:                  "ser-ctx-standalone-" + uuid.NewString(),
		TaskQueue:           taskQueue,
		StartToCloseTimeout: 10 * time.Second,
	}, intTestToUpperActivity, "hello")
	ts.NoError(err)

	var result string
	ts.NoError(handle.Get(ctx, &result))
	ts.Equal("HELLO", result)
}

func (ts *IntegrationTestSuite) TestSerializationContext_ScheduleUpdateWorkflowID() {
	// Stored, because an update only reuses a described summary and details that are references.
	c, err := ts.newDefaultClient(func(options *client.Options) {
		options.DataConverter = converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), &intTestSigningCodec{})
		options.ExternalStorage = converter.ExternalStorage{
			Drivers:              []converter.StorageDriver{newMemDriver("test")},
			PayloadSizeThreshold: extStoreThreshold,
		}
	})
	ts.NoError(err)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	handle, err := c.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:   "ser-ctx-schedule-" + uuid.NewString(),
		Spec: client.ScheduleSpec{},
		Action: &client.ScheduleWorkflowAction{
			ID:            "ser-ctx-schedule-wf-" + uuid.NewString(),
			Workflow:      intTestChildWorkflow,
			Args:          []any{"input"},
			TaskQueue:     ts.taskQueueName,
			StaticSummary: oversized(1),
			StaticDetails: oversized(2),
		},
	})
	ts.NoError(err)
	defer func() { _ = handle.Delete(ctx) }()

	newID := "ser-ctx-schedule-wf-" + uuid.NewString()
	ts.NoError(handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			input.Description.Schedule.Action.(*client.ScheduleWorkflowAction).ID = newID
			return &client.ScheduleUpdate{Schedule: &input.Description.Schedule}, nil
		},
	}))

	description, err := handle.Describe(ctx)
	ts.NoError(err)
	action := description.Schedule.Action.(*client.ScheduleWorkflowAction)
	ts.Equal(newID, action.ID)
	ts.Equal(oversized(1), action.StaticSummary)
	ts.Equal(oversized(2), action.StaticDetails)
}
