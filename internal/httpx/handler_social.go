package httpx

import (
	"errors"
	"log/slog"
	"net/http"

	"animind-backend-go/internal/repository"
	"animind-backend-go/internal/sharing"
)

// Friendship and notification endpoints. Every query is scoped by the authenticated user id;
// no client-supplied "owner" field is trusted.

func (s *Server) handleFriendCode(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	code, err := s.store.FriendCode(r.Context(), principal.UserID)
	if err != nil {
		s.writeRelationshipError(w, "Could not load your friend code.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]string{"friend_code": code})
}

func (s *Server) handleSearchUsers(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	query := r.URL.Query().Get("q")
	if len(query) > 64 {
		WriteError(w, http.StatusBadRequest, "q must be at most 64 characters.")
		return
	}
	users, err := s.store.FindUsers(r.Context(), principal.UserID, query, QueryInt(r, "limit", 20, 1, 50))
	if err != nil {
		s.serverError(w, "Could not search users.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"users": users})
}

type friendRequestRequest struct {
	UserID     string `json:"user_id,omitempty"`
	FriendCode string `json:"friend_code,omitempty"`
}

func (s *Server) handleSendFriendRequest(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req friendRequestRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "Provide user_id or friend_code.")
		return
	}
	targetID := req.UserID
	if req.FriendCode != "" {
		profile, err := s.store.UserByFriendCode(r.Context(), sharing.NormalizeCode(req.FriendCode))
		if err != nil {
			s.writeRelationshipError(w, "No active user has that friend code.", err)
			return
		}
		targetID = profile.ID
	}
	if targetID == "" {
		WriteError(w, http.StatusBadRequest, "Provide user_id or friend_code.")
		return
	}
	request, err := s.store.CreateFriendRequest(r.Context(), principal.UserID, targetID)
	if err != nil {
		s.writeRelationshipError(w, "Could not send the friend request.", err)
		return
	}
	title := principal.Username + " sent you a friend request"
	dedupe := "friend-request:" + principal.UserID + ":" + targetID
	if err := s.store.CreateNotification(r.Context(), targetID, "friend_request", title, nil,
		&principal.UserID, stringPtr("friend_requests"), &request.ID, &dedupe); err != nil {
		s.logger.Warn("could not create friend request notification", slog.Any("error", err))
	}
	WriteJSON(w, http.StatusCreated, map[string]any{"request": request})
}

func (s *Server) handleListFriendRequests(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	incoming, outgoing, err := s.store.ListFriendRequests(r.Context(), principal.UserID)
	if err != nil {
		s.serverError(w, "Could not list friend requests.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"incoming": incoming, "outgoing": outgoing})
}

func (s *Server) handleRespondFriendRequest(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	action := Param(r, "action")
	request, err := s.store.RespondFriendRequest(r.Context(), principal.UserID, Param(r, "id"), action)
	if err != nil {
		s.writeRelationshipError(w, "Could not update that friend request.", err)
		return
	}
	if action == "accept" {
		title := principal.Username + " accepted your friend request"
		dedupe := "friend-accepted:" + principal.UserID + ":" + request.UserID
		if err := s.store.CreateNotification(r.Context(), request.UserID, "friend_accepted", title, nil,
			&principal.UserID, stringPtr("friends"), stringPtr(request.UserID), &dedupe); err != nil {
			s.logger.Warn("could not create friend acceptance notification", slog.Any("error", err))
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"request": request})
}

func (s *Server) handleListFriends(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	friends, err := s.store.ListFriends(r.Context(), principal.UserID)
	if err != nil {
		s.serverError(w, "Could not list friends.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"friends": friends})
}

func (s *Server) handleRemoveFriend(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := s.store.RemoveFriend(r.Context(), principal.UserID, Param(r, "id")); err != nil {
		s.writeRelationshipError(w, "Could not remove that friend.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) handleBlockUser(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	otherID := Param(r, "id")
	if err := s.store.BlockUser(r.Context(), principal.UserID, otherID); err != nil {
		s.writeRelationshipError(w, "Could not block that user.", err)
		return
	}
	s.auth.InvalidateUser(r.Context(), principal.UserID)
	s.auth.InvalidateUser(r.Context(), otherID)
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) handleUnblockUser(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := s.store.UnblockUser(r.Context(), principal.UserID, Param(r, "id")); err != nil {
		s.writeRelationshipError(w, "You have not blocked that user.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	items, err := s.store.ListNotifications(r.Context(), principal.UserID,
		QueryInt(r, "limit", 50, 1, 100), QueryInt(r, "offset", 0, 0, 1_000_000))
	if err != nil {
		s.serverError(w, "Could not load notifications.", err)
		return
	}
	unread, err := s.store.UnreadNotificationCount(r.Context(), principal.UserID)
	if err != nil {
		s.serverError(w, "Could not count unread notifications.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"notifications": items, "unread": unread})
}

func (s *Server) handleReadNotification(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := s.store.MarkNotificationRead(r.Context(), principal.UserID, Param(r, "id")); err != nil {
		s.writeRelationshipError(w, "Notification not found.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) writeRelationshipError(w http.ResponseWriter, fallback string, err error) {
	switch {
	case errors.Is(err, repository.ErrNotFound),
		errors.Is(err, repository.ErrUserNotFound),
		errors.Is(err, repository.ErrFriendRequestGone):
		WriteError(w, http.StatusNotFound, "The requested user or relationship was not found.")
	case errors.Is(err, repository.ErrCannotFriendSelf):
		WriteError(w, http.StatusBadRequest, "You cannot friend yourself.")
	case errors.Is(err, repository.ErrAlreadyFriends):
		WriteError(w, http.StatusConflict, "You are already friends.")
	case errors.Is(err, repository.ErrNotRequestRecipient):
		WriteError(w, http.StatusForbidden, "Only the recipient can answer a friend request.")
	default:
		s.serverError(w, fallback, err)
	}
}

func stringPtr(value string) *string { return &value }
