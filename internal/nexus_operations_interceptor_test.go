package internal

import (
	"context"
	"errors"
	"testing"

	"github.com/nexus-rpc/sdk-go/nexus"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
)

type nexusInputInterceptor struct {
	WorkerInterceptorBase
	NexusOperationInboundInterceptorBase
	modify func(*NexusStartOperationInput)
}

func (i *nexusInputInterceptor) InterceptNexusOperation(_ context.Context, next NexusOperationInboundInterceptor) NexusOperationInboundInterceptor {
	return &nexusInputInterceptor{
		NexusOperationInboundInterceptorBase: NexusOperationInboundInterceptorBase{Next: next},
		modify:                               i.modify,
	}
}

func (i *nexusInputInterceptor) StartOperation(ctx context.Context, input NexusStartOperationInput) (nexus.HandlerStartOperationResult[any], error) {
	i.modify(&input)
	return i.Next.StartOperation(ctx, input)
}

// nexusDecodeOnlyCodec counts decodes and fails every encode.
type nexusDecodeOnlyCodec struct {
	converter.PayloadCodec
	decodes int
}

func (c *nexusDecodeOnlyCodec) Encode([]*commonpb.Payload) ([]*commonpb.Payload, error) {
	return nil, errors.New("encode not available")
}

func (c *nexusDecodeOnlyCodec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	c.decodes++
	return c.PayloadCodec.Decode(payloads)
}

// TestNexusInterceptorInput checks what inbound interceptors see for named, Temporal dynamic, and plain dynamic
// operations, and that the input is decoded once without an encode.
func TestNexusInterceptorInput(t *testing.T) {
	dc := converter.GetDefaultDataConverter()
	rawEcho := func(_ context.Context, raw converter.RawValue, _ nexus.StartOperationOptions) (any, error) {
		var value string
		err := dc.FromPayload(raw.Payload(), &value)
		return value, err
	}
	lazyRawEcho := func(ctx context.Context, input *nexus.LazyValue, opts nexus.StartOperationOptions) (any, error) {
		var raw converter.RawValue
		if err := input.Consume(&raw); err != nil {
			return nil, err
		}
		return rawEcho(ctx, raw, opts)
	}
	lazyTypedEcho := func(_ context.Context, input *nexus.LazyValue, _ nexus.StartOperationOptions) (any, error) {
		var value string
		err := input.Consume(&value)
		return value, err
	}
	replaceRaw := func(t *testing.T, input *NexusStartOperationInput) string {
		raw, ok := input.Input.(converter.RawValue)
		require.True(t, ok, "interceptor received %T", input.Input)
		var value string
		require.NoError(t, dc.FromPayload(raw.Payload(), &value))
		require.Equal(t, "original", value)
		replacement, err := dc.ToPayload("intercepted")
		require.NoError(t, err)
		input.Input = converter.NewRawValue(replacement)
		return "intercepted"
	}
	observeLazy := func(t *testing.T, input *NexusStartOperationInput) string {
		require.IsType(t, &nexus.LazyValue{}, input.Input)
		return "original"
	}
	for _, tc := range []struct {
		name     string
		register func(*testing.T, *nexus.Service)
		// modify checks and may replace the input the interceptor sees. It returns the expected result.
		modify  func(*testing.T, *NexusStartOperationInput) string
		wantErr string
	}{
		{
			name: "named raw",
			register: func(_ *testing.T, s *nexus.Service) {
				s.MustRegister(nexus.NewSyncOperation("echo", rawEcho))
			},
			modify: replaceRaw,
		},
		{
			name: "named typed",
			register: func(_ *testing.T, s *nexus.Service) {
				s.MustRegister(nexus.NewSyncOperation("echo", func(_ context.Context, value string, _ nexus.StartOperationOptions) (any, error) {
					return value, nil
				}))
			},
			modify: func(t *testing.T, input *NexusStartOperationInput) string {
				require.Equal(t, "original", input.Input)
				input.Input = "intercepted"
				return "intercepted"
			},
		},
		{
			name: "temporal dynamic",
			register: func(t *testing.T, s *nexus.Service) {
				require.NoError(t, s.RegisterDynamic(&TemporalDynamicNexusOperation{nexus.NewSyncOperation("", lazyRawEcho)}))
			},
			modify: replaceRaw,
		},
		{
			name: "temporal dynamic with non-raw replacement",
			register: func(t *testing.T, s *nexus.Service) {
				require.NoError(t, s.RegisterDynamic(&TemporalDynamicNexusOperation{nexus.NewSyncOperation("", lazyRawEcho)}))
			},
			modify: func(_ *testing.T, input *NexusStartOperationInput) string {
				input.Input = "intercepted"
				return "intercepted"
			},
			wantErr: "dynamic Temporal operation input must be converter.RawValue after inbound interceptors, got string",
		},
		{
			name: "plain dynamic raw",
			register: func(t *testing.T, s *nexus.Service) {
				require.NoError(t, s.RegisterDynamic(nexus.NewSyncOperation("", lazyRawEcho)))
			},
			modify: observeLazy,
		},
		{
			name: "plain dynamic typed",
			register: func(t *testing.T, s *nexus.Service) {
				require.NoError(t, s.RegisterDynamic(nexus.NewSyncOperation("", lazyTypedEcho)))
			},
			modify: observeLazy,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zlib := converter.NewZlibCodec(converter.ZlibCodecOptions{AlwaysEncode: true})
			payload, err := converter.NewCodecDataConverter(dc, zlib).ToPayload("original")
			require.NoError(t, err)
			codec := &nexusDecodeOnlyCodec{PayloadCodec: zlib}

			service := nexus.NewService("tools")
			tc.register(t, service)
			var want string
			interceptor := &nexusInputInterceptor{modify: func(input *NexusStartOperationInput) {
				want = tc.modify(t, input)
			}}
			registry := nexus.NewServiceRegistry()
			registry.MustRegister(service)
			registry.Use(nexusMiddleware([]WorkerInterceptor{interceptor}, []*nexus.Service{service}))
			handler, err := registry.NewHandler()
			require.NoError(t, err)

			ctx := nexus.WithHandlerContext(t.Context(), nexus.HandlerInfo{Service: "tools", Operation: "echo"})
			result, err := handler.StartOperation(ctx, "tools", "echo", nexus.NewLazyValue(
				&payloadSerializer{converter: converter.NewCodecDataConverter(dc, codec), payload: payload},
				&nexus.Reader{ReadCloser: emptyReaderNopCloser},
			), nexus.StartOperationOptions{})
			require.NotEmpty(t, want, "interceptor did not run")
			require.Equal(t, 1, codec.decodes)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, result.(*nexus.HandlerStartOperationResultSync[any]).Value)
		})
	}
}
