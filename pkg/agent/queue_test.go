package agent

import (
	"context"
	"testing"
	"time"

	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// A histogram series only exists once something has been observed into it, and
// every test here uses an agent name of its own, so a new series appearing is
// proof that the item was measured.

func TestRunWorkerMeasuresAnItemTheHandlerGaveUpOn(t *testing.T) {
	s := newQueueTestAgent("worker-drop", 4)

	waits := testutil.CollectAndCount(s.metrics.queueWaitTime)
	processing := testutil.CollectAndCount(s.metrics.queueItemProcessingTime)

	ctx, cancel := context.WithCancel(context.Background())

	s.beaconStateQueue <- &BeaconStateRequest{Slot: 3, queueItem: newQueueItem(pendingKey(BeaconStateQueue, "3"))}

	runWorker(ctx, s, BeaconStateQueue, s.beaconStateQueue, nil, func(*BeaconStateRequest) time.Duration {
		// A handler that returns without doing the work is the case the timing
		// used to miss entirely.
		cancel()

		return 0
	})

	require.Equal(t, waits+1, testutil.CollectAndCount(s.metrics.queueWaitTime))
	require.Equal(t, processing+1, testutil.CollectAndCount(s.metrics.queueItemProcessingTime))
}

func TestRunWorkerReleasesTheClaimWhateverHappens(t *testing.T) {
	s := newQueueTestAgent("worker-release", 4)

	ctx, cancel := context.WithCancel(context.Background())

	key := pendingKey(BeaconStateQueue, "9")
	require.True(t, s.pending.claim(key, false))

	s.beaconStateQueue <- &BeaconStateRequest{Slot: 9, queueItem: newQueueItem(key)}

	runWorker(ctx, s, BeaconStateQueue, s.beaconStateQueue, nil, func(*BeaconStateRequest) time.Duration {
		cancel()

		return 0
	})

	require.True(t, s.pending.claim(key, false), "an item the worker gave up on must still release its claim")
}

func TestEpochStartsAsksForAStartSlotOncePerEpoch(t *testing.T) {
	var starts epochStarts

	steps := []struct {
		slot      phase0.Slot
		wantStart phase0.Slot
		want      bool
	}{
		{slot: 64, want: false},
		{slot: 65, want: false},
		{slot: 99, wantStart: 96, want: true},
		{slot: 100, want: false},
		{slot: 70, want: false},
		{slot: 128, want: false},
		{slot: 161, wantStart: 160, want: true},
	}

	for _, step := range steps {
		start, ok := starts.claim(step.slot, 32)
		require.Equal(t, step.want, ok, "slot %d", step.slot)

		if step.want {
			require.Equal(t, step.wantStart, start, "slot %d", step.slot)
		}
	}
}
