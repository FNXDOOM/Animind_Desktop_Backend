package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"animind-backend-go/internal/cache"
	"animind-backend-go/internal/config"
	"animind-backend-go/internal/repository"
	"animind-backend-go/internal/sharing"
)

// Service is the whole authentication surface: accounts, credentials and sessions.
// Knowing nothing about HTTP keeps every security decision in one testable place.
type Service struct {
	store  *repository.Store
	signer *Signer
	cfg    *config.Config
	google *Google
	logger *slog.Logger
	// credentials is nil when no shared store is configured.
	credentials *credentialCache
	// stateCache is used for atomic, single-use OAuth state consumption.
	stateCache cache.Store
	stateMu    sync.Mutex
	localState map[string]time.Time
	// loginLimiter scopes failed-password lockouts to the initiating source and never mutates
	// the account row, so one client cannot lock every client out of an account.
	loginLimiter cache.Limiter
}

// NewService wires the service to its dependencies; a nil stateCache sends every credential
// resolution to the database.
func NewService(store *repository.Store, signer *Signer, cfg *config.Config, google *Google, stateCache cache.Store, logger *slog.Logger) *Service {
	return &Service{
		store: store, signer: signer, cfg: cfg, google: google, logger: logger,
		credentials: newCredentialCache(stateCache, cfg, logger),
		stateCache:  stateCache, localState: make(map[string]time.Time), loginLimiter: stateCache,
	}
}

type loginSourceContextKey struct{}

// WithLoginSource attaches the server-observed client identity to a login attempt. Direct
// service callers keep the existing Login API and get no source-scoped throttling.
func WithLoginSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, loginSourceContextKey{}, strings.TrimSpace(source))
}

func loginSource(ctx context.Context) string {
	source, _ := ctx.Value(loginSourceContextKey{}).(string)
	return source
}

// cachedCredential reads one resolved token from shared state.
func (s *Service) cachedCredential(ctx context.Context, key string) (*Principal, bool) {
	if s.credentials == nil {
		return nil, false
	}
	return s.credentials.lookup(ctx, key)
}

// rememberCredential publishes a resolution until the row behind it stops being valid.
func (s *Service) rememberCredential(ctx context.Context, key string, p *Principal, expiresAt time.Time) {
	if s.credentials == nil {
		return
	}
	s.credentials.remember(ctx, key, p, expiresAt)
}

// InvalidateUser drops cached identity for one account. Callers that write user rows directly
// (the admin flag) must call it, or the change stays invisible until the entry expires.
func (s *Service) InvalidateUser(ctx context.Context, userID string) {
	if s.credentials == nil {
		return
	}
	s.credentials.invalidateUser(ctx, userID)
}

// Principal is an authenticated caller.
type Principal struct {
	UserID   string `json:"-"`
	Email    string `json:"-"`
	Username string `json:"-"`
	IsAdmin  bool   `json:"-"`
	// AccountStatus is mirrored into cached credentials so a suspended account cannot keep
	// using a token resolved before the status write.
	AccountStatus string `json:"-"`
	// Kind is how the caller proved identity: "web" or "desktop".
	Kind string `json:"-"`
	// WebSessionRowID identifies the web session row, used for logout and sliding expiry.
	WebSessionRowID string `json:"-"`
	// DesktopSessionID identifies the pinned desktop session, echoed to the player.
	DesktopSessionID string `json:"-"`
}

// IsWeb reports whether the caller is a browser session.
func (p *Principal) IsWeb() bool { return p.Kind == "web" }

// LoginResult is the outcome of a successful credential check.
type LoginResult struct {
	User         *repository.PublicUser
	SessionToken string
	ExpiresAt    time.Time
}

// DesktopTokens is the desktop credential pair handed to the player.
type DesktopTokens struct {
	UserID                string
	SessionID             string
	AccessToken           string
	RefreshToken          string
	ExpiresIn             int
	AccessTokenExpiresAt  time.Time
	RefreshTokenExpiresAt time.Time
}

// Credential and lifecycle errors.
var (
	ErrInvalidCredentials = errors.New("email or password is incorrect")
	ErrAccountLocked      = errors.New("too many failed attempts, try again later")
	ErrEmailTaken         = errors.New("an account with that email already exists")
	ErrSignupDisabled     = errors.New("account creation is disabled on this server")
	ErrAccountNotActive   = errors.New("this account is not active")
	ErrNotAuthenticated   = errors.New("authentication required")
	ErrPasswordIncorrect  = errors.New("current password is incorrect")
	ErrPasswordNotSet     = errors.New("this account signs in with Google")
	ErrTokenInvalid       = errors.New("token is not valid")
	// ErrInvalidAvatarURL is returned when a profile update carries a URL that could execute in
	// a browser, such as a javascript: link.
	ErrInvalidAvatarURL = errors.New("avatar_url must be an http or https URL")
	// ErrAccountLinkRequired is returned when a provider sign-in matches an existing password
	// account; linking on email alone would attach a verified identity to the wrong owner.
	ErrAccountLinkRequired = errors.New("this address already has a password account; sign in with that password")
)

// touchInterval throttles session last-used writes: a browser hits the API many times per
// second, so rewriting the row every time would dominate request cost.
const touchInterval = time.Minute

// ── Password accounts ────────────────────────────────────────────────────────

// SignUp creates a password account and signs it in. Uniqueness is on the normalized email,
// and the hash is derived before the insert so a rejected row leaves no plaintext behind.
func (s *Service) SignUp(ctx context.Context, rawEmail, password, rawUsername string) (*LoginResult, error) {
	if !s.cfg.Auth.AllowSignup {
		return nil, ErrSignupDisabled
	}
	email := NormalizeEmail(rawEmail)
	if err := ValidateEmail(email); err != nil {
		return nil, err
	}
	if err := ValidatePasswordStrength(password); err != nil {
		return nil, err
	}
	username := strings.TrimSpace(rawUsername)
	if username == "" {
		username = UsernameFromEmail(email)
	}
	if err := ValidateUsername(username); err != nil {
		return nil, err
	}

	avatar := DefaultAvatar(username)
	hash, err := HashPassword(password, s.argon2Params())
	if err != nil {
		return nil, err
	}

	user, err := s.store.CreateUser(ctx, email, email, username, &avatar, &hash)
	if err != nil {
		if repository.IsUniqueViolation(err) {
			return nil, ErrEmailTaken
		}
		return nil, fmt.Errorf("auth: create user: %w", err)
	}
	s.logger.Info("account created", slog.String("user_id", user.ID), slog.String("method", "password"))
	return s.SignInUser(ctx, user.ID, "web", false)
}

// SignUpWithInvitation creates a pending account in exchange for a valid invitation code. It
// deliberately returns no session: the administrator must approve the account first, and the
// client shows the pending state instead of a misleading signed-in screen.
func (s *Service) SignUpWithInvitation(ctx context.Context, rawEmail, password, rawUsername, invitationCode string) (*repository.User, bool, error) {
	email := NormalizeEmail(rawEmail)
	if err := ValidateEmail(email); err != nil {
		return nil, false, err
	}
	if err := ValidatePasswordStrength(password); err != nil {
		return nil, false, err
	}
	username := strings.TrimSpace(rawUsername)
	if username == "" {
		username = UsernameFromEmail(email)
	}
	if err := ValidateUsername(username); err != nil {
		return nil, false, err
	}

	avatar := DefaultAvatar(username)
	hash, err := HashPassword(password, s.argon2Params())
	if err != nil {
		return nil, false, err
	}
	codeHash := sharing.HashCode(invitationCode)

	for attempt := 0; attempt < 5; attempt++ {
		friendCode, err := sharing.NewFriendCode()
		if err != nil {
			return nil, false, err
		}
		user, autoFriend, err := s.store.RedeemInvitationAndCreateUser(ctx, repository.NewInvitationInput{
			Email: email, EmailNormalized: email, Username: username,
			AvatarURL: &avatar, PasswordHash: hash, FriendCode: friendCode, CodeHash: codeHash,
		})
		if errors.Is(err, repository.ErrFriendCodeCollision) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		s.logger.Info("invited account registered, awaiting approval", slog.String("user_id", user.ID))
		return user, autoFriend, nil
	}
	return nil, false, repository.ErrFriendCodeCollision
}

// Login verifies a password and starts a web session. An unknown email still pays for an
// argon2id run (burnTime), so response time does not disclose whether the account exists.
func (s *Service) Login(ctx context.Context, rawEmail, password string) (*LoginResult, error) {
	email := NormalizeEmail(rawEmail)
	if err := ValidateEmail(email); err != nil || password == "" {
		s.burnTime(ctx)
		return nil, ErrInvalidCredentials
	}

	user, err := s.store.UserByEmailNormalized(ctx, email)
	if errors.Is(err, repository.ErrNotFound) {
		s.burnTime(ctx)
		// Count the attempt even when no account exists: otherwise the lockout response
		// itself tells an attacker that the address is registered.
		if s.recordLoginFailure(ctx, email) {
			return nil, ErrAccountLocked
		}
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}

	if user.PasswordHash == nil || *user.PasswordHash == "" {
		// Identity-only account: it must sign in through its provider. Count it into the same
		// source-scoped window so its response matches a bad password on a password account.
		if s.recordLoginFailure(ctx, email) {
			return nil, ErrAccountLocked
		}
		return nil, ErrInvalidCredentials
	}

	needsRehash, err := VerifyPasswordAgainstCurrent(password, *user.PasswordHash, s.argon2Params())
	if err != nil {
		if errors.Is(err, ErrHashMismatch) {
			if s.recordLoginFailure(ctx, email) {
				return nil, ErrAccountLocked
			}
			return nil, ErrInvalidCredentials
		}
		// A corrupt stored hash is a server-side defect, not a user error.
		s.logger.Error("stored password hash unreadable", slog.String("user_id", user.ID), slog.String("error", err.Error()))
		return nil, ErrInvalidCredentials
	}

	if err := s.store.ClearFailedLogins(ctx, user.ID); err != nil {
		s.logger.Warn("could not clear login failures", slog.String("error", err.Error()))
	}
	s.clearLoginFailures(ctx, email)
	if needsRehash {
		// Parameters were raised since the hash was written; upgrade it now that the
		// plaintext is available.
		if fresh, hashErr := HashPassword(password, s.argon2Params()); hashErr == nil {
			if updateErr := s.store.UpdatePassword(ctx, user.ID, fresh); updateErr != nil {
				s.logger.Warn("could not upgrade password hash", slog.String("error", updateErr.Error()))
			}
		}
	}

	return s.SignInUser(ctx, user.ID, "web", false)
}

// loginFailureKey scopes lockouts to the normalized account plus the server-observed source,
// so a failed login slows one attacker without locking other browsers out of the account.
func (s *Service) loginFailureKey(ctx context.Context, email string) string {
	source := loginSource(ctx)
	if source == "" || s.loginLimiter == nil {
		return ""
	}
	return cache.RateKey("login-failure", HashToken(email+"\x00"+source))
}

func (s *Service) recordLoginFailure(ctx context.Context, email string) bool {
	key := s.loginFailureKey(ctx, email)
	if key == "" || s.cfg.Auth.MaxFailedLogins <= 0 || s.cfg.Auth.FailedLoginLockout <= 0 {
		return false
	}
	decision, err := s.loginLimiter.Allow(ctx, key, s.cfg.Auth.MaxFailedLogins, s.cfg.Auth.FailedLoginLockout)
	if err != nil {
		// A limiter outage must not turn a login outage into an account outage.
		if s.logger != nil {
			s.logger.Warn("login failure limiter unavailable", slog.String("error", err.Error()))
		}
		return false
	}
	return !decision.Allowed || decision.Remaining == 0
}

func (s *Service) clearLoginFailures(ctx context.Context, email string) {
	key := s.loginFailureKey(ctx, email)
	if key == "" || s.stateCache == nil {
		return
	}
	if err := s.stateCache.Delete(ctx, key); err != nil && s.logger != nil {
		s.logger.Warn("could not clear login failures", slog.String("error", err.Error()))
	}
}

// SignInUser opens a web session for an existing account and returns its token.
// rememberMe extends its lifetime to the configured "stay signed in" window.
func (s *Service) SignInUser(ctx context.Context, userID, deviceName string, rememberMe bool) (*LoginResult, error) {
	user, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user.AccountStatus != "active" {
		return nil, ErrAccountNotActive
	}

	token, err := NewWebSessionToken()
	if err != nil {
		return nil, err
	}
	ttl := s.cfg.Auth.WebSessionTTL
	if rememberMe {
		ttl = s.cfg.Auth.RememberMeTTL
	}
	expiresAt := time.Now().Add(ttl)

	if _, err := s.store.CreateWebSession(ctx, userID, HashToken(token), deviceName, userAgent(ctx), clientIP(ctx), rememberMe, expiresAt); err != nil {
		return nil, fmt.Errorf("auth: create web session: %w", err)
	}
	return &LoginResult{User: user.Public(), SessionToken: token, ExpiresAt: expiresAt}, nil
}

// ── Credential verification ──────────────────────────────────────────────────

// Authenticate resolves any bearer credential to a principal. Web sessions hit their
// indexed row directly; desktop tokens are signature-checked before theirs.
func (s *Service) Authenticate(ctx context.Context, token string) (*Principal, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrNotAuthenticated
	}

	var principal *Principal
	var err error
	switch Kind(token) {
	case TokenDesktopAccess:
		principal, err = s.authenticateDesktop(ctx, token)
	case TokenWebSession:
		principal, err = s.authenticateWeb(ctx, token)
	default:
		return nil, ErrTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	if principal.AccountStatus != "active" {
		return nil, ErrAccountNotActive
	}
	return principal, nil
}

func (s *Service) authenticateDesktop(ctx context.Context, token string) (*Principal, error) {
	// Stateless signature first: a forged token is rejected without a cache or database read.
	claims, err := s.signer.VerifyDesktopAccessToken(token)
	if err != nil {
		return nil, ErrTokenInvalid
	}
	key := credentialKey("desktop", token)
	if principal, ok := s.cachedCredential(ctx, key); ok {
		return principal, nil
	}
	session, err := s.store.DesktopSessionByAccessHash(ctx, HashToken(token))
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrTokenInvalid
		}
		return nil, err
	}
	// The row must describe the same identity the signature claims; otherwise a token
	// re-issued against a different session would be accepted.
	if session.UserID != claims.UserID || session.SessionID != claims.SessionID {
		return nil, ErrTokenInvalid
	}
	user, err := s.store.UserByID(ctx, session.UserID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrTokenInvalid
		}
		return nil, err
	}
	principal := &Principal{
		UserID: user.ID, Email: user.Email, Username: user.Username, IsAdmin: user.IsAdmin,
		AccountStatus: user.AccountStatus, Kind: "desktop", DesktopSessionID: session.SessionID,
	}
	s.rememberCredential(ctx, key, principal, session.AccessTokenExpires)
	return principal, nil
}

func (s *Service) authenticateWeb(ctx context.Context, token string) (*Principal, error) {
	key := credentialKey("web", token)
	if principal, ok := s.cachedCredential(ctx, key); ok {
		return principal, nil
	}
	session, err := s.store.ActiveWebSession(ctx, HashToken(token))
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrTokenInvalid
		}
		return nil, err
	}
	if time.Since(session.LastUsedAt) > touchInterval {
		ttl := s.cfg.Auth.WebSessionTTL
		if session.RememberMe {
			ttl = s.cfg.Auth.RememberMeTTL
		}
		if err := s.store.TouchWebSession(ctx, session.ID, time.Now().Add(ttl)); err != nil {
			s.logger.Warn("could not refresh session expiry", slog.String("error", err.Error()))
		}
	}
	user, err := s.store.UserByID(ctx, session.UserID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrTokenInvalid
		}
		return nil, err
	}
	principal := &Principal{
		UserID: user.ID, Email: user.Email, Username: user.Username, IsAdmin: user.IsAdmin,
		AccountStatus: user.AccountStatus, Kind: "web", WebSessionRowID: session.ID,
	}
	// The row's own expiry, not the touch interval, is what bounds how long this entry may
	// speak for the session.
	s.rememberCredential(ctx, key, principal, session.ExpiresAt)
	return principal, nil
}

// Logout revokes the calling web session; desktop callers use the revoke endpoint. Eviction is
// account-wide because a revoke keyed by row id says nothing about the token hash cache keys use.
func (s *Service) Logout(ctx context.Context, p *Principal) error {
	if !p.IsWeb() || p.WebSessionRowID == "" {
		return nil
	}
	if err := s.store.RevokeWebSession(ctx, p.UserID, p.WebSessionRowID); err != nil {
		return err
	}
	s.InvalidateUser(ctx, p.UserID)
	return nil
}

// RevokeSession revokes one credential by id, whichever family it belongs to. Both
// repository methods filter by user in SQL, so another account's id revokes nothing.
func (s *Service) RevokeSession(ctx context.Context, userID, id string) (bool, error) {
	desktop, err := s.store.RevokeDesktopSessionByID(ctx, id, userID)
	if err != nil {
		return false, err
	}
	if desktop {
		s.InvalidateUser(ctx, userID)
		return true, nil
	}
	if err := s.store.RevokeWebSession(ctx, userID, id); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	s.InvalidateUser(ctx, userID)
	return true, nil
}

// LogoutEverywhere revokes all other web sessions for the account.
func (s *Service) LogoutEverywhere(ctx context.Context, userID, exceptRowID string) error {
	if err := s.store.RevokeAllWebSessions(ctx, userID, exceptRowID); err != nil {
		return err
	}
	s.InvalidateUser(ctx, userID)
	return nil
}

// ── Desktop sessions ─────────────────────────────────────────────────────────

// DesktopExchange trades a web credential for the desktop pair. It accepts the
// caller's site session token or a bridge JWT minted by BridgeToken.
func (s *Service) DesktopExchange(ctx context.Context, bearer, deviceID, deviceName string) (*DesktopTokens, error) {
	principal, err := s.Authenticate(ctx, bearer)
	if err != nil {
		// Fall back to a bridge JWT, which is what the browser handoff delivers.
		claims, jwtErr := s.signer.VerifyBridgeTokenForIssuer(strings.TrimSpace(bearer), s.cfg.PublicIssuer())
		if jwtErr != nil {
			return nil, ErrNotAuthenticated
		}
		// The signed token alone proves it was minted by this server, not that the
		// browser session behind it is still alive. Re-check the row so logout wins.
		if claims.WebSessionRowID == "" {
			return nil, ErrNotAuthenticated
		}
		if _, rowErr := s.store.ActiveWebSessionByID(ctx, claims.Subject, claims.WebSessionRowID); rowErr != nil {
			return nil, ErrNotAuthenticated
		}
		user, userErr := s.store.UserByID(ctx, claims.Subject)
		if userErr != nil {
			return nil, ErrTokenInvalid
		}
		principal = &Principal{UserID: user.ID, Email: user.Email, Username: user.Username, IsAdmin: user.IsAdmin, Kind: "web"}
	}
	return s.issueDesktopSession(ctx, principal.UserID, deviceID, deviceName)
}

// issueDesktopSession creates the token pair and pins it.
func (s *Service) issueDesktopSession(ctx context.Context, userID, deviceID, deviceName string) (*DesktopTokens, error) {
	sessionID, err := NewOpaqueToken(16)
	if err != nil {
		return nil, err
	}
	refreshToken, err := NewDesktopRefreshToken()
	if err != nil {
		return nil, err
	}
	refreshExpires := time.Now().Add(s.cfg.Auth.RefreshTokenTTL)
	accessExpires := time.Now().Add(s.cfg.Auth.AccessTokenTTL)
	accessToken := s.signer.IssueDesktopAccessToken(userID, sessionID, accessExpires)

	if _, err := s.store.CreateDesktopSession(ctx, userID, sessionID,
		TruncateLabel(deviceID, 128), TruncateLabel(deviceName, 128),
		HashToken(refreshToken), HashToken(accessToken), accessExpires, refreshExpires); err != nil {
		return nil, fmt.Errorf("auth: pin desktop session: %w", err)
	}

	return &DesktopTokens{
		UserID: userID, SessionID: sessionID,
		AccessToken: accessToken, RefreshToken: refreshToken,
		ExpiresIn:             int(s.cfg.Auth.AccessTokenTTL.Seconds()),
		AccessTokenExpiresAt:  accessExpires,
		RefreshTokenExpiresAt: refreshExpires,
	}, nil
}

// DesktopRefresh rotates a session's credentials. The presented refresh token dies in
// the same statement, so a stolen one can only be used once.
func (s *Service) DesktopRefresh(ctx context.Context, refreshToken string) (*DesktopTokens, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if !strings.HasPrefix(refreshToken, DesktopRefreshPrefix) {
		return nil, ErrTokenInvalid
	}
	session, err := s.store.DesktopSessionByRefreshHash(ctx, HashToken(refreshToken))
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			// A token matching a rotated-out hash is a replay of a credential the legitimate
			// client already exchanged. Revoke the whole family: the thief cannot be told apart.
			if revoked, revokeErr := s.store.RevokeDesktopFamilyByReusedHash(ctx, HashToken(refreshToken)); revokeErr == nil && revoked > 0 {
				s.logger.Warn("desktop refresh token reuse detected; family revoked",
					slog.Int64("sessions", revoked))
			}
			return nil, ErrTokenInvalid
		}
		return nil, err
	}

	// Keep the session id stable: clients correlate devices on it.
	newRefresh, err := NewDesktopRefreshToken()
	if err != nil {
		return nil, err
	}
	accessExpires := time.Now().Add(s.cfg.Auth.AccessTokenTTL)
	refreshExpires := time.Now().Add(s.cfg.Auth.RefreshTokenTTL)
	newAccess := s.signer.IssueDesktopAccessToken(session.UserID, session.SessionID, accessExpires)

	if err := s.store.RotateDesktopSession(ctx, session.ID, HashToken(newRefresh), HashToken(newAccess), accessExpires, refreshExpires); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrTokenInvalid
		}
		return nil, fmt.Errorf("auth: rotate desktop session: %w", err)
	}
	// The session's previous access token may still be cached under its own hash; rotation
	// replaces the row, so the cache has to forget the identity it pinned.
	s.InvalidateUser(ctx, session.UserID)

	return &DesktopTokens{
		UserID: session.UserID, SessionID: session.SessionID,
		AccessToken: newAccess, RefreshToken: newRefresh,
		ExpiresIn:             int(s.cfg.Auth.AccessTokenTTL.Seconds()),
		AccessTokenExpiresAt:  accessExpires,
		RefreshTokenExpiresAt: refreshExpires,
	}, nil
}

// DesktopRevoke signs a device out from either half of its credential pair, reporting whether
// a row matched so the handler can answer 404. Each branch learns the owner first, otherwise
// the cached resolution stays usable until its TTL expires.
func (s *Service) DesktopRevoke(ctx context.Context, refreshToken, accessToken string) (bool, error) {
	revoked := false
	if refreshToken = strings.TrimSpace(refreshToken); refreshToken != "" {
		owner := ""
		if session, err := s.store.DesktopSessionByRefreshHash(ctx, HashToken(refreshToken)); err == nil {
			owner = session.UserID
		} else if !errors.Is(err, repository.ErrNotFound) {
			return false, err
		}
		ok, err := s.store.RevokeDesktopSessionByRefreshHash(ctx, HashToken(refreshToken))
		if err != nil {
			return false, err
		}
		revoked = revoked || ok
		if revoked && owner != "" {
			s.InvalidateUser(ctx, owner)
		}
	}
	if accessToken = strings.TrimSpace(accessToken); accessToken != "" && IsDesktopAccessToken(accessToken) {
		owner := ""
		// A token this backend did not sign cannot have a cache entry: authenticateDesktop
		// verifies before it looks anything up.
		if claims, err := s.signer.VerifyDesktopAccessToken(accessToken); err == nil {
			owner = claims.UserID
		}
		ok, err := s.store.RevokeDesktopSessionByAccessToken(ctx, HashToken(accessToken))
		if err != nil {
			return false, err
		}
		revoked = revoked || ok
		if revoked && owner != "" {
			s.InvalidateUser(ctx, owner)
		}
	}
	return revoked, nil
}

// BridgeToken mints the short-lived JWT a browser hands to a desktop player over the
// loopback callback. It is exchanged immediately, so it lives only 60 seconds.
func (s *Service) BridgeToken(ctx context.Context, p *Principal) (string, error) {
	token, err := s.signer.SignBridgeToken(BridgeClaims{
		Issuer:          s.cfg.PublicIssuer(),
		Subject:         p.UserID,
		SessionID:       p.DesktopSessionID,
		WebSessionRowID: p.WebSessionRowID,
		Email:           p.Email,
		Audience:        BridgeAudience,
		ExpiresAt:       time.Now().Add(60 * time.Second).Unix(),
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// ── Profile and password maintenance ─────────────────────────────────────────

// UpdateProfile changes the display name and avatar for the signed-in user.
func (s *Service) UpdateProfile(ctx context.Context, userID string, username *string, avatarURL *string) (*repository.PublicUser, error) {
	if username != nil {
		if err := ValidateUsername(*username); err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(*username)
		username = &trimmed
	}
	if avatarURL != nil {
		trimmed := strings.TrimSpace(*avatarURL)
		if trimmed != "" && !IsSafeImageURL(trimmed) {
			return nil, ErrInvalidAvatarURL
		}
		if trimmed == "" {
			avatarURL = nil
		} else {
			avatarURL = &trimmed
		}
	}
	user, err := s.store.UpdateProfile(ctx, userID, username, avatarURL)
	if err != nil {
		return nil, err
	}
	// The cached principal carries username, so a rename must not be invisible for a minute.
	s.InvalidateUser(ctx, userID)
	return user.Public(), nil
}

// IsSafeImageURL rejects javascript: and other executable schemes in a stored avatar URL.
func IsSafeImageURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

// ChangeEmail moves an account to a new address after re-checking the password, and revokes
// every other web session because the address of record is the first step of a takeover.
func (s *Service) ChangeEmail(ctx context.Context, userID, keepSessionID, newEmail, currentPassword string) (*repository.PublicUser, error) {
	user, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user.PasswordHash == nil {
		return nil, ErrPasswordNotSet
	}
	if _, err := VerifyPasswordAgainstCurrent(currentPassword, *user.PasswordHash, s.argon2Params()); err != nil {
		if errors.Is(err, ErrHashMismatch) {
			return nil, ErrPasswordIncorrect
		}
		return nil, err
	}
	// Signup stores the normalized address in both columns, so display value and lookup key match.
	normalized := NormalizeEmail(newEmail)
	if err := ValidateEmail(normalized); err != nil {
		return nil, err
	}
	taken, err := s.store.EmailTakenExcept(ctx, normalized, userID)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, ErrEmailTaken
	}
	if _, err := s.store.UpdateEmail(ctx, userID, normalized, normalized); err != nil {
		return nil, err
	}
	if err := s.store.RevokeAllWebSessions(ctx, userID, keepSessionID); err != nil {
		return nil, err
	}
	// The address of record is a credential boundary; a paired desktop must not keep
	// speaking for the old identity after it changes.
	if err := s.store.RevokeAllDesktopSessions(ctx, userID); err != nil {
		return nil, err
	}
	s.InvalidateUser(ctx, userID)
	updated, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	return updated.Public(), nil
}

// ChangePassword replaces a password after confirming the current one. Every other web
// session is revoked so a stolen cookie cannot outlive a password change.
func (s *Service) ChangePassword(ctx context.Context, userID, currentPassword, newPassword string) error {
	user, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if user.PasswordHash == nil {
		return ErrPasswordIncorrect
	}
	if _, err := VerifyPasswordAgainstCurrent(currentPassword, *user.PasswordHash, s.argon2Params()); err != nil {
		if errors.Is(err, ErrHashMismatch) {
			return ErrPasswordIncorrect
		}
		return err
	}
	hash, err := HashPassword(newPassword, s.argon2Params())
	if err != nil {
		return err
	}
	if err := s.store.UpdatePassword(ctx, userID, hash); err != nil {
		return err
	}
	if err := s.store.RevokeAllWebSessions(ctx, userID, ""); err != nil {
		return err
	}
	// A password change resets credentials for every session family: desktop refresh tokens
	// otherwise survive the change for up to 30 days.
	if err := s.store.RevokeAllDesktopSessions(ctx, userID); err != nil {
		return err
	}
	s.InvalidateUser(ctx, userID)
	return nil
}

// RequestPasswordReset pins a single-use token for an existing account. found is for logs
// only; the HTTP layer must answer identically either way so it cannot confirm registration.
func (s *Service) RequestPasswordReset(ctx context.Context, rawEmail string) (token string, found bool, err error) {
	email := NormalizeEmail(rawEmail)
	user, lookupErr := s.store.UserByEmailNormalized(ctx, email)
	if errors.Is(lookupErr, repository.ErrNotFound) {
		return "", false, nil
	}
	if lookupErr != nil {
		return "", false, lookupErr
	}
	token, err = NewOpaqueToken(32)
	if err != nil {
		return "", true, err
	}
	err = s.store.CreateAuthToken(ctx, user.ID, "password_reset", HashToken(token), time.Now().Add(time.Hour))
	return token, true, err
}

// ResetPassword consumes a reset token and installs a new password, signing out every
// existing session on success.
func (s *Service) ResetPassword(ctx context.Context, token, newPassword string) error {
	userID, err := s.store.ConsumeAuthToken(ctx, "password_reset", HashToken(strings.TrimSpace(token)))
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return ErrTokenInvalid
		}
		return err
	}
	hash, err := HashPassword(newPassword, s.argon2Params())
	if err != nil {
		return err
	}
	if err := s.store.UpdatePassword(ctx, userID, hash); err != nil {
		return err
	}
	if err := s.store.RevokeAllWebSessions(ctx, userID, ""); err != nil {
		return err
	}
	if err := s.store.RevokeAllDesktopSessions(ctx, userID); err != nil {
		return err
	}
	s.InvalidateUser(ctx, userID)
	return nil
}

// DeleteAccount removes the user and cascades every owned row and session.
func (s *Service) DeleteAccount(ctx context.Context, userID string) error {
	if err := s.store.DeleteUser(ctx, userID); err != nil {
		return err
	}
	// The cascade revokes sessions this process may still be answering for.
	s.InvalidateUser(ctx, userID)
	return nil
}

// ── Provider sign-in ─────────────────────────────────────────────────────────

// GoogleEnabled reports whether the provider is configured, so the HTTP layer can
// answer 501 instead of redirecting to a broken URL.
func (s *Service) GoogleEnabled() bool { return s.google != nil && s.google.Enabled }

// GoogleAuthURL builds the provider redirect.
func (s *Service) GoogleAuthURL(state string) string { return s.google.AuthURL(state) }

// GoogleExchange trades an authorization code for a verified profile.
func (s *Service) GoogleExchange(ctx context.Context, code string) (*GoogleProfile, error) {
	if !s.GoogleEnabled() {
		return nil, errors.New("auth: Google sign-in is not configured")
	}
	return s.google.Exchange(ctx, code)
}

// GoogleRedirectState is the compatibility helper for callers without an HTTP browser cookie.
// The HTTP flow uses GoogleRedirectStateForBrowser, whose callback is also browser-bound.
func (s *Service) GoogleRedirectState(redirectAfter string) (string, error) {
	return s.GoogleRedirectStateForBrowser(redirectAfter, "")
}

// GoogleRedirectStateForBrowser creates a short-lived state tied to the browser nonce set by
// the HTTP start endpoint. The token is registered in shared state so it is consumed only once.
func (s *Service) GoogleRedirectStateForBrowser(redirectAfter, browserNonce string) (string, error) {
	redirectAfter = TruncateLabel(redirectAfter, 512)
	browserNonce = strings.TrimSpace(browserNonce)
	state, err := s.signer.SignBridgeToken(BridgeClaims{
		Issuer:    s.cfg.PublicIssuer(),
		Subject:   "oauth-state",
		SessionID: redirectAfter,
		Nonce:     browserNonce,
		Audience:  OAuthStateAudience,
		ExpiresAt: time.Now().Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	if err := s.registerOAuthState(state, 10*time.Minute); err != nil {
		return "", err
	}
	return state, nil
}

func (s *Service) registerOAuthState(state string, ttl time.Duration) error {
	key := oauthStateCacheKey(state)
	if s.stateCache != nil {
		return s.stateCache.Set(context.Background(), key, []byte{1}, ttl)
	}
	s.stateMu.Lock()
	if s.localState == nil {
		s.localState = make(map[string]time.Time)
	}
	s.localState[key] = time.Now().Add(ttl)
	s.stateMu.Unlock()
	return nil
}

// VerifyGoogleRedirectState validates the state parameter and returns the requested
// post-login redirect target.
func (s *Service) VerifyGoogleRedirectState(state string) (redirectAfter string, err error) {
	return s.verifyGoogleRedirectState(state, "")
}

// VerifyGoogleRedirectStateForBrowser validates and atomically consumes a
// callback state for the browser that initiated it.
func (s *Service) VerifyGoogleRedirectStateForBrowser(state, browserNonce string) (redirectAfter string, err error) {
	return s.verifyGoogleRedirectState(state, strings.TrimSpace(browserNonce))
}

func (s *Service) verifyGoogleRedirectState(state, browserNonce string) (redirectAfter string, err error) {
	state = strings.TrimSpace(state)
	claims, err := s.signer.VerifyOAuthStateToken(state, s.cfg.PublicIssuer())
	if err != nil {
		return "", ErrTokenInvalid
	}
	if claims.Subject != "oauth-state" || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(browserNonce)) != 1 {
		return "", ErrTokenInvalid
	}
	if state == "" || !s.consumeOAuthState(state) {
		return "", ErrTokenInvalid
	}
	return claims.SessionID, nil
}

func oauthStateCacheKey(state string) string {
	return "oauth-state:" + HashToken(state)
}

func (s *Service) consumeOAuthState(state string) bool {
	if s.stateCache != nil {
		_, found, err := cache.Take(context.Background(), s.stateCache, oauthStateCacheKey(state))
		return err == nil && found
	}

	now := time.Now()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.localState == nil {
		return false
	}
	for key, expiresAt := range s.localState {
		if !expiresAt.After(now) {
			delete(s.localState, key)
		}
	}
	key := oauthStateCacheKey(state)
	expiresAt, found := s.localState[key]
	if !found || !expiresAt.After(now) {
		return false
	}
	delete(s.localState, key)
	return true
}

// SignInWithGoogle finds or creates the account behind a verified Google profile and
// starts a web session.
func (s *Service) SignInWithGoogle(ctx context.Context, profile *GoogleProfile) (*LoginResult, error) {
	if err := validateGoogleProfile(profile); err != nil {
		return nil, err
	}
	user, err := s.store.UserByProviderUserID(ctx, "google", profile.Subject)
	if err != nil && !errors.Is(err, repository.ErrNotFound) {
		return nil, err
	}

	if errors.Is(err, repository.ErrNotFound) {
		email := NormalizeEmail(profile.Email)
		if existing, lookupErr := s.store.UserByEmailNormalized(ctx, email); lookupErr == nil {
			// Password account first, Google later: the address alone is not proof of ownership.
			// Refuse the silent link; a stolen signup must not inherit the Google identity.
			if existing.PasswordHash != nil {
				return nil, ErrAccountLinkRequired
			}
			user = existing
		} else if errors.Is(lookupErr, repository.ErrNotFound) {
			// A verified Google identity is not an invitation. When public registration is off,
			// the only supported enrollment path is SignUpWithInvitation.
			if !s.cfg.Auth.AllowSignup {
				return nil, ErrSignupDisabled
			}
			username := strings.TrimSpace(profile.Name)
			if usernameErr := ValidateUsername(username); usernameErr != nil {
				username = UsernameFromEmail(email)
			}
			avatar := profile.Picture
			if avatar == "" {
				avatar = DefaultAvatar(username)
			}
			created, createErr := s.store.CreateUser(ctx, email, email, username, &avatar, nil)
			if createErr != nil {
				if repository.IsUniqueViolation(createErr) {
					// Lost a race with a concurrent signup on the same address.
					existing, retryErr := s.store.UserByEmailNormalized(ctx, email)
					if retryErr != nil {
						return nil, retryErr
					}
					created = existing
				} else {
					return nil, fmt.Errorf("auth: create oauth user: %w", createErr)
				}
			}
			user = created
		} else {
			return nil, lookupErr
		}
		if user.PasswordHash != nil {
			// A concurrent signup won the address between the lookup and the insert.
			return nil, ErrAccountLinkRequired
		}
		if _, linkErr := s.store.LinkIdentity(ctx, user.ID, "google", profile.Subject, NormalizeEmail(profile.Email), profile.Name, profile.Picture); linkErr != nil {
			return nil, fmt.Errorf("auth: link google identity: %w", linkErr)
		}
		s.logger.Info("google identity linked", slog.String("user_id", user.ID))
	}

	return s.SignInUser(ctx, user.ID, "google", false)
}

// ── One-time codes for the browser handoff ───────────────────────────────────

// CreateAuthCode mints a short-lived code the browser trades for a session after an
// OAuth redirect, so a bearer token never appears in browser history or a Referer.
func (s *Service) CreateAuthCode(ctx context.Context, userID string) (string, error) {
	code, err := NewOpaqueToken(32)
	if err != nil {
		return "", err
	}
	if err := s.store.CreateAuthToken(ctx, userID, "auth_code", HashToken(code), time.Now().Add(2*time.Minute)); err != nil {
		return "", err
	}
	return code, nil
}

// ConsumeAuthCode redeems a one-time code for a full web session.
func (s *Service) ConsumeAuthCode(ctx context.Context, code string) (*LoginResult, error) {
	userID, err := s.store.ConsumeAuthToken(ctx, "auth_code", HashToken(strings.TrimSpace(code)))
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, ErrTokenInvalid
		}
		return nil, err
	}
	return s.SignInUser(ctx, userID, "oauth-code", true)
}

// ── Helpers ──────────────────────────────────────────────────────────────────

func (s *Service) argon2Params() Argon2Params {
	a := s.cfg.Auth
	params := Argon2Params{Memory: a.Argon2Memory, Time: a.Argon2Time, Threads: a.Argon2Threads, KeyLen: 32}
	if params.Memory == 0 || params.Time == 0 || params.Threads == 0 {
		return DefaultArgon2Params()
	}
	return params
}

// burnTime performs a throw-away hash so a missing account costs the same as a wrong password.
func (s *Service) burnTime(ctx context.Context) {
	placeholder := "$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHRzb21lc2FsdA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	_, _ = VerifyPasswordAgainstCurrent("not-a-real-password", placeholder, s.argon2Params())
}
