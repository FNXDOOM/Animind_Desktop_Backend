package repository

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Friendship errors distinguish a missing row from a relationship that already exists in the
// requested state, so handlers can answer 404 or 409 without querying twice.
var (
	ErrUserNotFound       = errors.New("repository: user not found")
	ErrAlreadyFriends     = errors.New("repository: already friends")
	ErrCannotFriendSelf   = errors.New("repository: cannot friend yourself")
	ErrFriendRequestGone  = errors.New("repository: friend request not available")
	ErrNotRequestRecipient = errors.New("repository: only the recipient can answer a request")
)

// FriendProfile is the only account data another user may see through friend discovery. Email
// and lockout counters are deliberately absent.
type FriendProfile struct {
	ID         string  `json:"id"`
	Username   string  `json:"username"`
	AvatarURL  *string `json:"avatar_url"`
	FriendCode *string `json:"friend_code,omitempty"`
}

// FriendRequest is one canonical relationship row with its direction relative to the caller.
type FriendRequest struct {
	ID        string       `json:"id"`
	UserID    string       `json:"user_id"`
	Username  string       `json:"username"`
	AvatarURL *string      `json:"avatar_url"`
	Direction string       `json:"direction"`
	Status    string       `json:"status"`
	CreatedAt time.Time    `json:"created_at"`
	UpdatedAt time.Time    `json:"updated_at"`
	AcceptedAt *time.Time  `json:"accepted_at,omitempty"`
}

// FriendCode returns the caller's stable searchable code.
func (s *Store) FriendCode(ctx context.Context, userID string) (string, error) {
	var code *string
	err := s.pool.QueryRow(ctx, `select friend_code from animind_users where id = $1::uuid`, userID).Scan(&code)
	if err != nil {
		return "", notFound(err)
	}
	if code == nil || strings.TrimSpace(*code) == "" {
		return "", ErrNotFound
	}
	return *code, nil
}

// UserByFriendCode resolves an exact code to an active account's public friend profile.
func (s *Store) UserByFriendCode(ctx context.Context, code string) (*FriendProfile, error) {
	var p FriendProfile
	err := s.pool.QueryRow(ctx, `
		select id::text, username, avatar_url, friend_code
		from animind_users
		where upper(friend_code) = upper($1) and account_status = 'active'`,
		strings.TrimSpace(code)).Scan(&p.ID, &p.Username, &p.AvatarURL, &p.FriendCode)
	if err != nil {
		return nil, notFoundUser(err)
	}
	return &p, nil
}

// FindUsers searches active accounts by username prefix or exact friend code. Accounts that
// block the caller, or are blocked by the caller, never appear in the result.
func (s *Store) FindUsers(ctx context.Context, actorID, query string, limit int) ([]FriendProfile, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return []FriendProfile{}, nil
	}
	if limit < 1 || limit > 50 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		select u.id::text, u.username, u.avatar_url, u.friend_code
		from animind_users u
		where u.id <> $1::uuid
		  and u.account_status = 'active'
		  and not exists (select 1 from user_blocks b
		                  where (b.blocker_id = $1::uuid and b.blocked_id = u.id)
		                     or (b.blocker_id = u.id and b.blocked_id = $1::uuid))
		  and (u.friend_code is not null and upper(u.friend_code) = upper($2)
		       or u.username ilike '%' || $3 || '%')
		order by u.username asc
		limit $4`, actorID, query, escapeLike(query), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]FriendProfile, 0, limit)
	for rows.Next() {
		var p FriendProfile
		if err := rows.Scan(&p.ID, &p.Username, &p.AvatarURL, &p.FriendCode); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CreateFriendRequest inserts a pending request or accepts a crossed request from the other
// side. The canonical unique index is what prevents two rows for one relationship.
func (s *Store) CreateFriendRequest(ctx context.Context, requester, addressee string) (*FriendRequest, error) {
	if requester == addressee {
		return nil, ErrCannotFriendSelf
	}
	var active bool
	if err := s.pool.QueryRow(ctx,
		`select account_status = 'active' from animind_users where id = $1::uuid`, addressee).Scan(&active); err != nil {
		return nil, notFoundUser(err)
	}
	if !active {
		return nil, ErrUserNotFound
	}
	if blocked, err := s.IsBlocked(ctx, requester, addressee); err != nil {
		return nil, err
	} else if blocked {
		return nil, ErrFriendRequestGone
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var id, status string
	err = tx.QueryRow(ctx, `
		select id::text, status from friendships
		where least(requester_id::text, addressee_id::text) = least($1::text, $2::text)
		  and greatest(requester_id::text, addressee_id::text) = greatest($1::text, $2::text)
		for update`, requester, addressee).Scan(&id, &status)
	if err != nil {
		if !errors.Is(err, ErrNoRowsSentinel()) {
			return nil, err
		}
		var newID string
		err = tx.QueryRow(ctx, `
			insert into friendships (requester_id, addressee_id, status)
			values ($1::uuid, $2::uuid, 'pending')
			on conflict do nothing
			returning id::text`, requester, addressee).Scan(&newID)
		if err != nil {
			if errors.Is(err, pgxErrNoRows) {
				// A concurrent request won the canonical row; treat a crossed pending request
				// as an acceptance rather than a duplicate.
				return s.resolveConcurrentRequest(ctx, requester, addressee)
			}
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return s.friendRequestByID(ctx, requester, newID)
	}

	switch status {
	case "accepted":
		return nil, ErrAlreadyFriends
	case "pending":
		// Crossed requests collapse into one accepted friendship.
		var acceptedBy string
		if err := tx.QueryRow(ctx, `select requester_id::text from friendships where id = $1::uuid`, id).Scan(&acceptedBy); err != nil {
			return nil, err
		}
		if acceptedBy == addressee {
			if _, err := tx.Exec(ctx, `
				update friendships set status = 'accepted', accepted_at = now(), updated_at = now()
				where id = $1::uuid`, id); err != nil {
				return nil, err
			}
		}
	case "declined":
		if _, err := tx.Exec(ctx, `
			update friendships set requester_id = $1::uuid, addressee_id = $2::uuid,
			                       status = 'pending', accepted_at = null, updated_at = now()
			where id = $3::uuid`, requester, addressee, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.friendRequestByID(ctx, requester, id)
}

func (s *Store) resolveConcurrentRequest(ctx context.Context, requester, addressee string) (*FriendRequest, error) {
	var id, status, existingRequester string
	err := s.pool.QueryRow(ctx, `
		select id::text, status, requester_id::text from friendships
		where least(requester_id::text, addressee_id::text) = least($1::text, $2::text)
		  and greatest(requester_id::text, addressee_id::text) = greatest($1::text, $2::text)`,
		requester, addressee).Scan(&id, &status, &existingRequester)
	if err != nil {
		return nil, err
	}
	if status == "accepted" {
		return nil, ErrAlreadyFriends
	}
	if status == "pending" && existingRequester == addressee {
		if _, err := s.pool.Exec(ctx, `
			update friendships set status = 'accepted', accepted_at = now(), updated_at = now()
			where id = $1::uuid`, id); err != nil {
			return nil, err
		}
	}
	return s.friendRequestByID(ctx, requester, id)
}

// friendRequestByID reads one row from the requester's or addressee's point of view.
func (s *Store) friendRequestByID(ctx context.Context, viewerID, id string) (*FriendRequest, error) {
	return scanFriendRequest(s.pool.QueryRow(ctx, `
		select f.id::text,
		       case when f.requester_id = $2::uuid then f.requester_id::text else f.addressee_id::text end,
		       u.username, u.avatar_url,
		       case when f.requester_id = $2::uuid then 'outgoing' else 'incoming' end,
		       f.status, f.created_at, f.updated_at, f.accepted_at
		from friendships f
		join animind_users u on u.id = case when f.requester_id = $2::uuid then f.addressee_id else f.requester_id end
		where f.id = $1::uuid
		  and $2::uuid in (f.requester_id, f.addressee_id)`, id, viewerID))
}

func scanFriendRequest(row interface{ Scan(...any) error }) (*FriendRequest, error) {
	var req FriendRequest
	err := row.Scan(&req.ID, &req.UserID, &req.Username, &req.AvatarURL, &req.Direction,
		&req.Status, &req.CreatedAt, &req.UpdatedAt, &req.AcceptedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &req, nil
}

// ListFriendRequests returns incoming and outgoing pending rows for one account.
func (s *Store) ListFriendRequests(ctx context.Context, userID string) (incoming, outgoing []FriendRequest, err error) {
	rows, err := s.pool.Query(ctx, `
		select f.id::text,
		       case when f.requester_id = $1::uuid then f.requester_id::text else f.addressee_id::text end,
		       u.username, u.avatar_url,
		       case when f.requester_id = $1::uuid then 'outgoing' else 'incoming' end,
		       f.status, f.created_at, f.updated_at, f.accepted_at
		from friendships f
		join animind_users u on u.id = case when f.requester_id = $1::uuid then f.addressee_id else f.requester_id end
		where f.status = 'pending' and $1::uuid in (f.requester_id, f.addressee_id)
		order by f.created_at desc`, userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	incoming = make([]FriendRequest, 0, 8)
	outgoing = make([]FriendRequest, 0, 8)
	for rows.Next() {
		req, err := scanFriendRequest(rows)
		if err != nil {
			return nil, nil, err
		}
		if req.Direction == "incoming" {
			incoming = append(incoming, *req)
		} else {
			outgoing = append(outgoing, *req)
		}
	}
	return incoming, outgoing, rows.Err()
}

// RespondFriendRequest applies one state transition with the caller's role enforced in SQL.
func (s *Store) RespondFriendRequest(ctx context.Context, viewerID, id, action string) (*FriendRequest, error) {
	if action != "accept" && action != "decline" && action != "cancel" {
		return nil, ErrFriendRequestGone
	}
	if !isUUID(id) {
		return nil, ErrFriendRequestGone
	}
	var requester, status string
	if err := s.pool.QueryRow(ctx, `select requester_id::text, status from friendships where id = $1::uuid for update`, id).
		Scan(&requester, &status); err != nil {
		return nil, notFoundFriendRequest(err)
	}
	if status != "pending" {
		return nil, ErrFriendRequestGone
	}
	if action == "cancel" && requester != viewerID {
		return nil, ErrNotRequestRecipient
	}
	if action != "cancel" && requester == viewerID {
		return nil, ErrNotRequestRecipient
	}
	next := "declined"
	if action == "accept" {
		next = "accepted"
	}
	if action == "cancel" {
		if _, err := s.pool.Exec(ctx, `delete from friendships where id = $1::uuid`, id); err != nil {
			return nil, err
		}
		return &FriendRequest{ID: id, UserID: viewerID, Direction: "outgoing", Status: "cancelled"}, nil
	}
	if _, err := s.pool.Exec(ctx, `
		update friendships set status = $2,
		       accepted_at = case when $2 = 'accepted' then now() else null end,
		       updated_at = now()
		where id = $1::uuid`, id, next); err != nil {
		return nil, err
	}
	return s.friendRequestByID(ctx, viewerID, id)
}

// ListFriends returns accepted relationships, newest acceptance first.
func (s *Store) ListFriends(ctx context.Context, userID string) ([]FriendProfile, error) {
	rows, err := s.pool.Query(ctx, `
		select u.id::text, u.username, u.avatar_url, u.friend_code
		from friendships f
		join animind_users u on u.id = case when f.requester_id = $1::uuid then f.addressee_id else f.requester_id end
		where f.status = 'accepted' and $1::uuid in (f.requester_id, f.addressee_id)
		  and u.account_status = 'active'
		order by coalesce(f.accepted_at, f.updated_at) desc`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]FriendProfile, 0, 16)
	for rows.Next() {
		var p FriendProfile
		if err := rows.Scan(&p.ID, &p.Username, &p.AvatarURL, &p.FriendCode); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RemoveFriend deletes an accepted or declined relationship in either direction.
func (s *Store) RemoveFriend(ctx context.Context, userID, otherID string) error {
	if !isUUID(userID) || !isUUID(otherID) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		delete from friendships
		where least(requester_id::text, addressee_id::text) = least($1::text, $2::text)
		  and greatest(requester_id::text, addressee_id::text) = greatest($1::text, $2::text)`,
		userID, otherID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// BlockUser creates a mutual access barrier and removes any relationship row so no grant can be
// reconstructed from the old friendship after an unblock.
func (s *Store) BlockUser(ctx context.Context, blockerID, blockedID string) error {
	if blockerID == blockedID {
		return ErrCannotFriendSelf
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		insert into user_blocks (blocker_id, blocked_id) values ($1::uuid, $2::uuid)
		on conflict do nothing`, blockerID, blockedID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		delete from friendships
		where least(requester_id::text, addressee_id::text) = least($1::text, $2::text)
		  and greatest(requester_id::text, addressee_id::text) = greatest($1::text, $2::text)`,
		blockerID, blockedID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `delete from profile_shares where owner_id = $1::uuid and viewer_id = $2::uuid`, blockerID, blockedID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UnblockUser removes only the caller's block; the other side's block remains authoritative.
func (s *Store) UnblockUser(ctx context.Context, blockerID, blockedID string) error {
	tag, err := s.pool.Exec(ctx, `delete from user_blocks where blocker_id = $1::uuid and blocked_id = $2::uuid`, blockerID, blockedID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AreFriends and IsBlocked feed the sharing policy with facts read from persistent state.
func (s *Store) AreFriends(ctx context.Context, a, b string) (bool, error) {
	var friends bool
	err := s.pool.QueryRow(ctx, `
		select exists(select 1 from friendships where status = 'accepted'
		  and ((requester_id = $1::uuid and addressee_id = $2::uuid)
		    or (requester_id = $2::uuid and addressee_id = $1::uuid)))`, a, b).Scan(&friends)
	return friends, err
}

func (s *Store) IsBlocked(ctx context.Context, a, b string) (bool, error) {
	var blocked bool
	err := s.pool.QueryRow(ctx, `
		select exists(select 1 from user_blocks
		  where (blocker_id = $1::uuid and blocked_id = $2::uuid)
		     or (blocker_id = $2::uuid and blocked_id = $1::uuid))`, a, b).Scan(&blocked)
	return blocked, err
}

func notFoundUser(err error) error {
	if errors.Is(err, pgxErrNoRows) {
		return ErrUserNotFound
	}
	return err
}

func notFoundFriendRequest(err error) error {
	if errors.Is(err, pgxErrNoRows) {
		return ErrFriendRequestGone
	}
	return err
}
