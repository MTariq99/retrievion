package tenants

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

func openOutboxTestDB(t *testing.T) (*sql.DB, context.Context) {
	t.Helper()

	dsn := os.Getenv("RETRIEVION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set RETRIEVION_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open PostgreSQL: %v", err)
	}

	db.SetMaxOpenConns(10)

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close PostgreSQL: %v", err)
		}
	})

	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping PostgreSQL: %v", err)
	}

	return db, ctx
}

func insertOutboxFixture(t *testing.T, db *sql.DB, ctx context.Context, count int) []uuid.UUID {
	t.Helper()

	ids := make([]uuid.UUID, 0, count)

	for i := 0; i < count; i++ {
		id := uuid.New()

		_, err := db.ExecContext(
			ctx,
			`INSERT INTO outbox_messages (id, kind, payload)
			 VALUES ($1, $2, $3)`,
			id,
			"invitation",
			[]byte(fmt.Sprintf("payload-%d", i)),
		)
		if err != nil {
			t.Fatalf("insert outbox fixture: %v", err)
		}

		ids = append(ids, id)
	}

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		for _, id := range ids {
			if _, err := db.ExecContext(
				cleanupCtx,
				`DELETE FROM outbox_messages WHERE id = $1`,
				id,
			); err != nil {
				t.Errorf("delete outbox fixture %s: %v", id, err)
			}
		}
	})

	return ids
}

func TestClaimOutboxMessagesPostgres(t *testing.T) {
	db, ctx := openOutboxTestDB(t)
	repo := NewTanantRepository(db)

	ids := insertOutboxFixture(t, db, ctx, 2)

	messages, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
	if err != nil {
		t.Fatalf("claim messages: %v", err)
	}

	if len(messages) != 1 {
		t.Fatalf("claimed %d messages, want 1", len(messages))
	}

	if messages[0].ID != ids[0].String() && messages[0].ID != ids[1].String() {
		t.Fatalf("claimed unexpected message ID %q", messages[0].ID)
	}

	if messages[0].ClaimToken == uuid.Nil {
		t.Fatal("claim token must not be nil")
	}

	if messages[0].Attempts != 0 {
		t.Errorf("attempts = %d, want 0", messages[0].Attempts)
	}

	if len(messages[0].Payload) == 0 {
		t.Error("claimed payload is empty")
	}
}

func TestConcurrentClaimOutboxMessagesPostgres(t *testing.T) {
	db, ctx := openOutboxTestDB(t)
	repo := NewTanantRepository(db)

	insertOutboxFixture(t, db, ctx, 10)

	type result struct {
		messages []OutboxMessage
		err      error
	}

	results := make(chan result, 2)
	var wg sync.WaitGroup

	for i := 0; i < 2; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			messages, err := repo.ClaimOutboxMessages(ctx, 5, time.Minute)
			results <- result{messages: messages, err: err}
		}()
	}

	wg.Wait()
	close(results)

	claimed := make(map[string]struct{})

	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent claim: %v", result.err)
		}

		for _, message := range result.messages {
			if _, exists := claimed[message.ID]; exists {
				t.Fatalf("message %s was claimed more than once", message.ID)
			}
			claimed[message.ID] = struct{}{}
		}
	}

	if len(claimed) != 10 {
		t.Fatalf("claimed %d unique messages, want 10", len(claimed))
	}
}

func TestAcknowledgeOutboxMessagePostgres(t *testing.T) {
	db, ctx := openOutboxTestDB(t)
	repo := NewTanantRepository(db)

	ids := insertOutboxFixture(t, db, ctx, 1)

	messages, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
	if err != nil {
		t.Fatalf("claim message: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("claimed %d messages, want 1", len(messages))
	}

	message := messages[0]

	wrongToken := uuid.New()
	err = repo.AcknowledgeOutboxMessage(ctx, message.ID, wrongToken)
	if !errors.Is(err, ErrOutboxClaimLost) {
		t.Fatalf("wrong-token acknowledgement error = %v, want ErrOutboxClaimLost", err)
	}

	var exists bool
	if err := db.QueryRowContext(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM outbox_messages WHERE id = $1)`,
		ids[0],
	).Scan(&exists); err != nil {
		t.Fatalf("check message after wrong-token acknowledgement: %v", err)
	}
	if !exists {
		t.Fatal("wrong token deleted the outbox message")
	}

	if err := repo.AcknowledgeOutboxMessage(ctx, message.ID, message.ClaimToken); err != nil {
		t.Fatalf("acknowledge with correct token: %v", err)
	}

	if err := db.QueryRowContext(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM outbox_messages WHERE id = $1)`,
		ids[0],
	).Scan(&exists); err != nil {
		t.Fatalf("check message after acknowledgement: %v", err)
	}
	if exists {
		t.Fatal("correct acknowledgement did not delete the message")
	}
}

func TestExpiredOutboxLeaseCanBeReclaimedPostgres(t *testing.T) {
	db, ctx := openOutboxTestDB(t)
	repo := NewTanantRepository(db)

	ids := insertOutboxFixture(t, db, ctx, 1)

	firstClaim, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if len(firstClaim) != 1 {
		t.Fatalf("first claim returned %d messages, want 1", len(firstClaim))
	}

	_, err = db.ExecContext(
		ctx,
		`UPDATE outbox_messages
		 SET locked_until = now() - interval '1 second'
		 WHERE id = $1`,
		ids[0],
	)
	if err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	secondClaim, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if len(secondClaim) != 1 {
		t.Fatalf("second claim returned %d messages, want 1", len(secondClaim))
	}

	if secondClaim[0].ID != firstClaim[0].ID {
		t.Fatalf("reclaimed ID = %s, want %s", secondClaim[0].ID, firstClaim[0].ID)
	}

	if secondClaim[0].ClaimToken == firstClaim[0].ClaimToken {
		t.Fatal("reclaimed message retained its old claim token")
	}
}

func TestRecordOutboxFailurePostgres(t *testing.T) {
	db, ctx := openOutboxTestDB(t)
	repo := NewTanantRepository(db)

	ids := insertOutboxFixture(t, db, ctx, 1)

	messages, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
	if err != nil {
		t.Fatalf("claim message: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("claimed %d messages, want 1", len(messages))
	}

	const failureMessage = "temporary broker failure"
	const retryAfter = 30 * time.Second

	if err := repo.RecordOutboxFailure(
		ctx,
		messages[0].ID,
		messages[0].ClaimToken,
		failureMessage,
		retryAfter,
	); err != nil {
		t.Fatalf("record failure: %v", err)
	}

	var attempts int
	var lastError string
	var nextAttempt time.Time
	var lockedUntil sql.NullTime
	var claimToken uuid.NullUUID
	var status string

	err = db.QueryRowContext(
		ctx,
		`SELECT attempts, last_error, next_attempt_at, locked_until, claim_token, status
		FROM outbox_messages
		WHERE id = $1`,
		ids[0],
	).Scan(&attempts, &lastError, &nextAttempt, &lockedUntil, &claimToken, &status)
	if err != nil {
		t.Fatalf("read failed message: %v", err)
	}
	if status != "pending" {
		t.Errorf("status = %q, want pending", status)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
	if lastError != failureMessage {
		t.Errorf("last_error = %q, want %q", lastError, failureMessage)
	}
	if !nextAttempt.After(time.Now()) {
		t.Errorf("next_attempt_at %v is not in the future", nextAttempt)
	}
	if lockedUntil.Valid {
		t.Error("locked_until should be NULL after recording failure")
	}
	if claimToken.Valid {
		t.Error("claim_token should be NULL after recording failure")
	}

	// A message must not be claimable before its retry time.
	earlyClaim, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
	if err != nil {
		t.Fatalf("claim before retry time: %v", err)
	}
	if len(earlyClaim) != 0 {
		t.Fatal("message was claimed before next_attempt_at")
	}

	// Move the retry time into the past to avoid sleeping in the test.
	if _, err := db.ExecContext(
		ctx,
		`UPDATE outbox_messages
		 SET next_attempt_at = now() - interval '1 second'
		 WHERE id = $1`,
		ids[0],
	); err != nil {
		t.Fatalf("make retry due: %v", err)
	}

	retryClaim, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
	if err != nil {
		t.Fatalf("claim retry: %v", err)
	}
	if len(retryClaim) != 1 {
		t.Fatalf("retry claim returned %d messages, want 1", len(retryClaim))
	}
	if retryClaim[0].Attempts != 1 {
		t.Errorf("retry attempts = %d, want 1", retryClaim[0].Attempts)
	}
}

func TestRecordOutboxFailureDeadLettersAfterMaxAttemptsPostgres(t *testing.T) {
	db, ctx := openOutboxTestDB(t)
	repo := NewTanantRepository(db)

	ids := insertOutboxFixture(t, db, ctx, 1)

	const failureMessage = "permanent broker failure"

	for attempt := 1; attempt <= maxOutboxAttempts; attempt++ {
		messages, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
		if err != nil {
			t.Fatalf("claim attempt %d: %v", attempt, err)
		}

		if len(messages) != 1 {
			t.Fatalf(
				"claim attempt %d returned %d messages, want 1",
				attempt,
				len(messages),
			)
		}

		if messages[0].Attempts != attempt-1 {
			t.Fatalf(
				"attempts before failure %d = %d, want %d",
				attempt,
				messages[0].Attempts,
				attempt-1,
			)
		}

		if err := repo.RecordOutboxFailure(
			ctx,
			messages[0].ID,
			messages[0].ClaimToken,
			failureMessage,
			time.Second,
		); err != nil {
			t.Fatalf("record failure %d: %v", attempt, err)
		}

		if attempt < maxOutboxAttempts {
			_, err := db.ExecContext(
				ctx,
				`UPDATE outbox_messages
                 SET next_attempt_at = now() - interval '1 second'
                 WHERE id = $1`,
				ids[0],
			)
			if err != nil {
				t.Fatalf("make attempt %d due: %v", attempt+1, err)
			}
		}
	}

	var attempts int
	var status string
	var lastError string
	var lockedUntil sql.NullTime
	var claimToken uuid.NullUUID

	err := db.QueryRowContext(
		ctx,
		`SELECT attempts, status, last_error, locked_until, claim_token
         FROM outbox_messages
         WHERE id = $1`,
		ids[0],
	).Scan(
		&attempts,
		&status,
		&lastError,
		&lockedUntil,
		&claimToken,
	)
	if err != nil {
		t.Fatalf("read dead-lettered message: %v", err)
	}

	if attempts != maxOutboxAttempts {
		t.Errorf("attempts = %d, want %d", attempts, maxOutboxAttempts)
	}

	if status != "dead_lettered" {
		t.Errorf("status = %q, want dead_lettered", status)
	}

	if lastError != failureMessage {
		t.Errorf("last_error = %q, want %q", lastError, failureMessage)
	}

	if lockedUntil.Valid {
		t.Error("locked_until should be NULL after dead-lettering")
	}

	if claimToken.Valid {
		t.Error("claim_token should be NULL after dead-lettering")
	}

	messages, err := repo.ClaimOutboxMessages(ctx, 1, time.Minute)
	if err != nil {
		t.Fatalf("claim after dead-lettering: %v", err)
	}

	if len(messages) != 0 {
		t.Fatalf("claimed %d dead-lettered messages, want 0", len(messages))
	}
}
