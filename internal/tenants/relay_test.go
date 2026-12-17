package tenants

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeOutboxRepository struct {
	mu       sync.Mutex
	messages []OutboxMessage
	acked    []string
	failures []recordedOutboxFailure
	ackErr   error
}

type recordedOutboxFailure struct {
	id         string
	claimToken uuid.UUID
	message    string
	retryAfter time.Duration
}

func (r *fakeOutboxRepository) ClaimOutboxMessages(
	_ context.Context,
	limit int,
	_ time.Duration,
) ([]OutboxMessage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if limit < len(r.messages) {
		return append([]OutboxMessage(nil), r.messages[:limit]...), nil
	}

	return append([]OutboxMessage(nil), r.messages...), nil
}

func (r *fakeOutboxRepository) AcknowledgeOutboxMessage(
	_ context.Context,
	id string,
	_ uuid.UUID,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.ackErr != nil {
		return r.ackErr
	}

	r.acked = append(r.acked, id)
	return nil
}

func (r *fakeOutboxRepository) RecordOutboxFailure(
	_ context.Context,
	id string,
	claimToken uuid.UUID,
	message string,
	retryAfter time.Duration,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.failures = append(r.failures, recordedOutboxFailure{
		id:         id,
		claimToken: claimToken,
		message:    message,
		retryAfter: retryAfter,
	})

	return nil
}

type fakeInvitationPublisher struct {
	active atomic.Int32
	max    atomic.Int32
	calls  atomic.Int32

	delay  time.Duration
	failID string
}

func (p *fakeInvitationPublisher) PublishInvitation(
	ctx context.Context,
	messageID string,
	_ []byte,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	active := p.active.Add(1)
	defer p.active.Add(-1)

	for {
		max := p.max.Load()
		if active <= max || p.max.CompareAndSwap(max, active) {
			break
		}
	}

	p.calls.Add(1)

	if p.delay > 0 {
		time.Sleep(p.delay)
	}

	if messageID == p.failID {
		return errors.New("simulated publish failure")
	}

	return nil
}

func makeOutboxMessages(count int) []OutboxMessage {
	messages := make([]OutboxMessage, count)

	for i := range messages {
		messages[i] = OutboxMessage{
			ID:         fmt.Sprintf("message-%d", i),
			Payload:    []byte(fmt.Sprintf(`{"id":%d}`, i)),
			Attempts:   0,
			ClaimToken: uuid.New(),
		}
	}

	return messages
}

func TestOutboxRelayDrainProcessesBatchWithBoundedConcurrency(t *testing.T) {
	const batchSize = 50

	repo := &fakeOutboxRepository{
		messages: makeOutboxMessages(batchSize),
	}

	publisher := &fakeInvitationPublisher{
		delay: 20 * time.Millisecond,
	}

	relay := &OutboxRelay{
		repo:      repo,
		publisher: publisher,
		batch:     batchSize,
	}

	if err := relay.drain(context.Background()); err != nil {
		t.Fatalf("drain returned error: %v", err)
	}

	if got := publisher.calls.Load(); got != batchSize {
		t.Errorf("publisher calls = %d, want %d", got, batchSize)
	}

	if got := publisher.max.Load(); got != 10 {
		t.Errorf("maximum concurrent publishes = %d, want 10", got)
	}

	if got := len(repo.acked); got != batchSize {
		t.Errorf("acknowledged messages = %d, want %d", got, batchSize)
	}

	if got := len(repo.failures); got != 0 {
		t.Errorf("recorded failures = %d, want 0", got)
	}
}

func TestOutboxRelayPublishFailureRecordsRetryAndContinues(t *testing.T) {
	messages := makeOutboxMessages(3)

	repo := &fakeOutboxRepository{
		messages: messages,
	}

	publisher := &fakeInvitationPublisher{
		failID: "message-1",
	}

	relay := &OutboxRelay{
		repo:      repo,
		publisher: publisher,
		batch:     len(messages),
	}

	if err := relay.drain(context.Background()); err != nil {
		t.Fatalf("drain returned error: %v", err)
	}

	if got := publisher.calls.Load(); got != 3 {
		t.Errorf("publisher calls = %d, want 3", got)
	}

	repo.mu.Lock()
	defer repo.mu.Unlock()

	if got := len(repo.acked); got != 2 {
		t.Errorf("acknowledged messages = %d, want 2", got)
	}

	if got := len(repo.failures); got != 1 {
		t.Fatalf("recorded failures = %d, want 1", got)
	}

	failure := repo.failures[0]

	if failure.id != "message-1" {
		t.Errorf("failed message ID = %q, want %q", failure.id, "message-1")
	}

	if failure.claimToken != messages[1].ClaimToken {
		t.Error("failure was recorded with the wrong claim token")
	}

	if failure.message != "simulated publish failure" {
		t.Errorf("failure message = %q", failure.message)
	}

	if failure.retryAfter != time.Second {
		t.Errorf("retry delay = %s, want 1s", failure.retryAfter)
	}
}

func TestOutboxRelayReturnsAcknowledgementFailure(t *testing.T) {
	ackErr := errors.New("simulated database acknowledgement failure")

	repo := &fakeOutboxRepository{
		messages: makeOutboxMessages(1),
		ackErr:   ackErr,
	}

	publisher := &fakeInvitationPublisher{}

	relay := &OutboxRelay{
		repo:      repo,
		publisher: publisher,
		batch:     1,
	}

	err := relay.drain(context.Background())

	if !errors.Is(err, ackErr) {
		t.Fatalf("drain error = %v, want wrapped acknowledgement error", err)
	}

	if got := publisher.calls.Load(); got != 1 {
		t.Errorf("publisher calls = %d, want 1", got)
	}

	if got := len(repo.acked); got != 0 {
		t.Errorf("acknowledged messages = %d, want 0", got)
	}
}
