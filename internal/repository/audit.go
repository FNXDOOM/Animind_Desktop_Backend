package repository

import (
	"context"
	"encoding/json"
)

// WriteAudit records an administrative decision. Detail is JSON-encoded here so a handler can
// pass a small map without knowing SQL; credentials and invitation codes must never be included.
func (s *Store) WriteAudit(ctx context.Context, actorID, action, targetType, targetID string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		insert into admin_audit_log (actor_id, action, target_type, target_id, detail)
		values ($1::uuid, $2, $3, $4, $5::jsonb)`, actorID, action, targetType, targetID, string(raw))
	return err
}
