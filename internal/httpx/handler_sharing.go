package httpx

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"animind-backend-go/internal/auth"
	"animind-backend-go/internal/repository"
	"animind-backend-go/internal/sharing"
)

// Collection management and shared-library browsing. Owner routes are scoped by the session's
// user id; viewer routes resolve access from relationships and grants on every request.

type collectionRequest struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	Visibility  string  `json:"visibility"`
}

func validCollectionRequest(req collectionRequest) bool {
	name := strings.TrimSpace(req.Name)
	return len(name) >= 2 && len(name) <= 80 && sharing.ValidVisibility(sharing.Visibility(req.Visibility))
}

func (s *Server) handleListOwnCollections(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	collections, err := s.store.ListCollections(r.Context(), principal.UserID)
	if err != nil {
		s.serverError(w, "Could not list your collections.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"collections": collections})
}

func (s *Server) handleCreateCollection(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req collectionRequest
	if err := DecodeJSON(r, &req); err != nil || !validCollectionRequest(req) {
		WriteError(w, http.StatusBadRequest, "name must be 2-80 characters and visibility must be private, friends, selected or approved.")
		return
	}
	collection, err := s.store.CreateCollection(r.Context(), principal.UserID, req.Name, req.Description, req.Visibility)
	if err != nil {
		s.serverError(w, "Could not create the collection.", err)
		return
	}
	s.auditShare(r, principal.UserID, "collection.create", collection.ID, map[string]any{"visibility": req.Visibility})
	WriteJSON(w, http.StatusCreated, map[string]any{"collection": collection})
}

func (s *Server) handleUpdateCollection(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req collectionRequest
	if err := DecodeJSON(r, &req); err != nil || !validCollectionRequest(req) {
		WriteError(w, http.StatusBadRequest, "name must be 2-80 characters and visibility must be private, friends, selected or approved.")
		return
	}
	collection, err := s.store.UpdateCollection(r.Context(), principal.UserID, Param(r, "id"), req.Name, req.Description, req.Visibility)
	if err != nil {
		s.writeSharingError(w, "Could not update the collection.", err)
		return
	}
	s.auditShare(r, principal.UserID, "collection.update", collection.ID, map[string]any{"visibility": req.Visibility})
	WriteJSON(w, http.StatusOK, map[string]any{"collection": collection})
}

func (s *Server) handleDeleteCollection(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	id := Param(r, "id")
	if err := s.store.DeleteCollection(r.Context(), principal.UserID, id); err != nil {
		s.writeSharingError(w, "Could not delete the collection.", err)
		return
	}
	s.auditShare(r, principal.UserID, "collection.delete", id, nil)
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) handleAddCollectionShow(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req struct {
		ShowID string `json:"show_id"`
	}
	if err := DecodeJSON(r, &req); err != nil || !repository.IsUUID(req.ShowID) {
		WriteError(w, http.StatusBadRequest, "show_id must be a UUID.")
		return
	}
	if err := s.store.AddShowToCollection(r.Context(), principal.UserID, Param(r, "id"), req.ShowID); err != nil {
		s.writeSharingError(w, "Could not add that show.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) handleRemoveCollectionShow(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := s.store.RemoveShowFromCollection(r.Context(), principal.UserID, Param(r, "id"), Param(r, "showID")); err != nil {
		s.writeSharingError(w, "Could not remove that show.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

type collectionGrantRequest struct {
	CanView     bool `json:"can_view"`
	CanBrowse   bool `json:"can_browse"`
	CanStream   bool `json:"can_stream"`
	CanDownload bool `json:"can_download"`
}

func (s *Server) handleSetCollectionGrant(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req collectionGrantRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "A JSON permission object is required.")
		return
	}
	if req.CanStream && !req.CanBrowse || req.CanDownload && !req.CanStream {
		WriteError(w, http.StatusBadRequest, "streaming requires browsing, and downloading requires streaming.")
		return
	}
	userID := Param(r, "userID")
	friends, err := s.store.AreFriends(r.Context(), principal.UserID, userID)
	if err != nil {
		s.serverError(w, "Could not check that friendship.", err)
		return
	}
	if !friends {
		WriteError(w, http.StatusForbidden, "Only an accepted friend can receive a selected-friend grant.")
		return
	}
	grant := sharing.CollectionGrant{
		CanView: req.CanView, CanBrowse: req.CanBrowse,
		CanStream: req.CanStream, CanDownload: req.CanDownload,
	}
	if err := s.store.SetCollectionGrant(r.Context(), principal.UserID, Param(r, "id"), userID, grant); err != nil {
		s.writeSharingError(w, "Could not save the grant.", err)
		return
	}
	s.auditShare(r, principal.UserID, "collection.grant", userID, map[string]any{
		"collection_id": Param(r, "id"), "can_view": req.CanView,
		"can_browse": req.CanBrowse, "can_stream": req.CanStream, "can_download": req.CanDownload,
	})
	WriteJSON(w, http.StatusOK, map[string]any{"success": true, "permissions": sharing.CollectionPermissions(
		sharing.ViewerFacts{IsActive: true, IsFriend: true, Grant: grant}, sharing.VisibilitySelected,
	)})
}

func (s *Server) handleListCollectionGrants(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	grants, err := s.store.ListCollectionGrants(r.Context(), principal.UserID, Param(r, "id"))
	if err != nil {
		s.writeSharingError(w, "Could not list grants.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"grants": grants})
}

func (s *Server) handleListSharedCollections(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	collections, err := s.store.ListSharedCollections(r.Context(), principal.UserID)
	if err != nil {
		s.serverError(w, "Could not load shared libraries.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"collections": collections})
}

func (s *Server) handleSharedCollectionShows(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	collection, err := s.store.SharedCollectionByID(r.Context(), principal.UserID, Param(r, "id"))
	if err != nil {
		s.writeSharingError(w, "That library is not available.", err)
		return
	}
	if !collection.Access.CanView {
		WriteErrorCode(w, http.StatusForbidden, "library_forbidden", "You may not view this library.")
		return
	}
	shows, total, err := s.store.VisibleShows(r.Context(), collection.ID,
		QueryInt(r, "limit", 50, 1, 200), QueryInt(r, "offset", 0, 0, 1_000_000),
		r.URL.Query().Get("q"), r.URL.Query().Get("genre"))
	if err != nil {
		s.serverError(w, "Could not load the shared library.", err)
		return
	}
	deduped := dedupeShows(shows)
	items := make([]showListItem, 0, len(deduped))
	for _, show := range deduped {
		items = append(items, showToItem(show))
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"data": items, "total": len(items), "rawTotal": total,
		"permissions": collection.Access,
	})
}

// showAccess computes the union of every collection that grants this viewer access to a show.
func (s *Server) showAccess(r *http.Request, userID, showID string) (sharing.CollectionAccess, error) {
	facts, err := s.store.ShowAccessFacts(r.Context(), userID, showID)
	if err != nil {
		return sharing.CollectionAccess{}, err
	}
	access := sharing.CollectionAccess{}
	for _, fact := range facts {
		current := sharing.CollectionPermissions(sharing.ViewerFacts{
			IsOwner: fact.IsOwner, IsActive: true, IsFriend: fact.IsFriend,
			IsBlocked: fact.IsBlocked, Grant: fact.Grant,
		}, sharing.Visibility(fact.Visibility))
		access.CanView = access.CanView || current.CanView
		access.CanBrowse = access.CanBrowse || current.CanBrowse
		access.CanStream = access.CanStream || current.CanStream
		access.CanDownload = access.CanDownload || current.CanDownload
	}
	return access, nil
}

func (s *Server) handleSharedShowDetail(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	showID := Param(r, "id")
	access, err := s.showAccess(r, principal.UserID, showID)
	if err != nil {
		s.serverError(w, "Could not check library access.", err)
		return
	}
	if !access.CanBrowse {
		WriteErrorCode(w, http.StatusForbidden, "show_forbidden", "You may not browse this title.")
		return
	}
	show, err := s.store.ShowByIDText(r.Context(), showID)
	if err != nil {
		s.writeSharingError(w, "Show not found.", err)
		return
	}
	episodes, err := s.store.EpisodesForShow(r.Context(), show.ID)
	if err != nil {
		s.serverError(w, "Could not load episodes.", err)
		return
	}
	items := make([]episodeListItem, 0, len(episodes))
	for _, episode := range episodes {
		items = append(items, episodeListItem{
			ID: episode.ID, SeasonNumber: episode.SeasonNumber, ContentType: episode.ContentType,
			EpisodeNumber: episode.EpisodeNumber, Title: episode.Title, Thumbnail: episode.Thumbnail,
			Duration: episode.Duration, CreatedAt: episode.CreatedAt,
		})
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"show": showToItem(*show), "episodes": items, "permissions": access,
	})
}

type profileShareRequest struct {
	Favorites bool `json:"favorites"`
	Watchlist bool `json:"watchlist"`
	History   bool `json:"history"`
	Ratings   bool `json:"ratings"`
}

func (s *Server) handleListProfileShares(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	shares, err := s.store.ListProfileShares(r.Context(), principal.UserID)
	if err != nil {
		s.serverError(w, "Could not list profile shares.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"shares": shares})
}

func (s *Server) handleSetProfileShare(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req profileShareRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "A JSON permission object is required.")
		return
	}
	viewerID := Param(r, "userID")
	friends, err := s.store.AreFriends(r.Context(), principal.UserID, viewerID)
	if err != nil {
		s.serverError(w, "Could not check that friendship.", err)
		return
	}
	if !friends {
		WriteError(w, http.StatusForbidden, "Only an accepted friend can receive profile access.")
		return
	}
	share := repository.ProfileShare{
		OwnerID: principal.UserID, ViewerID: viewerID,
		Favorites: req.Favorites, Watchlist: req.Watchlist, History: req.History, Ratings: req.Ratings,
	}
	if err := s.store.SetProfileShare(r.Context(), principal.UserID, viewerID, share); err != nil {
		s.writeSharingError(w, "Could not save the profile share.", err)
		return
	}
	s.auditShare(r, principal.UserID, "profile_share.set", viewerID, map[string]any{
		"favorites": req.Favorites, "watchlist": req.Watchlist, "history": req.History, "ratings": req.Ratings,
	})
	WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleDeleteProfileShare(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteProfileShare(r.Context(), principal.UserID, Param(r, "userID")); err != nil {
		s.writeSharingError(w, "Could not revoke the profile share.", err)
		return
	}
	s.auditShare(r, principal.UserID, "profile_share.delete", Param(r, "userID"), nil)
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

// effectiveShowAccess keeps the legacy catalog usable until an owner is claimed. Once an owner
// exists, every hosted show must be reached through a collection grant.
func (s *Server) effectiveShowAccess(r *http.Request, userID, showID string) (sharing.CollectionAccess, bool, error) {
	if _, err := s.store.PlatformOwnerID(r.Context()); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return sharing.CollectionAccess{true, true, true, true}, false, nil
		}
		return sharing.CollectionAccess{}, false, err
	}
	access, err := s.showAccess(r, userID, showID)
	return access, true, err
}

// optionalPrincipal resolves a credential without turning a missing one into an error, so the
// catalog can answer with 401 only after it knows privacy has been enabled.
func (s *Server) optionalPrincipal(r *http.Request) (*auth.Principal, error) {
	token := s.credential(r)
	if token == "" {
		return nil, nil
	}
	ctx := auth.WithClient(r.Context(), auth.Client{
		UserAgent: r.UserAgent(), IPAddress: ClientIP(r, s.cfg.TrustProxy),
	})
	return s.auth.Authenticate(ctx, token)
}

func (s *Server) writeSharingError(w http.ResponseWriter, fallback string, err error) {
	switch {
	case errors.Is(err, repository.ErrNotFound), errors.Is(err, repository.ErrUserNotFound):
		WriteError(w, http.StatusNotFound, "The requested resource was not found.")
	default:
		s.serverError(w, fallback, err)
	}
}

func (s *Server) auditShare(r *http.Request, actorID, action, targetID string, detail map[string]any) {
	if s.store == nil {
		return
	}
	if err := s.store.WriteAudit(r.Context(), actorID, action, "collection", targetID, detail); err != nil && s.logger != nil {
		s.logger.Warn("sharing audit write failed", slog.String("action", action), slog.Any("error", err))
	}
}
