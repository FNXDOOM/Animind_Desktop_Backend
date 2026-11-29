package repository

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Invitation lifecycle errors. They are values, not HTTP statuses, so the edge can map them
// without the repository knowing about JSON.
var (
	ErrInvitationInvalid    = errors.New("repository: invitation not found")
	ErrInvitationExpired    = errors.New("repository: invitation expired")
	ErrInvitationRevoked    = errors.New("repository: invitation revoked")
	ErrInvitationExhausted  = errors.New("repository: invitation has no uses left")
	ErrInvitationEmailTaken = errors.New("repository: email already registered")
	ErrFriendCodeCollision  = errors.New("repository: friend code already used")
	ErrAccountNotPending    = errors.New("repository: account is not pending approval")
	ErrOwnerAlreadyClaimed  = errors.New("repository: platform owner already claimed")
)

// Invitation is the administrator's view of a code. The code itself is never returned: only
// the creator saw it at creation time.
type Invitation struct {
	ID               string     `json:"id"`
	Hint             *string    `json:"hint"`
	CreatedBy        string     `json:"created_by"`
	CreatedByName    string     `json:"created_by_name"`
	ExpiresAt        *time.Time `json:"expires_at"`
	MaxUses          int        `json:"max_uses"`
	UsedCount        int        `json:"used_count"`
	AutoFriendOwner  bool       `json:"auto_friend_owner"`
	RevokedAt        *time.Time `json:"revoked_at"`
	CreatedAt        time.Time  `json:"created_at"`
}

// CreateInvitation stores a hashed code and returns its administrative row.
func (s *Store) CreateInvitation(ctx context.Context, codeHash string, hint *string, createdBy string,
	expiresAt *time.Time, maxUses int, autoFriendOwner bool) (*Invitation, error) {
	if maxUses < 1 {
		return nil, fmt.Errorf("repository: max_uses must be positive")
	}
	return scanInvitation(s.pool.QueryRow(ctx, `
		with inserted as (
			insert into invitations (code_hash, hint, created_by, expires_at, max_uses, auto_friend_owner)
			values ($1, $2, $3::uuid, $4, $5, $6)
			returning id, hint, created_by, expires_at, max_uses, used_count,
			          auto_friend_owner, revoked_at, created_at
		)
		select i.id::text, i.hint, i.created_by::text, u.username, i.expires_at,
		       i.max_uses, i.used_count, i.auto_friend_owner, i.revoked_at, i.created_at
		from inserted i join animind_users u on u.id = i.created_by`,
		codeHash, hint, createdBy, expiresAt, maxUses, autoFriendOwner))
}

func scanInvitation(row interface{ Scan(...any) error }) (*Invitation, error) {
	var inv Invitation
	err := row.Scan(&inv.ID, &inv.Hint, &inv.CreatedBy, &inv.CreatedByName, &inv.ExpiresAt,
		&inv.MaxUses, &inv.UsedCount, &inv.AutoFriendOwner, &inv.RevokedAt, &inv.CreatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &inv, nil
}

// ListInvitations returns newest-first invitations for the admin console.
func (s *Store) ListInvitations(ctx context.Context, limit, offset int) ([]Invitation, error) {
	rows, err := s.pool.Query(ctx, `
		select i.id::text, i.hint, i.created_by::text, u.username, i.expires_at,
		       i.max_uses, i.used_count, i.auto_friend_owner, i.revoked_at, i.created_at
		from invitations i join animind_users u on u.id = i.created_by
		order by i.created_at desc
		limit $1 offset $2`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Invitation, 0, limit)
	for rows.Next() {
		inv, err := scanInvitation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *inv)
	}
	return out, rows.Err()
}

// RevokeInvitation invalidates a code without deleting its redemption history.
func (s *Store) RevokeInvitation(ctx context.Context, id string) error {
	if !isUUID(id) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		update invitations set revoked_at = now(), updated_at = now()
		where id = $1::uuid and revoked_at is null`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// NewInvitationInput is the atomic registration command. A failed redemption consumes no use.
type NewInvitationInput struct {
	Email           string
	EmailNormalized string
	Username        string
	AvatarURL       *string
	PasswordHash    string
	FriendCode      string
	CodeHash        string
}

// RedeemInvitationAndCreateUser locks the invitation row, creates a pending account and records
// the redemption in one transaction. Concurrent redemptions of the last use serialize on the
// row lock, so exactly one can succeed.
func (s *Store) RedeemInvitationAndCreateUser(ctx context.Context, in NewInvitationInput) (*User, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)

	var id, createdBy string
	var expiresAt *time.Time
	var maxUses, usedCount int
	var autoFriend, revoked bool
	err = tx.QueryRow(ctx, `
		select id::text, created_by::text, expires_at, max_uses, used_count,
		       auto_friend_owner, revoked_at is not null
		from invitations where code_hash = $1 for update`, in.CodeHash).
		Scan(&id, &createdBy, &expiresAt, &maxUses, &usedCount, &autoFriend, &revoked)
	if err != nil {
		return nil, false, notFoundInvitation(err)
	}
	if revoked {
		return nil, false, ErrInvitationRevoked
	}
	if expiresAt != nil && !expiresAt.After(time.Now()) {
		return nil, false, ErrInvitationExpired
	}
	if usedCount >= maxUses {
		return nil, false, ErrInvitationExhausted
	}

	user, err := scanUser(tx.QueryRow(ctx, `
		insert into animind_users
		  (email, email_normalized, username, avatar_url, password_hash, account_status, friend_code)
		values ($1, $2, $3, $4, $5, 'pending', $6)
		returning `+userColumns,
		in.Email, in.EmailNormalized, in.Username, in.AvatarURL, in.PasswordHash, in.FriendCode))
	if err != nil {
		return nil, false, classifyInvitationWriteError(err)
	}
	if _, err := tx.Exec(ctx, `
		insert into invitation_redemptions (invitation_id, user_id) values ($1::uuid, $2::uuid)`,
		id, user.ID); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, `
		update invitations set used_count = used_count + 1, updated_at = now() where id = $1::uuid`, id); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return user, autoFriend, nil
}

func notFoundInvitation(err error) error {
	if errors.Is(err, ErrNoRowsSentinel()) {
		return ErrInvitationInvalid
	}
	if errors.Is(err, ErrNotFound) {
		return ErrInvitationInvalid
	}
	return err
}

// ErrNoRowsSentinel exposes pgx.ErrNoRows without leaking the driver into callers.
func ErrNoRowsSentinel() error { return pgxErrNoRows }

func classifyInvitationWriteError(err error) error {
	switch {
	case HasConstraint(err, "animind_users_email_normalized_key"):
		return ErrInvitationEmailTaken
	case HasConstraint(err, "uq_animind_users_friend_code"):
		return ErrFriendCodeCollision
	case IsUniqueViolation(err):
		// Any remaining unique constraint on the user row means an identity collision; do not
		// let a raw driver error escape as a 500.
		return ErrInvitationEmailTaken
	default:
		return err
	}
}

// SetAccountStatus changes one account's lifecycle state. Approving also stamps approved_at;
// suspending and removing never do.
func (s *Store) SetAccountStatus(ctx context.Context, userID, status string, approved bool) (*User, error) {
	if !isUUID(userID) {
		return nil, ErrNotFound
	}
	return scanUser(s.pool.QueryRow(ctx, `
		update animind_users
		set account_status = $2,
		    approved_at = case when $3 then coalesce(approved_at, now()) else approved_at end,
		    updated_at = now()
		where id = $1::uuid
		returning `+userColumns, userID, status, approved))
}

// ApproveUser activates a pending account and, when its invitation requested it, creates an
// accepted friendship with the platform owner. Both writes share one transaction so approval
// cannot grant a session without establishing the promised relationship.
func (s *Store) ApproveUser(ctx context.Context, userID, actorID string) (*User, bool, error) {
	if !isUUID(userID) {
		return nil, false, ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)

	var status string
	var friendCode *string
	if err := tx.QueryRow(ctx, `select account_status, friend_code from animind_users where id = $1::uuid for update`, userID).
		Scan(&status, &friendCode); err != nil {
		return nil, false, notFound(err)
	}
	if status != "pending" {
		return nil, false, ErrAccountNotPending
	}

	var ownerID string
	if err := tx.QueryRow(ctx, `select user_id::text from platform_owner limit 1`).Scan(&ownerID); err != nil && !errors.Is(err, pgxErrNoRows) {
		return nil, false, err
	}
	var autoFriend bool
	if ownerID != "" {
		if err := tx.QueryRow(ctx, `
			select coalesce(bool_or(i.auto_friend_owner), false)
			from invitation_redemptions r join invitations i on i.id = r.invitation_id
			where r.user_id = $1::uuid`, userID).Scan(&autoFriend); err != nil {
			return nil, false, err
		}
	}

	user, err := scanUser(tx.QueryRow(ctx, `
		update animind_users
		set account_status = 'active', approved_at = coalesce(approved_at, now()), updated_at = now()
		where id = $1::uuid
		returning `+userColumns, userID))
	if err != nil {
		return nil, false, err
	}
	if autoFriend && ownerID != "" && ownerID != userID {
		if _, err := tx.Exec(ctx, `
			insert into friendships (requester_id, addressee_id, status, accepted_at)
			values ($1::uuid, $2::uuid, 'accepted', now())
			on conflict do nothing`, ownerID, userID); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return user, autoFriend, nil
}

// ClaimPlatformOwner records the single platform owner. The database's singleton primary key
// makes a second claim fail even if two requests race.
func (s *Store) ClaimPlatformOwner(ctx context.Context, userID, actorID string) error {
	if !isUUID(userID) {
		return ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		insert into platform_owner (singleton, user_id, claimed_by)
		values (true, $1::uuid, $2::uuid)
		on conflict (singleton) do nothing`, userID, actorID); err != nil {
		return err
	}
	var claimed string
	if err := tx.QueryRow(ctx, `select user_id::text from platform_owner`).Scan(&claimed); err != nil {
		return err
	}
	if claimed != userID {
		return ErrOwnerAlreadyClaimed
	}
	// Claiming ownership also moves the existing hosted catalog into one private collection.
	// Without this, the owner's own media would become unreachable the moment privacy is enabled.
	var collectionID string
	err = tx.QueryRow(ctx, `
		insert into media_collections (owner_id, name, description, visibility)
		values ($1::uuid, 'Hosted Library', 'The existing hosted catalog', 'private')
		on conflict do nothing
		returning id::text`, userID).Scan(&collectionID)
	if err != nil && !errors.Is(err, pgxErrNoRows) {
		return err
	}
	if collectionID == "" {
		if err := tx.QueryRow(ctx, `
			select id::text from media_collections
			where owner_id = $1::uuid and lower(name) = 'hosted library'`, userID).Scan(&collectionID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		insert into collection_items (collection_id, show_id, added_by)
		select $1::uuid, s.id, $2::uuid from shows s
		on conflict do nothing`, collectionID, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// PlatformOwnerID returns the owner's account id, or ErrNotFound before one is claimed.
func (s *Store) PlatformOwnerID(ctx context.Context) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `select user_id::text from platform_owner limit 1`).Scan(&id)
	return id, notFound(err)
}
