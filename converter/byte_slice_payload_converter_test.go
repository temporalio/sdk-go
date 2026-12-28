package converter

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestByteSliceConverter(t *testing.T) {
	bc := NewByteSlicePayloadConverter()

	assert.Equal(t, bc.Encoding(), MetadataEncodingBinary)
	payload, err := bc.ToPayload(nil)
	assert.Nil(t, err)
	assert.Nil(t, payload)

	b := []byte("hello world")
	payload, err = bc.ToPayload(b)
	require.NoError(t, err)
	assert.Equal(t, string(payload.Metadata[MetadataEncoding]), MetadataEncodingBinary)
	assert.Equal(t, payload.Data, b)

	var gotBytes []byte
	var gotInterface any

	err = bc.FromPayload(payload, &gotBytes)
	require.NoError(t, err)
	assert.Equal(t, b, gotBytes)

	err = bc.FromPayload(payload, &gotInterface)
	require.NoError(t, err)
	assert.Equal(t, b, gotInterface)

	gotString := bc.ToString(payload)
	// base64 unpadded encodeing of "hello world"
	assert.Equal(t, "aGVsbG8gd29ybGQ", gotString)

	// error branches
	err = bc.FromPayload(payload, nil)
	assert.ErrorIs(t, err, ErrValuePtrIsNotPointer)

	var s string
	err = bc.FromPayload(payload, s)
	assert.ErrorIs(t, err, ErrValuePtrIsNotPointer)

	err = bc.FromPayload(payload, &s)
	assert.ErrorIs(t, err, ErrTypeIsNotByteSlice)
}

func TestByteSliceConverterNonEmptyInterface(t *testing.T) {
	bc := NewByteSlicePayloadConverter()
	payload, err := bc.ToPayload([]byte("hello world"))
	require.NoError(t, err)

	// []byte does not implement io.Reader, so decoding must return an error instead of panicking.
	var reader io.Reader
	require.NotPanics(t, func() { err = bc.FromPayload(payload, &reader) })
	assert.ErrorIs(t, err, ErrTypeIsNotByteSlice)
	assert.Nil(t, reader)

	// An interface that []byte satisfies is still filled in.
	var empty interface{}
	require.NoError(t, bc.FromPayload(payload, &empty))
	assert.Equal(t, []byte("hello world"), empty)
}
