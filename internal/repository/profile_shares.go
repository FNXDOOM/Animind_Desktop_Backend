package repository

import (
	"context"
	"time"
)

// ProfileShare is the owner's explicit decision to let one viewer see personal account data.
// Friendship alone never reveals these categories.
type ProfileShare struct {
	OwnerID   string    `json:"owner_id"`
	ViewerID  string    `json:"viewer_id"`
	Favorites bool      `json:"favorites"`
	Watchlist bool      `json:"watchlist"`
	History   bool      `json:"history"`
	Ratings   bool      `json:"ratings"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SetProfileShare upserts one viewer's permissions. Ownership is enforced by the join on the
// collection owner's account id.
func (s *Store) SetProfileShare(ctx context.Context, ownerID, viewerID string, share ProfileShare) error {
	if !isUUID(viewerID) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		insert into profile_shares (owner_id, viewer_id, favorites, watchlist, history, ratings)
		select $1::uuid, $2::uuid, $3, $4, $5, $6
		where exists(select 1 from animind_users where id = $1::uuid)
		on conflict (owner_id, viewer_id) do update
		set favorites = excluded.favorites, watchlist = excluded.watchlist,
		    history = excluded.history, ratings = excluded.ratings, updated_at = now()`,
		ownerID, viewerID, share.Favorites, share.Watchlist, share.History, share.Ratings)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListProfileShares returns all explicit shares made by one account.
func (s *Store) ListProfileShares(ctx context.Context, ownerID string) ([]ProfileShare, error) {
	rows, err := s.pool.Query(ctx, `
		select owner_id::text, viewer_id::text, favorites, watchlist, history, ratings, updated_at
		from profile_shares where owner_id = $1::uuid order by updated_at desc`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ProfileShare, 0, 8)
	for rows.Next() {
		var share ProfileShare
		if err := rows.Scan(&share.OwnerID, &share.ViewerID, &share.Favorites, &share.Watchlist,
			&share.History, &share.Ratings, &share.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, share)
	}
	return out, rows.Err()
}

// DeleteProfileShare revokes all personal-data access for one viewer.
func (s *Store) DeleteProfileShare(ctx context.Context, ownerID, viewerID string) error {
	if !isUUID(viewerID) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		delete from profile_shares where owner_id = $1::uuid and viewer_id = $2::uuid`, ownerID, viewerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
