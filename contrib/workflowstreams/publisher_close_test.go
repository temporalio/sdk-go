package workflowstreams

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
)

type blockingSignalClient struct {
	client.Client
	entered   chan struct{}
	release   chan struct{}
	mu        sync.Mutex
	signals   []PublishInput
	failFirst bool
}

func (f *blockingSignalClient) SignalWorkflow(ctx context.Context, _, _, _ string, arg any) error {
	select {
	case f.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.release:
		f.mu.Lock()
		f.signals = append(f.signals, arg.(PublishInput))
		fail := f.failFirst && len(f.signals) == 1
		f.mu.Unlock()
		if fail {
			return errors.New("uncertain delivery")
		}
		return nil
	}
}

func TestCloseDeadlineDuringFlush(t *testing.T) {
	for _, tc := range []struct {
		name       string
		background bool
		failFirst  bool
	}{
		{"background", true, false},
		{"background uncertain delivery", true, true},
		{"explicit", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &blockingSignalClient{entered: make(chan struct{}, 1), release: make(chan struct{}), failFirst: tc.failFirst}
				c := NewClient(f, "wf", Options{BatchInterval: time.Hour})
				c.Topic("first").Publish("a", tc.background)
				flushDone := make(chan error, 1)
				if !tc.background {
					go func() { flushDone <- c.Flush(context.Background()) }()
				}
				<-f.entered
				c.Topic("second").Publish("b", false)
				time.AfterFunc(100*time.Millisecond, func() { close(f.release) })
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
				defer cancel()
				start := time.Now()
				require.ErrorIs(t, c.Close(ctx), context.DeadlineExceeded)
				require.Equal(t, 10*time.Millisecond, time.Since(start))
				other := NewClient(&fakeClient{}, "other", Options{})
				other.Topic("t").Publish("independent", false)
				require.NoError(t, other.Close(context.Background()))
				if !tc.background {
					require.NoError(t, <-flushDone)
				}
				require.NoError(t, c.Close(context.Background()))
				require.NoError(t, c.Close(context.Background()))
				<-c.pub.done
				f.mu.Lock()
				defer f.mu.Unlock()
				if tc.failFirst {
					require.Len(t, f.signals, 3)
					require.Equal(t, f.signals[0], f.signals[1])
					f.signals = f.signals[1:]
				}
				require.Len(t, f.signals, 2)
				require.EqualValues(t, 1, f.signals[0].Sequence)
				require.EqualValues(t, 2, f.signals[1].Sequence)
				require.Equal(t, f.signals[0].PublisherID, f.signals[1].PublisherID)
				require.Equal(t, "a", decodeFirstItem(t, f.signals[0], 0))
				require.Equal(t, "b", decodeFirstItem(t, f.signals[1], 0))
			})
		})
	}
}
