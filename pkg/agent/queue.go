package agent

import (
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	eth2v1 "github.com/ethpandaops/go-eth2-client/api/v1"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
)

// queueItem is what every queued request carries regardless of which artifact
// it is for: the pending-set key its producer claimed, so the worker that
// finishes it releases exactly that claim rather than deriving the key a second
// time, and when it was accepted, so the wait ahead of a worker can be told
// apart from the time the worker itself spends.
type queueItem struct {
	key        string
	enqueuedAt time.Time
	// retries counts how many times the item has been set aside to retry later.
	retries int
}

func newQueueItem(key string) queueItem {
	return queueItem{key: key, enqueuedAt: time.Now()}
}

func (i *queueItem) claimKey() string { return i.key }

func (i *queueItem) acceptedAt() time.Time { return i.enqueuedAt }

// markRetry readies the item to go back on its queue after being set aside.
func (i *queueItem) markRetry() {
	i.retries++
	i.enqueuedAt = time.Now()
}

// queued is the shape every queue worker relies on, satisfied by embedding
// queueItem.
type queued interface {
	claimKey() string
	acceptedAt() time.Time
	markRetry()
}

type BeaconStateRequest struct {
	Slot phase0.Slot

	queueItem
}

type BeaconBlockRequest struct {
	Slot phase0.Slot

	queueItem
}

type ExecutionPayloadEnvelopeRequest struct {
	Slot phase0.Slot

	queueItem
}

type BeaconBadBlockRequest struct {
	Path string

	queueItem
}

type BeaconBadBlobRequest struct {
	Path string

	queueItem
}

// ExecutionBlockTraceRequest identifies the beacon block whose execution
// payload should be traced. It carries no execution block hash or number:
// resolving those can block on a builder revealing a payload, so it happens on
// the queue worker rather than in the beacon event callback that queues it.
type ExecutionBlockTraceRequest struct {
	BlockID string

	queueItem
}

type ExecutionBadBlockRequest struct {
	queueItem
}

// enqueue hands an item to a queue, giving up if the agent is shutting down.
// The queues block when full, so without the cancellation case a shutdown would
// be held open by whichever producer happened to be mid-send. It reports
// whether the item was accepted.
func enqueue[T any](ctx context.Context, queue chan<- T, item T) bool {
	select {
	case queue <- item:
		return true
	case <-ctx.Done():
		return false
	}
}

// drainQueue runs handler over a queue until it closes or the agent is shutting
// down. Cancellation is checked ahead of the queue so a backlog cannot hold a
// shutdown open: anything left behind is re-derived from the chain next time
// there is a reason to.
func drainQueue[T any](ctx context.Context, queue <-chan T, handler func(item T)) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		select {
		case <-ctx.Done():
			return
		case item, ok := <-queue:
			if !ok {
				return
			}

			handler(item)
		}
	}
}

func (s *agent) enqueueBeaconState(ctx context.Context, slot phase0.Slot) {
	if !s.Config.Ethereum.Features.GetFetchBeaconState() || !s.allowArtifact(BeaconStateQueue) {
		return
	}

	// A collision here means a reorg (or a second block at this slot) asked for
	// bytes the pending item may have resolved too early, so the item is marked
	// to run again rather than dropped.
	key := pendingKey(BeaconStateQueue, slotIdentifier(slot))
	if !s.claimQueueItem(BeaconStateQueue, key, true) {
		return
	}

	if !enqueue(ctx, s.beaconStateQueue, &BeaconStateRequest{Slot: slot, queueItem: newQueueItem(key)}) {
		s.releaseQueueItem(key)
	}
}

// enqueueEpochStartState asks for the state at the start of the slot's epoch, the epoch's
// checkpoint state, when slot holds the first block the agent has seen in that epoch and sits
// after the start. An empty start slot raises no block event of its own, so without this the
// checkpoint state of such an epoch would never be fetched.
func (s *agent) enqueueEpochStartState(ctx context.Context, slot phase0.Slot) {
	spec, err := s.node.Beacon().Node().Spec()
	if err != nil {
		s.log.WithError(err).Warn("Failed to get the spec to find the epoch start slot")

		return
	}

	if start, ok := s.epochStarts.claim(slot, spec.SlotsPerEpoch); ok {
		s.enqueueBeaconState(ctx, start)
	}
}

// enqueueReorgedEpochStartState asks again for the checkpoint state of the new head's epoch.
// The reorg may have replaced the epoch's start slot, and the event's depth cannot tell: clients
// measure it differently, and it counts back from the old head, whose slot the event lacks. An
// unchanged start state costs only the "already indexed" check.
func (s *agent) enqueueReorgedEpochStartState(ctx context.Context, chainReorg *eth2v1.ChainReorgEvent) {
	spec, err := s.node.Beacon().Node().Spec()
	if err != nil {
		s.log.WithError(err).Warn("Failed to get the spec to find the epoch start slot")

		return
	}

	s.enqueueBeaconState(ctx, chainReorg.Slot-chainReorg.Slot%spec.SlotsPerEpoch)
}

// epochStarts remembers the latest epoch the agent has seen a block in, stored as epoch + 1 so
// that zero means none.
type epochStarts struct {
	latest atomic.Uint64
}

// claim returns the start slot of slot's epoch when slot is the first block seen in an epoch
// later than any seen before and is not itself the start slot.
func (e *epochStarts) claim(slot, slotsPerEpoch phase0.Slot) (phase0.Slot, bool) {
	epoch := uint64(slot / slotsPerEpoch)

	for {
		seen := e.latest.Load()
		if seen > epoch {
			return 0, false
		}

		if e.latest.CompareAndSwap(seen, epoch+1) {
			break
		}
	}

	start := slot - slot%slotsPerEpoch

	return start, start != slot
}

func (s *agent) enqueueBeaconBlock(ctx context.Context, slot phase0.Slot) {
	if !s.Config.Ethereum.Features.GetFetchBeaconBlock() || !s.allowArtifact(BeaconBlockQueue) {
		return
	}

	key := pendingKey(BeaconBlockQueue, slotIdentifier(slot))
	if !s.claimQueueItem(BeaconBlockQueue, key, true) {
		return
	}

	if !enqueue(ctx, s.beaconBlockQueue, &BeaconBlockRequest{Slot: slot, queueItem: newQueueItem(key)}) {
		s.releaseQueueItem(key)
	}
}

func (s *agent) enqueueExecutionPayloadEnvelope(ctx context.Context, slot phase0.Slot) {
	if !s.Config.Ethereum.Features.GetFetchExecutionPayloadEnvelope() || !s.allowArtifact(ExecutionPayloadEnvelopeQueue) {
		return
	}

	key := pendingKey(ExecutionPayloadEnvelopeQueue, slotIdentifier(slot))
	if !s.claimQueueItem(ExecutionPayloadEnvelopeQueue, key, true) {
		return
	}

	if !enqueue(ctx, s.executionPayloadEnvelopeQueue, &ExecutionPayloadEnvelopeRequest{Slot: slot, queueItem: newQueueItem(key)}) {
		s.releaseQueueItem(key)
	}
}

func (s *agent) enqueueBeaconBadBlock(ctx context.Context, path string) {
	if !s.Config.Ethereum.Features.GetFetchBeaconBadBlock() {
		return
	}

	// A colliding scan carries nothing the pending one does not, so it is a
	// plain duplicate rather than a redo.
	key := pendingKey(BeaconBadBlockQueue, path)
	if !s.claimQueueItem(BeaconBadBlockQueue, key, false) {
		return
	}

	if !enqueue(ctx, s.beaconBadBlockQueue, &BeaconBadBlockRequest{Path: path, queueItem: newQueueItem(key)}) {
		s.releaseQueueItem(key)
	}
}

func (s *agent) enqueueBeaconBadBlob(ctx context.Context, path string) {
	if !s.Config.Ethereum.Features.GetFetchBeaconBadBlob() {
		return
	}

	key := pendingKey(BeaconBadBlobQueue, path)
	if !s.claimQueueItem(BeaconBadBlobQueue, key, false) {
		return
	}

	if !enqueue(ctx, s.beaconBadBlobQueue, &BeaconBadBlobRequest{Path: path, queueItem: newQueueItem(key)}) {
		s.releaseQueueItem(key)
	}
}

func (s *agent) enqueueExecutionBlockTrace(ctx context.Context, blockID string) {
	if !s.Config.Ethereum.Features.GetFetchExecutionBlockTrace() || !s.allowArtifact(ExecutionBlockTraceQueue) {
		return
	}

	key := pendingKey(ExecutionBlockTraceQueue, blockID)
	if !s.claimQueueItem(ExecutionBlockTraceQueue, key, true) {
		return
	}

	if !enqueue(ctx, s.executionBlockTraceQueue, &ExecutionBlockTraceRequest{BlockID: blockID, queueItem: newQueueItem(key)}) {
		s.releaseQueueItem(key)
	}
}

func (s *agent) enqueueExecutionBadBlock(ctx context.Context) {
	if !s.Config.Ethereum.Features.GetFetchExecutionBadBlock() {
		return
	}

	// The execution node only ever reports its current bad blocks, so there is
	// one item to have outstanding, not one per identifier.
	key := pendingKey(ExecutionBadBlockQueue, "")
	if !s.claimQueueItem(ExecutionBadBlockQueue, key, false) {
		return
	}

	if !enqueue(ctx, s.executionBadBlockQueue, &ExecutionBadBlockRequest{queueItem: newQueueItem(key)}) {
		s.releaseQueueItem(key)
	}
}

func slotIdentifier(slot phase0.Slot) string {
	return strconv.FormatUint(uint64(slot), 10)
}

// runWorker drains a queue and accounts for every item it takes out of it: the
// claim released, the wait it served before a worker was free, and the time the
// worker then spent on it. The accounting lives here rather than in the handlers
// so an item that is dropped, skipped or abandoned half way is measured the same
// as one that succeeded — a handler that returns early is exactly the case the
// numbers need to include.
//
// Releasing the claim can report that a reorg asked for the item again while it
// was held; requeue then puts it back through the normal claim path, once. It
// runs off the worker because the queue can be full, and the worker blocking on
// a send into the queue it alone drains would deadlock it.
//
// A non-zero handle result retries the item after that delay, with its claim released meanwhile.
func runWorker[T queued](ctx context.Context, s *agent, kind Queue, queue chan T, requeue func(item T), handle func(item T) time.Duration) {
	drainQueue(ctx, queue, func(item T) {
		var retryIn time.Duration

		defer func() {
			redo := s.releaseQueueItem(item.claimKey())

			switch {
			case redo && requeue != nil:
				// A fresh run re-resolves everything a retry would have.
				s.workers.Go(func() { requeue(item) })
			case retryIn > 0:
				retryLater(ctx, s, kind, queue, item, retryIn)
			}
		}()

		s.metrics.SetQueueSize(kind, len(queue), s.Config.Name)
		s.metrics.ObserveQueueWaitTime(kind, time.Since(item.acceptedAt()), s.Config.Name)

		start := time.Now()

		defer func() {
			s.metrics.ObserveQueueItemProcessingTime(kind, time.Since(start), s.Config.Name)
		}()

		retryIn = handle(item)
	})
}

func (s *agent) processBeaconStateQueue(ctx context.Context) {
	if !s.Config.Ethereum.Features.GetFetchBeaconState() {
		return
	}

	requeue := func(stateRequest *BeaconStateRequest) {
		s.enqueueBeaconState(ctx, stateRequest.Slot)
	}

	runWorker(ctx, s, BeaconStateQueue, s.beaconStateQueue, requeue, func(stateRequest *BeaconStateRequest) time.Duration {
		_, nowEpoch, err := s.node.Beacon().Metadata().Wallclock().Now()
		if err != nil {
			s.log.WithError(err).Error("Failed to get current time")

			return 0
		}

		targetEpoch := s.node.Beacon().Metadata().Wallclock().Epochs().FromSlot(uint64(stateRequest.Slot))
		targetEpochNumber := targetEpoch.Number()

		logCtx := s.log.WithField("slot", stateRequest.Slot)

		// If the slot is older than the allowed number of epochs we'll skip it.
		if nowEpoch.Number()-targetEpochNumber > s.Config.Ethereum.BeaconStateAgeThresholdEpochs {
			s.metrics.IncrementItemSkipped(BeaconStateQueue, s.Config.Name)
			s.metrics.IncrementItemDropped(BeaconStateQueue, s.Config.Name, dropReasonStale)

			return 0
		}

		retry := retryPolicy{retries: stateRequest.retries}

		return s.runQueueItem(ctx, BeaconStateQueue, logCtx, retry, func(ctx context.Context) error {
			return s.fetchAndIndexBeaconState(ctx, stateRequest.Slot)
		})
	})
}

func (s *agent) processBeaconBlockQueue(ctx context.Context) {
	if !s.Config.Ethereum.Features.GetFetchBeaconBlock() {
		return
	}

	requeue := func(blockRequest *BeaconBlockRequest) {
		s.enqueueBeaconBlock(ctx, blockRequest.Slot)
	}

	runWorker(ctx, s, BeaconBlockQueue, s.beaconBlockQueue, requeue, func(blockRequest *BeaconBlockRequest) time.Duration {
		logCtx := s.log.WithField("slot", blockRequest.Slot)
		retry := retryPolicy{retries: blockRequest.retries}

		return s.runQueueItem(ctx, BeaconBlockQueue, logCtx, retry, func(ctx context.Context) error {
			return s.fetchAndIndexBeaconBlock(ctx, blockRequest.Slot)
		})
	})
}

func (s *agent) processExecutionPayloadEnvelopeQueue(ctx context.Context) {
	if !s.Config.Ethereum.Features.GetFetchExecutionPayloadEnvelope() {
		return
	}

	requeue := func(envelopeRequest *ExecutionPayloadEnvelopeRequest) {
		s.enqueueExecutionPayloadEnvelope(ctx, envelopeRequest.Slot)
	}

	runWorker(ctx, s, ExecutionPayloadEnvelopeQueue, s.executionPayloadEnvelopeQueue, requeue, func(envelopeRequest *ExecutionPayloadEnvelopeRequest) time.Duration {
		logCtx := s.log.WithField("slot", envelopeRequest.Slot)
		retry := retryPolicy{
			retries:  envelopeRequest.retries,
			revealBy: revealDeadline(s.node.Beacon().Metadata().Wallclock(), envelopeRequest.Slot),
		}

		return s.runQueueItem(ctx, ExecutionPayloadEnvelopeQueue, logCtx, retry, func(ctx context.Context) error {
			return s.fetchAndIndexExecutionPayloadEnvelope(ctx, envelopeRequest.Slot)
		})
	})
}

func (s *agent) processBeaconBadBlockQueue(ctx context.Context) {
	if !s.Config.Ethereum.Features.GetFetchBeaconBadBlock() {
		return
	}

	runWorker(ctx, s, BeaconBadBlockQueue, s.beaconBadBlockQueue, nil, func(badBlockRequest *BeaconBadBlockRequest) time.Duration {
		if err := s.fetchAndIndexBeaconBadBlocks(ctx, badBlockRequest.Path); err != nil {
			s.log.
				WithError(err).
				Error("Failed to fetch and index beacon bad blocks")
		}

		return 0
	})
}

func (s *agent) processBeaconBadBlobQueue(ctx context.Context) {
	if !s.Config.Ethereum.Features.GetFetchBeaconBadBlob() {
		return
	}

	runWorker(ctx, s, BeaconBadBlobQueue, s.beaconBadBlobQueue, nil, func(badBlobRequest *BeaconBadBlobRequest) time.Duration {
		if err := s.fetchAndIndexBeaconBadBlobs(ctx, badBlobRequest.Path); err != nil {
			s.log.
				WithError(err).
				Error("Failed to fetch and index beacon bad blobs")
		}

		return 0
	})
}

func (s *agent) processExecutionBlockTraceQueue(ctx context.Context) {
	if !s.Config.Ethereum.Features.GetFetchExecutionBlockTrace() {
		return
	}

	requeue := func(traceRequest *ExecutionBlockTraceRequest) {
		s.enqueueExecutionBlockTrace(ctx, traceRequest.BlockID)
	}

	runWorker(ctx, s, ExecutionBlockTraceQueue, s.executionBlockTraceQueue, requeue, func(traceRequest *ExecutionBlockTraceRequest) time.Duration {
		logCtx := s.log.WithField("block_id", traceRequest.BlockID)
		retry := retryPolicy{retries: traceRequest.retries}

		return s.runQueueItem(ctx, ExecutionBlockTraceQueue, logCtx, retry, func(ctx context.Context) error {
			blockHash, blockNumber, err := s.resolveExecutionBlock(ctx, traceRequest.BlockID)
			if err != nil {
				return err
			}

			if s.executionBlockTraceStale(ctx, blockNumber) {
				return fmt.Errorf("%w: execution block %d", errItemStale, blockNumber)
			}

			return s.fetchAndIndexExecutionBlockTrace(ctx, blockNumber, blockHash)
		})
	})
}

func (s *agent) processExecutionBadBlockQueue(ctx context.Context) {
	if !s.Config.Ethereum.Features.GetFetchExecutionBadBlock() {
		return
	}

	runWorker(ctx, s, ExecutionBadBlockQueue, s.executionBadBlockQueue, nil, func(_ *ExecutionBadBlockRequest) time.Duration {
		if err := s.fetchAndIndexExecutionBadBlocks(ctx); err != nil {
			s.log.
				WithError(err).
				Error("Failed to fetch and index execution bad blocks")
		}

		return 0
	})
}
