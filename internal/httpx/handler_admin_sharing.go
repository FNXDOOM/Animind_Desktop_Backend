package httpx

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"animind-backend-go/internal/repository"
	"animind-backend-go/internal/sharing"
)

// Administrative enrollment and account lifecycle endpoints. They reuse the existing admin
// session/CSRF surface but are JSON routes so both native clients and the embedded console can
// call the same operations.

type createInvitationRequest struct {
	Hint            *string `json:"hint,omitempty"`
	ExpiresAt       *string `json:"expires_at,omitempty"`
	MaxUses         int     `json:"max_uses"`
	AutoFriendOwner bool    `json:"auto_friend_owner"`
}

func (s *Server) handleAdminCreateInvitation(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req createInvitationRequest
	if err := DecodeJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "hint, expires_at, max_uses and auto_friend_owner are the accepted fields.")
		return
	}
	if req.MaxUses < 1 || req.MaxUses > 1000 {
		WriteError(w, http.StatusBadRequest, "max_uses must be between 1 and 1000.")
		return
	}
	var expiresAt *time.Time
	if req.ExpiresAt != nil && strings.TrimSpace(*req.ExpiresAt) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*req.ExpiresAt))
		if err != nil || !parsed.After(time.Now()) {
			WriteError(w, http.StatusBadRequest, "expires_at must be a future RFC3339 timestamp.")
			return
		}
		expiresAt = &parsed
	}
	code, err := sharing.NewInvitationCode()
	if err != nil {
		s.serverError(w, "Could not generate an invitation.", err)
		return
	}
	inv, err := s.store.CreateInvitation(r.Context(), sharing.HashCode(code), req.Hint,
		principal.UserID, expiresAt, req.MaxUses, req.AutoFriendOwner)
	if err != nil {
		s.serverError(w, "Could not create the invitation.", err)
		return
	}
	s.audit(r, principal.UserID, "invitation.create", "invitation", inv.ID, map[string]any{
		"max_uses": req.MaxUses, "auto_friend_owner": req.AutoFriendOwner,
	})
	// The plaintext code is shown exactly once: only its digest is persisted.
	WriteJSON(w, http.StatusCreated, map[string]any{"invitation": inv, "code": code})
}

func (s *Server) handleAdminListInvitations(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requirePrincipal(w, r); !ok {
		return
	}
	limit := QueryInt(r, "limit", 50, 1, 200)
	offset := QueryInt(r, "offset", 0, 0, 1_000_000)
	invitations, err := s.store.ListInvitations(r.Context(), limit, offset)
	if err != nil {
		s.serverError(w, "Could not list invitations.", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"invitations": invitations, "limit": limit, "offset": offset})
}

func (s *Server) handleAdminRevokeInvitation(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	id := Param(r, "id")
	if err := s.store.RevokeInvitation(r.Context(), id); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			WriteError(w, http.StatusNotFound, "Invitation not found.")
			return
		}
		s.serverError(w, "Could not revoke the invitation.", err)
		return
	}
	s.audit(r, principal.UserID, "invitation.revoke", "invitation", id, nil)
	WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) handleAdminApproveUser(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	userID := Param(r, "id")
	user, autoFriend, err := s.store.ApproveUser(r.Context(), userID, principal.UserID)
	if err != nil {
		s.writeStatusError(w, "Could not approve that account.", err)
		return
	}
	s.auth.InvalidateUser(r.Context(), userID)
	s.audit(r, principal.UserID, "user.approve", "user", userID, map[string]any{
		"auto_friend_owner": autoFriend,
	})
	WriteJSON(w, http.StatusOK, map[string]any{"user": user.Public(), "auto_friend_owner": autoFriend})
}

func (s *Server) handleAdminSetUserStatus(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	userID := Param(r, "id")
	status := Param(r, "status")
	if status != "suspended" && status != "active" && status != "removed" {
		WriteError(w, http.StatusBadRequest, "Unknown account status.")
		return
	}
	if userID == principal.UserID {
		WriteError(w, http.StatusBadRequest, "You cannot change your own account status.")
		return
	}
	if ownerID, err := s.store.PlatformOwnerID(r.Context()); err == nil && ownerID == userID {
		WriteError(w, http.StatusForbidden, "The platform owner's account cannot be suspended or removed.")
		return
	}
	user, err := s.store.SetAccountStatus(r.Context(), userID, status, status == "active")
	if err != nil {
		s.writeStatusError(w, "Could not update that account.", err)
		return
	}
	s.auth.InvalidateUser(r.Context(), userID)
	s.audit(r, principal.UserID, "user.status", "user", userID, map[string]any{"status": status})
	WriteJSON(w, http.StatusOK, map[string]any{"user": user.Public()})
}

func (s *Server) handleAdminClaimOwner(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req struct {
		UserID string `json:"user_id"`
	}
	if err := DecodeJSON(r, &req); err != nil || !repository.IsUUID(req.UserID) {
		WriteError(w, http.StatusBadRequest, "user_id must be a UUID of an administrator account.")
		return
	}
	user, err := s.store.UserByID(r.Context(), req.UserID)
	if err != nil {
		s.writeStatusError(w, "Could not load that account.", err)
		return
	}
	if !user.IsAdmin || user.AccountStatus != "active" {
		WriteError(w, http.StatusBadRequest, "Only an active administrator can become the platform owner.")
		return
	}
	if err := s.store.ClaimPlatformOwner(r.Context(), req.UserID, principal.UserID); err != nil {
		s.writeStatusError(w, "Could not claim platform ownership.", err)
		return
	}
	s.audit(r, principal.UserID, "owner.claim", "user", req.UserID, nil)
	WriteJSON(w, http.StatusOK, map[string]any{"user_id": req.UserID})
}

func (s *Server) writeStatusError(w http.ResponseWriter, fallback string, err error) {
	switch {
	case errors.Is(err, repository.ErrNotFound):
		WriteError(w, http.StatusNotFound, "Account not found.")
	case errors.Is(err, repository.ErrAccountNotPending):
		WriteError(w, http.StatusConflict, "Only pending accounts can be approved.")
	case errors.Is(err, repository.ErrOwnerAlreadyClaimed):
		WriteError(w, http.StatusConflict, "A platform owner has already been claimed.")
	default:
		s.serverError(w, fallback, err)
	}
}

// Server-rendered admin console pages. They call the same store methods as the JSON API so the
// two surfaces cannot drift in what they allow.

func (s *Server) handleAdminUIInvitations(w http.ResponseWriter, r *http.Request) {
	invitations, err := s.store.ListInvitations(r.Context(), 100, 0)
	if err != nil {
		s.serverError(w, "Could not load invitations.", err)
		return
	}
	s.renderAdmin(w, r, http.StatusOK, "invitations", adminInvitationsPage{
		adminChrome: s.chrome(w, r, "Invitations", "Issue and revoke enrollment codes", "invitations"),
		Invitations: invitations,
	})
}

func (s *Server) handleAdminUICreateInvitation(w http.ResponseWriter, r *http.Request) {
	principal := PrincipalFromContext(r.Context())
	if principal == nil {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/admin/invitations?error=flags_missing", http.StatusSeeOther)
		return
	}
	maxUses, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("max_uses")))
	if err != nil || maxUses < 1 || maxUses > 1000 {
		http.Redirect(w, r, "/admin/invitations?error=flags_missing", http.StatusSeeOther)
		return
	}
	var expiresAt *time.Time
	if raw := strings.TrimSpace(r.PostFormValue("expires_at")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil || !parsed.After(time.Now()) {
			http.Redirect(w, r, "/admin/invitations?error=flags_missing", http.StatusSeeOther)
			return
		}
		expiresAt = &parsed
	}
	hint := strings.TrimSpace(r.PostFormValue("hint"))
	var hintPtr *string
	if hint != "" {
		hintPtr = &hint
	}
	code, err := sharing.NewInvitationCode()
	if err != nil {
		s.serverError(w, "Could not generate an invitation.", err)
		return
	}
	if _, err := s.store.CreateInvitation(r.Context(), sharing.HashCode(code), hintPtr,
		principal.UserID, expiresAt, maxUses, r.PostFormValue("auto_friend") == "on"); err != nil {
		s.serverError(w, "Could not create the invitation.", err)
		return
	}
	s.audit(r, principal.UserID, "invitation.create", "invitation", "", nil)
	invitations, err := s.store.ListInvitations(r.Context(), 100, 0)
	if err != nil {
		s.serverError(w, "Could not load invitations.", err)
		return
	}
	s.renderAdmin(w, r, http.StatusCreated, "invitations", adminInvitationsPage{
		adminChrome: s.chrome(w, r, "Invitations", "Copy this code now; it will not be shown again", "invitations"),
		Invitations: invitations, CreatedCode: code,
	})
}

func (s *Server) handleAdminUIRevokeInvitation(w http.ResponseWriter, r *http.Request) {
	principal := PrincipalFromContext(r.Context())
	if principal == nil {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	id := Param(r, "id")
	if err := s.store.RevokeInvitation(r.Context(), id); err != nil {
		s.audit(r, principal.UserID, "invitation.revoke.failed", "invitation", id, nil)
		http.Redirect(w, r, "/admin/invitations?error=update_failed", http.StatusSeeOther)
		return
	}
	s.audit(r, principal.UserID, "invitation.revoke", "invitation", id, nil)
	http.Redirect(w, r, "/admin/invitations?notice=invitation_revoked", http.StatusSeeOther)
}

func (s *Server) handleAdminUIApproveUser(w http.ResponseWriter, r *http.Request) {
	principal := PrincipalFromContext(r.Context())
	if principal == nil {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	userID := Param(r, "id")
	if _, _, err := s.store.ApproveUser(r.Context(), userID, principal.UserID); err != nil {
		s.audit(r, principal.UserID, "user.approve.failed", "user", userID, nil)
		http.Redirect(w, r, "/admin/users?error=update_failed", http.StatusSeeOther)
		return
	}
	s.auth.InvalidateUser(r.Context(), userID)
	s.audit(r, principal.UserID, "user.approve", "user", userID, nil)
	http.Redirect(w, r, "/admin/users?notice=user_approved", http.StatusSeeOther)
}

func (s *Server) handleAdminUIClaimOwner(w http.ResponseWriter, r *http.Request) {
	principal := PrincipalFromContext(r.Context())
	if principal == nil {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	if err := s.store.ClaimPlatformOwner(r.Context(), principal.UserID, principal.UserID); err != nil {
		s.audit(r, principal.UserID, "owner.claim.failed", "user", principal.UserID, nil)
		http.Redirect(w, r, "/admin?error=update_failed", http.StatusSeeOther)
		return
	}
	s.audit(r, principal.UserID, "owner.claim", "user", principal.UserID, nil)
	http.Redirect(w, r, "/admin?notice=owner_claimed", http.StatusSeeOther)
}

// audit never blocks or fails an administrative action. A broken audit sink is surfaced in
// logs for the operator, not as a confusing error on an otherwise successful form submission.
func (s *Server) audit(r *http.Request, actorID, action, targetType, targetID string, detail map[string]any) {
	if s.store == nil {
		return
	}
	if err := s.store.WriteAudit(r.Context(), actorID, action, targetType, targetID, detail); err != nil && s.logger != nil {
		s.logger.Warn("admin audit write failed", slog.String("action", action), slog.String("error", err.Error()))
	}
}
