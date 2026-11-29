package repository

import (
	"context"
	"fmt"
	"strings"

	"animind-backend-go/internal/sharing"
)

// Collection is an owner-defined view over hosted shows. Rows are never copied: removing a
// show from a collection does not delete the media or any viewer's progress.
type Collection struct {
	ID          string  `json:"id"`
	OwnerID     string  `json:"owner_id"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	Visibility  string  `json:"visibility"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
}

func scanCollection(row interface{ Scan(...any) error }) (*Collection, error) {
	var c Collection
	err := row.Scan(&c.ID, &c.OwnerID, &c.Name, &c.Description, &c.Visibility, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &c, nil
}

const collectionColumns = `
	id::text, owner_id::text, name, description, visibility,
	created_at::text, updated_at::text`

// CreateCollection makes a new private view. Starting private prevents an accidental public
// release while the owner is still selecting shows.
func (s *Store) CreateCollection(ctx context.Context, ownerID, name string, description *string, visibility string) (*Collection, error) {
	if !sharing.ValidVisibility(sharing.Visibility(visibility)) {
		return nil, fmt.Errorf("repository: invalid visibility %q", visibility)
	}
	return scanCollection(s.pool.QueryRow(ctx, `
		insert into media_collections (owner_id, name, description, visibility)
		values ($1::uuid, $2, $3, $4)
		returning `+collectionColumns, ownerID, strings.TrimSpace(name), description, visibility))
}

// ListCollections returns every collection owned by one account.
func (s *Store) ListCollections(ctx context.Context, ownerID string) ([]Collection, error) {
	rows, err := s.pool.Query(ctx, `select `+collectionColumns+` from media_collections where owner_id = $1::uuid order by name asc`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Collection, 0, 8)
	for rows.Next() {
		c, err := scanCollection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// UpdateCollection enforces ownership in the WHERE clause; another account's id updates nothing.
func (s *Store) UpdateCollection(ctx context.Context, ownerID, id, name string, description *string, visibility string) (*Collection, error) {
	if !isUUID(id) || !sharing.ValidVisibility(sharing.Visibility(visibility)) {
		return nil, ErrNotFound
	}
	return scanCollection(s.pool.QueryRow(ctx, `
		update media_collections
		set name = $3, description = $4, visibility = $5, updated_at = now()
		where id = $1::uuid and owner_id = $2::uuid
		returning `+collectionColumns, id, ownerID, strings.TrimSpace(name), description, visibility))
}

// DeleteCollection removes the view but keeps the underlying shows.
func (s *Store) DeleteCollection(ctx context.Context, ownerID, id string) error {
	if !isUUID(id) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `delete from media_collections where id = $1::uuid and owner_id = $2::uuid`, id, ownerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AddShowToCollection links an existing owned show into a collection.
func (s *Store) AddShowToCollection(ctx context.Context, ownerID, collectionID, showID string) error {
	if !isUUID(collectionID) || !isUUID(showID) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		insert into collection_items (collection_id, show_id, added_by)
		select c.id, s.id, c.owner_id
		from media_collections c join shows s on s.id = $3::uuid
		where c.id = $1::uuid and c.owner_id = $2::uuid
		on conflict do nothing`, collectionID, ownerID, showID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RemoveShowFromCollection revokes the collection's view of a show without touching media.
func (s *Store) RemoveShowFromCollection(ctx context.Context, ownerID, collectionID, showID string) error {
	if !isUUID(collectionID) || !isUUID(showID) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		delete from collection_items ci
		using media_collections c
		where ci.collection_id = c.id and ci.collection_id = $1::uuid
		  and ci.show_id = $3::uuid and c.owner_id = $2::uuid`, collectionID, ownerID, showID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// CollectionGrant is the selected-friend permission row.
type CollectionGrant struct {
	UserID      string `json:"user_id"`
	Username    string `json:"username"`
	CanView     bool   `json:"can_view"`
	CanBrowse   bool   `json:"can_browse"`
	CanStream   bool   `json:"can_stream"`
	CanDownload bool   `json:"can_download"`
}

// SetCollectionGrant stores explicit permissions for one selected friend. The database checks
// that download implies stream and stream implies browse; the handler presents a readable error
// when a client tries to bypass that ordering.
func (s *Store) SetCollectionGrant(ctx context.Context, ownerID, collectionID, userID string, grant sharing.CollectionGrant) error {
	if !isUUID(collectionID) || !isUUID(userID) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `
		insert into collection_grants (collection_id, user_id, can_view, can_browse, can_stream, can_download)
		select c.id, $3::uuid, $4, $5, $6, $7
		from media_collections c
		where c.id = $1::uuid and c.owner_id = $2::uuid
		on conflict (collection_id, user_id) do update
		set can_view = excluded.can_view, can_browse = excluded.can_browse,
		    can_stream = excluded.can_stream, can_download = excluded.can_download,
		    updated_at = now()`, collectionID, ownerID, userID,
		grant.CanView, grant.CanBrowse, grant.CanStream, grant.CanDownload)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListCollectionGrants returns the owner's explicit grants for one collection.
func (s *Store) ListCollectionGrants(ctx context.Context, ownerID, collectionID string) ([]CollectionGrant, error) {
	if !isUUID(collectionID) {
		return nil, ErrNotFound
	}
	rows, err := s.pool.Query(ctx, `
		select g.user_id::text, u.username, g.can_view, g.can_browse, g.can_stream, g.can_download
		from collection_grants g
		join media_collections c on c.id = g.collection_id and c.owner_id = $1::uuid
		join animind_users u on u.id = g.user_id
		where g.collection_id = $2::uuid
		order by u.username asc`, ownerID, collectionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CollectionGrant, 0, 8)
	for rows.Next() {
		var g CollectionGrant
		if err := rows.Scan(&g.UserID, &g.Username, &g.CanView, &g.CanBrowse, &g.CanStream, &g.CanDownload); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// SharedCollection is a collection visible to the viewer, with the raw facts needed by the
// pure sharing policy. Permissions are computed in Go so every audience uses one decision path.
type SharedCollection struct {
	Collection
	OwnerUsername string                 `json:"owner_username"`
	VisibilityRaw string                 `json:"visibility"`
	Visibility    sharing.Visibility     `json:"-"`
	IsFriend      bool                   `json:"-"`
	Grant         sharing.CollectionGrant `json:"-"`
	Access        sharing.CollectionAccess `json:"permissions"`
}

// ListSharedCollections returns collections the viewer may see, including their own. Blocks in
// either direction are excluded before a row can reach the policy layer.
func (s *Store) ListSharedCollections(ctx context.Context, viewerID string) ([]SharedCollection, error) {
	rows, err := s.pool.Query(ctx, `
		select c.id::text, c.owner_id::text, c.name, c.description, c.visibility,
		       c.created_at::text, c.updated_at::text, owner.username,
		       exists(select 1 from friendships f where f.status = 'accepted'
		         and ((f.requester_id = c.owner_id and f.addressee_id = $1::uuid)
		           or (f.requester_id = $1::uuid and f.addressee_id = c.owner_id))),
		       coalesce(g.can_view, false), coalesce(g.can_browse, false),
		       coalesce(g.can_stream, false), coalesce(g.can_download, false)
		from media_collections c
		join animind_users owner on owner.id = c.owner_id and owner.account_status = 'active'
		left join collection_grants g on g.collection_id = c.id and g.user_id = $1::uuid
		where not exists (select 1 from user_blocks b
		  where (b.blocker_id = c.owner_id and b.blocked_id = $1::uuid)
		     or (b.blocker_id = $1::uuid and b.blocked_id = c.owner_id))
		  and (c.owner_id = $1::uuid
		    or (c.visibility = 'approved')
		    or (c.visibility = 'friends' and exists(
		         select 1 from friendships f where f.status = 'accepted'
		           and ((f.requester_id = c.owner_id and f.addressee_id = $1::uuid)
		             or (f.requester_id = $1::uuid and f.addressee_id = c.owner_id))))
		    or (c.visibility = 'selected' and g.user_id is not null and exists(
		         select 1 from friendships f where f.status = 'accepted'
		           and ((f.requester_id = c.owner_id and f.addressee_id = $1::uuid)
		             or (f.requester_id = $1::uuid and f.addressee_id = c.owner_id)))))
		order by owner.username asc, c.name asc`, viewerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SharedCollection, 0, 8)
	for rows.Next() {
		var c SharedCollection
		if err := rows.Scan(&c.ID, &c.OwnerID, &c.Name, &c.Description, &c.VisibilityRaw,
			&c.CreatedAt, &c.UpdatedAt, &c.OwnerUsername, &c.IsFriend,
			&c.Grant.CanView, &c.Grant.CanBrowse, &c.Grant.CanStream, &c.Grant.CanDownload); err != nil {
			return nil, err
		}
		c.Visibility = sharing.Visibility(c.VisibilityRaw)
		c.Access = sharing.CollectionPermissions(sharing.ViewerFacts{
			IsOwner: c.OwnerID == viewerID, IsActive: true, IsFriend: c.IsFriend, Grant: c.Grant,
		}, c.Visibility)
		out = append(out, c)
	}
	return out, rows.Err()
}

// SharedCollectionByID loads one collection the viewer may reach by filtering the same
// projection used by the list endpoint, so both paths apply identical visibility rules.
func (s *Store) SharedCollectionByID(ctx context.Context, viewerID, id string) (*SharedCollection, error) {
	if !isUUID(id) {
		return nil, ErrNotFound
	}
	collections, err := s.ListSharedCollections(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	for i := range collections {
		if collections[i].ID == id {
			return &collections[i], nil
		}
	}
	return nil, ErrNotFound
}

// ShowAccessFact is one collection's contribution to a viewer's access to a show. A show may
// belong to several collections, so the effective permission is the union of allowed rows.
type ShowAccessFact struct {
	Visibility string
	IsOwner    bool
	IsFriend   bool
	IsBlocked  bool
	Grant      sharing.CollectionGrant
}

// ShowAccessFacts returns the collection facts that can grant access to one show. The viewer's
// active status is already guaranteed by RequireAuth; owner account status and blocks are
// encoded in the query so a blocked owner never grants access.
func (s *Store) ShowAccessFacts(ctx context.Context, viewerID, showID string) ([]ShowAccessFact, error) {
	if !isUUID(showID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		select c.visibility, c.owner_id = $1::uuid,
		       exists(select 1 from friendships f where f.status = 'accepted'
		         and ((f.requester_id = c.owner_id and f.addressee_id = $1::uuid)
		           or (f.requester_id = $1::uuid and f.addressee_id = c.owner_id))),
		       exists(select 1 from user_blocks b
		         where (b.blocker_id = c.owner_id and b.blocked_id = $1::uuid)
		            or (b.blocker_id = $1::uuid and b.blocked_id = c.owner_id)),
		       coalesce(g.can_view, false), coalesce(g.can_browse, false),
		       coalesce(g.can_stream, false), coalesce(g.can_download, false)
		from collection_items ci
		join media_collections c on c.id = ci.collection_id
		join animind_users owner on owner.id = c.owner_id and owner.account_status = 'active'
		left join collection_grants g on g.collection_id = c.id and g.user_id = $1::uuid
		where ci.show_id = $2::uuid`, viewerID, showID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ShowAccessFact, 0, 2)
	for rows.Next() {
		var fact ShowAccessFact
		if err := rows.Scan(&fact.Visibility, &fact.IsOwner, &fact.IsFriend, &fact.IsBlocked,
			&fact.Grant.CanView, &fact.Grant.CanBrowse, &fact.Grant.CanStream, &fact.Grant.CanDownload); err != nil {
			return nil, err
		}
		out = append(out, fact)
	}
	return out, rows.Err()
}

// VisibleShows returns a collection's show rows. The caller must have resolved access with
// SharedCollectionByID first; this query only assumes the collection id is already authorized.
func (s *Store) VisibleShows(ctx context.Context, collectionID string, limit, offset int, search, genre string) ([]Show, int64, error) {
	if !isUUID(collectionID) {
		return nil, 0, ErrNotFound
	}
	where := "ci.collection_id = $1::uuid"
	args := []any{collectionID}
	if trimmed := strings.TrimSpace(search); trimmed != "" {
		args = append(args, "%"+escapeLike(trimmed)+"%")
		n := len(args)
		where += fmt.Sprintf(` and (s.title ilike $%d or s.studio ilike $%d or s.synopsis ilike $%d)`, n, n, n)
	}
	if trimmed := strings.TrimSpace(genre); trimmed != "" {
		args = append(args, escapeLike(trimmed))
		where += fmt.Sprintf(` and $%d = any(s.genres)`, len(args))
	}

	var total int64
	if err := s.pool.QueryRow(ctx, `
		select count(*) from shows s
		join collection_items ci on ci.show_id = s.id
		where `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		select %s from shows s
		join collection_items ci on ci.show_id = s.id
		where %s
		order by s.title asc limit $%d offset $%d`,
		qualifiedShowColumns(), where, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]Show, 0, limit)
	for rows.Next() {
		var sh Show
		if err := rows.Scan(&sh.ID, &sh.Title, &sh.Synopsis, &sh.CoverImageURL, &sh.Genres, &sh.Rating,
			&sh.EpisodeCount, &sh.Studio, &sh.Status, &sh.Year, &sh.AnilistID,
			&sh.TrailerID, &sh.TrailerSite, &sh.TrailerThumbnail, &sh.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, sh)
	}
	return out, total, rows.Err()
}

func qualifiedShowColumns() string {
	return `
		s.id::text, s.title, s.synopsis, s.cover_image_url, s.genres, s.rating::float8,
		s.episode_count, s.studio, s.status, s.year, s.anilist_id,
		s.trailer_id, s.trailer_site, s.trailer_thumbnail, s.created_at`
}
