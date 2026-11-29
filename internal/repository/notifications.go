package repository

import (
	"context"
	"time"
)

// Notification is one inbox item. resource/resource_id let a client open the related screen
// without embedding an access token or a media URL in the notification body.
type Notification struct {
	ID         string     `json:"id"`
	UserID     string     `json:"user_id"`
	Kind       string     `json:"kind"`
	Title      string     `json:"title"`
	Body       *string    `json:"body,omitempty"`
	ActorID    *string    `json:"actor_id,omitempty"`
	Resource   *string    `json:"resource,omitempty"`
	ResourceID *string    `json:"resource_id,omitempty"`
	ReadAt     *time.Time `json:"read_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// CreateNotification inserts an item. A duplicate dedupe_key is ignored so a retried request
// does not fill the inbox with copies.
func (s *Store) CreateNotification(ctx context.Context, userID, kind, title string, body *string,
	actorID *string, resource *string, resourceID *string, dedupeKey *string) error {
	_, err := s.pool.Exec(ctx, `
		insert into notifications (user_id, kind, title, body, actor_id, resource, resource_id, dedupe_key)
		values ($1::uuid, $2, $3, $4, $5::uuid, $6, $7, $8)
		on conflict (user_id, dedupe_key) do nothing`,
		userID, kind, title, body, actorID, resource, resourceID, dedupeKey)
	return err
}

// ListNotifications returns newest-first inbox items, unread first.
func (s *Store) ListNotifications(ctx context.Context, userID string, limit, offset int) ([]Notification, error) {
	rows, err := s.pool.Query(ctx, `
		select id::text, user_id::text, kind, title, body, actor_id::text,
		       resource, resource_id, read_at, created_at
		from notifications
		where user_id = $1::uuid
		order by read_at nulls first, created_at desc
		limit $2 offset $3`, userID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Notification, 0, limit)
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.UserID, &n.Kind, &n.Title, &n.Body, &n.ActorID,
			&n.Resource, &n.ResourceID, &n.ReadAt, &n.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkNotificationRead scopes the write to one account's row.
func (s *Store) MarkNotificationRead(ctx context.Context, userID, id string) error {
	if !isUUID(id) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		update notifications set read_at = now()
		where id = $1::uuid and user_id = $2::uuid and read_at is null`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UnreadNotificationCount is the badge count both clients display.
func (s *Store) UnreadNotificationCount(ctx context.Context, userID string) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `
		select count(*) from notifications where user_id = $1::uuid and read_at is null`, userID).Scan(&n)
	return n, err
}
