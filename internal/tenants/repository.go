package tenants

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
)

type TenantRepository struct {
	db *sql.DB
}

type OutboxMessage struct {
	ID         string
	Payload    []byte
	Attempts   int
	ClaimToken uuid.UUID
}

var ErrOutboxClaimLost = errors.New("outbox claim lost")

const maxOutboxAttempts = 10

func NewTanantRepository(db *sql.DB) *TenantRepository {
	return &TenantRepository{db: db}
}

func (tr *TenantRepository) CreateTenantInvitations(ctx context.Context, tenantID, invitedBy uuid.UUID, invites []models.NewInvitation, expiresAt time.Time, outbox []models.OutboxMessage) error {
	if tenantID == uuid.Nil {
		return errs.ErrTenantIDRequired
	}
	if invitedBy == uuid.Nil {
		return errs.ErrIDRequired
	}
	if len(invites) == 0 {
		return errs.ErrInvalidInvitation
	}

	tx, err := tr.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	for _, inv := range invites {
		if _, err := tx.ExecContext(
			ctx, `
			UPDATE tenant_invitations
			SET status = $3
			WHERE tenant_id = $1
			  AND lower(email) = $2
			  AND status = $4
			  AND expires_at < NOW()`,
			tenantID,
			inv.Email,
			consts.InvitationStatusRevoked,
			consts.InvitationStatusPending,
		); err != nil {
			return fmt.Errorf("expire stale invitation: %w", err)
		}

		if _, err := tx.ExecContext(
			ctx, `
		INSERT INTO tenant_invitations
			(tenant_id, invited_by_user_id, name, email, role, token_hash, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			tenantID, invitedBy, inv.Name, inv.Email, inv.Role, inv.TokenHash, expiresAt.UTC(),
		); err != nil {
			if errs.IsUniqueViolation(err) {
				return fmt.Errorf("%s: %w", inv.Email, errs.ErrInvitationAlreadyPending)
			}
			return fmt.Errorf("insert invitation for %s: %w", inv.Email, err)
		}
	}

	for _, msg := range outbox {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO outbox_messages (id, kind, payload) VALUES ($1, $2, $3)`,
			msg.ID, msg.Kind, msg.Payload,
		); err != nil {
			return fmt.Errorf("insert outbox message %s: %w", msg.ID, err)
		}
	}

	return tx.Commit()
}

func (tr *TenantRepository) AcceptInvitation(ctx context.Context, userID uuid.UUID, email string, tokenHash []byte) error {
	if userID == uuid.Nil {
		return errs.ErrIDRequired
	}

	if strings.TrimSpace(email) == "" || len(tokenHash) == 0 {
		return errs.ErrInvalidInvitationToken
	}

	tx, err := tr.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin invitation acceptance transaction: %w", err)
	}
	defer tx.Rollback()

	var (
		invitationID    uuid.UUID
		tenantID        uuid.UUID
		invitationEmail string
		role            consts.Role
		status          string
		expiresAt       time.Time
	)
	tenantInvitationLookup := `
        SELECT id, tenant_id, email, role, status, expires_at
        FROM tenant_invitations
        WHERE token_hash = $1
        FOR UPDATE
    `
	err = tx.QueryRowContext(ctx, tenantInvitationLookup, tokenHash).Scan(
		&invitationID,
		&tenantID,
		&invitationEmail,
		&role,
		&status,
		&expiresAt,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return errs.ErrInvalidInvitationToken
	}

	if err != nil {
		return fmt.Errorf("find invitation: %w", err)
	}

	if consts.InvitationStatus(status) != consts.InvitationStatusPending ||
		!expiresAt.After(time.Now().UTC()) ||
		!strings.EqualFold(strings.TrimSpace(invitationEmail), strings.TrimSpace(email)) {
		return errs.ErrInvalidInvitationToken
	}

	tenantMemberInsertion := `
    INSERT INTO tenant_members (tenant_id, user_id, role)
    VALUES ($1, $2, $3)
    ON CONFLICT (tenant_id, user_id) DO NOTHING
`
	result, err := tx.ExecContext(ctx, tenantMemberInsertion, tenantID, userID, role)
	if err != nil {
		return fmt.Errorf("create tenant membership: %w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check tenant membership insertion: %w", err)
	}

	if affected != 1 {
		return errs.ErrAlreadyExists
	}

	updateInvitationStatus := `
		UPDATE tenant_invitations
		SET status = $1, accepted_by_user_id = $2
		WHERE id = $3 AND status = $4
	`
	updateResult, err := tx.ExecContext(
		ctx, updateInvitationStatus,
		consts.InvitationStatusAccepted,
		userID,
		invitationID,
		consts.InvitationStatusPending,
	)
	if err != nil {
		return fmt.Errorf("mark invitation accepted: %w", err)
	}

	updateAffected, err := updateResult.RowsAffected()
	if err != nil {
		return fmt.Errorf("check invitation update: %w", err)
	}

	if updateAffected != 1 {
		return errs.ErrInvalidInvitationToken
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit invitation acceptance: %w", err)
	}

	return nil
}

func (tr *TenantRepository) ResendInvitations(ctx context.Context, tenantID uuid.UUID, invitedBy uuid.UUID, invites []models.ResendInvitation, expiresAt time.Time, outbox []models.OutboxMessage) error {
	if tenantID == uuid.Nil {
		return errs.ErrTenantIDRequired
	}
	if invitedBy == uuid.Nil {
		return errs.ErrIDRequired
	}
	if len(invites) == 0 || len(invites) != len(outbox) {
		return errs.ErrInvalidInvitation
	}

	tx, err := tr.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	for i, inv := range invites {
		var name string
		var role consts.Role

		err := tx.QueryRowContext(
			ctx,
			`
			UPDATE tenant_invitations
			SET token_hash = $3,
				expires_at = $4,
				invited_by_user_id = $5
			WHERE tenant_id = $1
			AND lower(email) = $2
			AND status = $6
			RETURNING name, role
    `,
			tenantID,
			inv.Email,
			inv.TokenHash,
			expiresAt.UTC(),
			invitedBy,
			consts.InvitationStatusPending,
		).Scan(&name, &role)

		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%s: %w", inv.Email, errs.ErrInvitationNotFound)
		}
		if err != nil {
			return fmt.Errorf("update invitation for %s: %w", inv.Email, err)
		}

		msg := outbox[i]

		var emailMessage models.InvitationEmailMessage
		if err := json.Unmarshal(msg.Payload, &emailMessage); err != nil {
			return fmt.Errorf(
				"decode resend invitation message for %s: %w",
				inv.Email,
				err,
			)
		}

		emailMessage.Name = name
		emailMessage.Role = role

		payload, err := json.Marshal(emailMessage)
		if err != nil {
			return fmt.Errorf("encode resend invitation message for %s: %w", inv.Email, err)
		}

		if _, err := tx.ExecContext(
			ctx,
			`
			INSERT INTO outbox_messages (id, kind, payload)
			VALUES ($1, $2, $3)
    `,
			msg.ID,
			msg.Kind,
			payload,
		); err != nil {
			return fmt.Errorf("insert outbox message %s: %w", msg.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit resend invitations: %w", err)
	}

	return nil
}

func (tr *TenantRepository) ClaimOutboxMessages(ctx context.Context, limit int, lease time.Duration) ([]OutboxMessage, error) {
	if limit <= 0 {
		return nil, errors.New("outbox claim limit must be positive")
	}
	if lease <= 0 {
		return nil, errors.New("outbox lease must be positive")
	}
	claimToken := uuid.New()
	const claimQuery = `
    WITH candidates AS (
        SELECT id
        FROM outbox_messages
		WHERE status = 'pending'
		AND next_attempt_at <= now()
		AND (locked_until IS NULL OR locked_until <= now())
        ORDER BY created_at
        LIMIT $1
        FOR UPDATE SKIP LOCKED
    )
    UPDATE outbox_messages AS o
    SET claim_token = $2,
        locked_until = now() + ($3 * interval '1 second')
    FROM candidates AS c
    WHERE o.id = c.id
    RETURNING o.id, o.payload, o.attempts
`
	rows, err := tr.db.QueryContext(ctx, claimQuery, limit, claimToken, lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim outbox messages: %w", err)
	}
	defer rows.Close()
	var messages []OutboxMessage
	for rows.Next() {
		var message OutboxMessage
		if err := rows.Scan(&message.ID, &message.Payload, &message.Attempts); err != nil {
			return nil, err
		}
		message.ClaimToken = claimToken
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate claimed outbox messages: %w", err)
	}
	return messages, nil
}

func (tr *TenantRepository) AcknowledgeOutboxMessage(ctx context.Context, id string, claimToken uuid.UUID) error {
	if id == "" {
		return fmt.Errorf("id is required to acknowledge outbox messages")
	}
	if claimToken == uuid.Nil {
		return fmt.Errorf("claim token is required to acknowledge outbox messages")
	}
	deleteOutBoxMsgQuery := `
	DELETE FROM outbox_messages
	WHERE id = $1 AND claim_token= $2
	`
	result, err := tr.db.ExecContext(ctx, deleteOutBoxMsgQuery, id, claimToken)
	if err != nil {
		return fmt.Errorf("acknowledge outbox message %s: %w", id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("%w: acknowledge message %s", ErrOutboxClaimLost, id)
	}
	return nil
}

func (tr *TenantRepository) RecordOutboxFailure(ctx context.Context, id string, claimToken uuid.UUID, message string, retryAfter time.Duration) error {
	if id == "" || claimToken == uuid.Nil || retryAfter <= 0 {
		return errs.ErrMissingRequiredFields
	}

	const query = `
    UPDATE outbox_messages
    SET attempts = attempts + 1,
        status = CASE
            WHEN attempts + 1 >= $5 THEN 'dead_lettered'
            ELSE 'pending'
        END,
        last_error = $3,
        next_attempt_at = CASE
            WHEN attempts + 1 >= $5 THEN next_attempt_at
            ELSE now() + ($4 * interval '1 second')
        END,
        locked_until = NULL,
        claim_token = NULL
    WHERE id = $1
      AND claim_token = $2
      AND status = 'pending'
`

	result, err := tr.db.ExecContext(
		ctx,
		query,
		id,
		claimToken,
		message,
		retryAfter.Seconds(),
		maxOutboxAttempts,
	)
	if err != nil {
		return fmt.Errorf("record outbox failure %s: %w", id, err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check failed outbox message %s: %w", id, err)
	}
	if affected != 1 {
		return fmt.Errorf("%w: record failure for message %s", ErrOutboxClaimLost, id)
	}

	return nil
}

func (r *TenantRepository) RenewOutboxLease(ctx context.Context, id string, claimToken uuid.UUID, lease time.Duration) error {
	if lease <= 0 {
		return errors.New("outbox lease duration must be positive")
	}

	const query = `
		UPDATE outbox_messages
		SET locked_until = now() + ($3 * interval '1 second')
		WHERE id = $1
		  AND claim_token = $2
		  AND locked_until > now()
	`

	result, err := r.db.ExecContext(ctx, query, id, claimToken, lease.Seconds())
	if err != nil {
		return fmt.Errorf("renew outbox lease: %w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check renewed outbox lease: %w", err)
	}

	if affected != 1 {
		return ErrOutboxClaimLost
	}

	return nil
}

func (r *TenantRepository) RenewOutboxLeases(ctx context.Context, messages []OutboxMessage, lease time.Duration) error {
	if lease <= 0 {
		return errors.New("outbox lease duration must be positive")
	}

	if len(messages) == 0 {
		return nil
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin outbox lease renewal: %w", err)
	}
	defer tx.Rollback()

	for _, item := range messages {
		result, err := tx.ExecContext(
			ctx,
			`
				UPDATE outbox_messages
				SET locked_until = now() + ($3 * interval '1 second')
				WHERE id = $1
				  AND claim_token = $2
				  AND locked_until > now()
			`,
			item.ID,
			item.ClaimToken,
			lease.Seconds(),
		)
		if err != nil {
			return fmt.Errorf("renew outbox lease %s: %w", item.ID, err)
		}

		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("check outbox lease %s: %w", item.ID, err)
		}

		if affected != 1 {
			return fmt.Errorf(
				"renew outbox lease %s: %w",
				item.ID,
				ErrOutboxClaimLost,
			)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit outbox lease renewal: %w", err)
	}

	return nil
}
