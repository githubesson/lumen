package invites

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/models"
)

var (
	ErrNotFound  = errors.New("invite not found")
	ErrExhausted = errors.New("invite no longer usable")
)

type Store struct {
	db *pgxpool.Pool
}

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

type CreateParams struct {
	CreatedBy  uuid.UUID
	TargetRole models.Role
	MaxUses    int
	ExpiresAt  *time.Time
}

type Created struct {
	Invite *models.Invite
	Token  string // plaintext, shown once
}

const inviteColumns = `id, token_hash, created_by, target_role, max_uses, uses, expires_at, revoked_at, created_at`

func scanInvite(row pgx.Row, missing error) (*models.Invite, error) {
	inv := &models.Invite{}
	err := row.Scan(&inv.ID, &inv.TokenHash, &inv.CreatedBy, &inv.TargetRole,
		&inv.MaxUses, &inv.Uses, &inv.ExpiresAt, &inv.RevokedAt, &inv.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	return inv, nil
}

func (s *Store) Create(ctx context.Context, p CreateParams) (Created, error) {
	if p.MaxUses <= 0 {
		p.MaxUses = 1
	}
	if p.TargetRole == "" {
		p.TargetRole = models.RoleUser
	}
	plain, hash, err := auth.RandomToken(32)
	if err != nil {
		return Created{}, err
	}
	inv, err := scanInvite(s.db.QueryRow(ctx, `
		INSERT INTO invites (token_hash, created_by, target_role, max_uses, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+inviteColumns,
		hash, p.CreatedBy, p.TargetRole, p.MaxUses, p.ExpiresAt,
	), pgx.ErrNoRows)
	if err != nil {
		return Created{}, err
	}
	return Created{Invite: inv, Token: plain}, nil
}

func (s *Store) LookupByToken(ctx context.Context, plain string) (*models.Invite, error) {
	hash := auth.HashToken(plain)
	return scanInvite(s.db.QueryRow(ctx, `
		SELECT `+inviteColumns+`
		FROM invites WHERE token_hash = $1`, hash,
	), ErrNotFound)
}

// Consume atomically increments the use counter only if the invite is still usable.
// Returns the (still-locked) invite; caller should use it within the same transaction
// when creating the user.
func (s *Store) Consume(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*models.Invite, error) {
	return scanInvite(tx.QueryRow(ctx, `
		UPDATE invites SET uses = uses + 1
		WHERE id = $1
		  AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > NOW())
		  AND uses < max_uses
		RETURNING `+inviteColumns,
		id,
	), ErrExhausted)
}

func (s *Store) Revoke(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.Exec(ctx, `UPDATE invites SET revoked_at = NOW() WHERE id = $1 AND revoked_at IS NULL`, id)
	return err
}

func (s *Store) List(ctx context.Context) ([]*models.Invite, error) {
	rows, err := s.db.Query(ctx, `
		SELECT `+inviteColumns+`
		FROM invites ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*models.Invite
	for rows.Next() {
		inv, err := scanInvite(rows, pgx.ErrNoRows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}
