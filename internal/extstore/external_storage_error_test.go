package extstore

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
)

type failingCodec struct{ err error }

func (c failingCodec) Encode([]*commonpb.Payload) ([]*commonpb.Payload, error) { return nil, c.err }

func (c failingCodec) Decode([]*commonpb.Payload) ([]*commonpb.Payload, error) { return nil, c.err }

func TestVisitorFailuresAreExternalStorageErrors(t *testing.T) {
	driverErr := errors.New("storage unavailable")

	tests := []struct {
		name  string
		visit func(t *testing.T) error
		cause error
	}{
		{
			name: "store",
			visit: func(t *testing.T) error {
				driver := newTestDriver("d")
				driver.storeErr = driverErr
				params, err := ExternalStorageToParams(ExternalStorage{Drivers: []StorageDriver{driver}, PayloadSizeThreshold: 1})
				require.NoError(t, err)
				_, err = visitPayloads(t.Context(), NewExternalStorageVisitor(params), []*commonpb.Payload{makePayload(t, "x")})
				return err
			},
			cause: driverErr,
		},
		{
			name: "driver selector",
			visit: func(t *testing.T) error {
				params, err := ExternalStorageToParams(ExternalStorage{
					Drivers: []StorageDriver{newTestDriver("d")},
					DriverSelector: &funcDriverSelector{fn: func(StorageDriverSelectContext, *commonpb.Payload) (StorageDriver, error) {
						return nil, driverErr
					}},
					PayloadSizeThreshold: 1,
				})
				require.NoError(t, err)
				_, err = visitPayloads(t.Context(), NewExternalStorageVisitor(params), []*commonpb.Payload{makePayload(t, "x")})
				return err
			},
			cause: driverErr,
		},
		{
			name: "retrieve",
			visit: func(t *testing.T) error {
				driver := newTestDriver("d")
				driver.retrieveErr = driverErr
				params, err := ExternalStorageToParams(ExternalStorage{Drivers: []StorageDriver{driver}, PayloadSizeThreshold: 1})
				require.NoError(t, err)
				refs, err := visitPayloads(t.Context(), NewExternalStorageVisitor(params), []*commonpb.Payload{makePayload(t, "x")})
				require.NoError(t, err)
				_, err = visitPayloads(t.Context(), NewExternalRetrievalVisitor(params), refs)
				return err
			},
			cause: driverErr,
		},
		{
			name: "retrieve without storage configured",
			visit: func(t *testing.T) error {
				_, err := visitPayloads(t.Context(), NewExternalRetrievalVisitor(StorageParameters{}), []*commonpb.Payload{makeReference(t, 512)})
				return err
			},
			cause: errStorageNotConfigured,
		},
		{
			name: "encode reference",
			visit: func(t *testing.T) error {
				_, err := visitPayloads(t.Context(), NewReferenceEncodingVisitor(codecProvider(failingCodec{err: driverErr})), []*commonpb.Payload{makeReference(t, 512)})
				return err
			},
			cause: driverErr,
		},
		{
			name: "decode reference",
			visit: func(t *testing.T) error {
				encoded, err := visitPayloads(t.Context(), NewReferenceEncodingVisitor(codecProvider(&wrapCodec{})), []*commonpb.Payload{makeReference(t, 512)})
				require.NoError(t, err)
				_, err = visitPayloads(t.Context(), NewReferenceDecodingVisitor(storageParams(t), codecProvider(failingCodec{err: driverErr})), encoded)
				return err
			},
			cause: driverErr,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.visit(t)
			var storageErr *ExternalStorageError
			require.ErrorAs(t, err, &storageErr)
			require.ErrorIs(t, err, tt.cause)
		})
	}
}
