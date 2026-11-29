package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"

	"animind-backend-go/internal/auth"
	"animind-backend-go/internal/cache"
	"animind-backend-go/internal/config"
	"animind-backend-go/internal/downloads"
	"animind-backend-go/internal/media"
	"animind-backend-go/internal/repository"
	"animind-backend-go/internal/scanner"
	"animind-backend-go/internal/storage"
	"animind-backend-go/internal/syncplay"
	"animind-backend-go/internal/torrent"
)

// Server is the assembled HTTP API: routes, middleware and every dependency a handler needs.
// Handlers are methods on it, so a route table reads as a list of endpoints.

// SessionCookieName is the cookie a browser session is stored in. With secure cookies the
// prefixed form is used: __Host- forces Secure, Path=/ and no Domain, so no sibling subdomain
// can overwrite the session.
const (
	SessionCookieName       = "animind_session"
	SecureSessionCookieName = "__Host-" + SessionCookieName
)

// maxJSONBody bounds one request body.
const maxJSONBody = int64(1 << 20)

// Deps are the collaborators the API needs; each field's own comment carries what happens when
// it is nil. A nil Cache keeps rate-limit windows inside this process.
type Deps struct {
	Config  *config.Config
	Store   *repository.Store
	Auth    *auth.Service
	Signer  *auth.Signer
	Cache   cache.Store
	Storage *storage.Service
	Media   *media.FFmpeg
	Audio   *media.AudioCache
	HLS     *media.HLSManager
	Scanner *scanner.Service
	Hub     *syncplay.Hub
	Logger  *slog.Logger

	// Torrent serves /api/torrents/search; nil (or an empty TORZNAB_URL) answers 501. The
	// narrow interface is what the handlers consume.
	Torrent torrentServiceAPI
	// Downloads drives the torrent job state machine; the handlers answer 501 when disabled.
	Downloads *downloads.Manager
	// Trending is the same instance the Torrent service records into; a second would fork the counts.
	Trending *torrent.Trending
	// EventHub is the same SSE hub the Downloads manager publishes into.
	EventHub *downloads.Hub
}

// Server hosts the API.
type Server struct {
	cfg       *config.Config
	store     *repository.Store
	auth      *auth.Service
	signer    *auth.Signer
	cache     cache.Store
	storage   *storage.Service
	media     *media.FFmpeg
	audio     *media.AudioCache
	hls       *media.HLSManager
	scanner   *scanner.Service
	hub       *syncplay.Hub
	limiter   *RateLimitPresets
	logger    *slog.Logger
	startedAt time.Time

	// The download surface sits behind narrow interfaces so handler tests can fake the
	// collaborators without a database.
	torrent      torrentServiceAPI
	downloads    downloadsManagerAPI
	eventsHub    *downloads.Hub
	trending     *torrent.Trending
	jobStore     downloadsJobStore
	entitlements downloadEntitlement

	// aniListHTTP is the client used by the GraphQL proxy, with a timeout long enough for a
	// complex search but short enough to release a worker.
	aniListHTTP *http.Client

	// metrics collects what the Prometheus listener exports. Nil when metrics are disabled,
	// and every record call is then a no-op.
	metrics *metrics

	httpServer *http.Server

	// metricsServer is the scrape listener. It is separate because it is unauthenticated:
	// nothing may reach it from a public interface.
	metricsServer *http.Server
}

// New builds the server and its per-route rate limiters.
func New(deps Deps) *Server {
	s := &Server{
		cfg:         deps.Config,
		store:       deps.Store,
		auth:        deps.Auth,
		signer:      deps.Signer,
		cache:       deps.Cache,
		storage:     deps.Storage,
		media:       deps.Media,
		audio:       deps.Audio,
		hls:         deps.HLS,
		scanner:     deps.Scanner,
		hub:         deps.Hub,
		limiter:     NewRateLimitPresets(deps.Cache, deps.Logger),
		logger:      deps.Logger,
		startedAt:   time.Now(),
		aniListHTTP: &http.Client{Timeout: 15 * time.Second},
		torrent:     deps.Torrent,
		downloads:   deps.Downloads,
		eventsHub:   deps.EventHub,
		trending:    deps.Trending,
	}
	if deps.Store != nil {
		s.jobStore = deps.Store
		s.entitlements = storeEntitlements{store: deps.Store}
	}
	if deps.Config.Metrics.Enabled {
		// The download manager joins the same registry: newMetrics registers its collectors
		// and hands itself over as the manager's observer.
		s.metrics = newMetrics(deps.Cache, deps.Hub, deps.Store, s.limiter.fallback, deps.Downloads)
	}
	return s
}

// credential extracts the bearer token, falling back to the session cookie. The cookie exists
// because an SPA must sometimes not hold the token at all. In a Secure deployment only the
// __Host- cookie is read: accepting the legacy name would let a sibling subdomain set a fixed
// session cookie.
func (s *Server) credential(r *http.Request) string {
	if token := BearerToken(r); token != "" {
		return token
	}
	name := SessionCookieName
	if s.cfg.Auth.SecureCookies {
		name = SecureSessionCookieName
	}
	if cookie, err := r.Cookie(name); err == nil {
		return strings.TrimSpace(cookie.Value)
	}
	return ""
}

// rate returns a per-route limiter middleware keyed by client address.
func (s *Server) rate(limiter *RateLimiter) func(http.Handler) http.Handler {
	return limiter.MiddlewareByIP(s.cfg.TrustProxy)
}

// Router builds the chi route table.
//
// Per-route limiters are applied ahead of the auth handlers they protect. Paths and JSON
// shapes are unchanged from the Node backend wherever a shipped client parses them.
func (s *Server) Router() chi.Router {
	r := chi.NewRouter()

	r.Use(Recover)
	r.Use(RequestLogger)
	r.Use(s.observeRequests)
	r.Use(SecureHeaders)
	r.Use(s.CORS)
	r.Use(chimiddleware.StripSlashes)

	// Health and diagnostics.
	r.Get("/health", s.handleHealth)
	r.Get("/api/health", s.handleHealth)

	// Catalog, public by design: both clients browse the library before signing in.
	r.Route("/api", func(api chi.Router) {
		api.With(s.rate(s.limiter.PublicRead)).Get("/shows", s.handleListShows)
		api.With(s.rate(s.limiter.PublicRead)).Get("/shows/{id}", s.handleShowByID)
		api.With(s.rate(s.limiter.PublicRead)).Post("/anilist", s.handleAniListProxy)

		// Storage webhook: guarded by a shared secret header, not by a user session.
		api.With(s.rate(s.limiter.Webhook)).Post("/webhooks/storage", s.handleStorageWebhook)

		// Authentication.
		api.Route("/auth", func(authz chi.Router) {
			authz.With(s.rate(s.limiter.Signup)).Post("/signup", s.handleSignup)
			authz.With(s.rate(s.limiter.Login)).Post("/login", s.handleLogin)
			authz.With(s.rate(s.limiter.Login)).Post("/logout", s.handleLogout)
			authz.With(s.rate(s.limiter.Login)).Get("/google/url", s.handleGoogleURL)
			authz.With(s.rate(s.limiter.Login)).Get("/google/start", s.handleGoogleStart)
			authz.With(s.rate(s.limiter.Login)).Get("/google/callback", s.handleGoogleCallback)
			authz.With(s.rate(s.limiter.Login)).Post("/consume-code", s.handleConsumeCode)
			authz.With(s.rate(s.limiter.Login)).Post("/password/forgot", s.handleForgotPassword)
			authz.With(s.rate(s.limiter.Login)).Post("/password/reset", s.handleResetPassword)

			// Desktop device pairing and renewal. exchange needs a signed-in web credential;
			// refresh and revoke are keyed by their own tokens.
			authz.With(s.rate(s.limiter.Login)).Post("/desktop/exchange", s.handleDesktopExchange)
			authz.With(s.rate(s.limiter.Login)).Post("/desktop/refresh", s.handleDesktopRefresh)
			authz.With(s.rate(s.limiter.Login)).Post("/desktop/revoke", s.handleDesktopRevoke)

			// Everything below needs a session. Group keeps the middleware scoped, since chi
			// forbids Use() after routes are registered on a mux.
			authz.Group(func(privileged chi.Router) {
				privileged.Use(s.RequireAuth)
				privileged.With(s.rate(s.limiter.UserData)).Get("/me", s.handleCurrentUser)
				privileged.With(s.rate(s.limiter.Login)).Post("/desktop/bridge-token", s.handleBridgeToken)
				privileged.With(s.rate(s.limiter.Login)).Post("/password/change", s.handleChangePassword)
				privileged.With(s.rate(s.limiter.Account)).Get("/sessions", s.handleListSessions)
				privileged.With(s.rate(s.limiter.Account)).Delete("/sessions/{id}", s.handleRevokeSession)
			})
		})

		// Playback. The stream route authenticates with a bearer token or a signed ticket,
		// because a media element cannot set a header.
		api.With(s.rate(s.limiter.StreamTicket), s.RequireAuth).Get("/episodes/{id}/stream-ticket", s.handleStreamTicket)
		api.With(s.rate(s.limiter.MediaStream)).Get("/episodes/{id}/stream", s.handleStream)
		api.With(s.rate(s.limiter.HLSSession), s.RequireAuth).Post("/episodes/{id}/hls-session", s.handleCreateHLSSession)
		api.With(s.rate(s.limiter.PublicRead), s.RequireAuth).Get("/episodes/{id}/subtitles", s.handleEpisodeSubtitles)
		api.With(s.rate(s.limiter.PublicRead), s.RequireAuth).Get("/episodes/{id}/audio-tracks", s.handleEpisodeAudioTracks)

		// HLS playlist and segments are addressed by an opaque session id only the create
		// call can mint, so they stay unauthenticated but unguessable.
		api.With(s.rate(s.limiter.HLSSegment)).Get("/hls/{sessionId}/playlist.m3u8", s.handleHLSPlaylist)
		api.With(s.rate(s.limiter.HLSSegment)).Get("/hls/{sessionId}/{segment}", s.handleHLSSegment)
		api.With(s.rate(s.limiter.HLSSession), s.RequireAuth).Post("/hls/{sessionId}/seek", s.handleHLSSeek)
		api.With(s.rate(s.limiter.HLSSession), s.RequireAuth).Post("/hls/{sessionId}/heartbeat", s.handleHLSHeartbeat)
		api.With(s.rate(s.limiter.HLSSession), s.RequireAuth).Delete("/hls/{sessionId}", s.handleDestroyHLSSession)

		// User-owned data. These replace the browser's direct database access.
		api.Route("/me", func(me chi.Router) {
			me.Use(s.RequireAuth, MaxBody(maxJSONBody))
			// "/" is the mount point itself, so these answer on /api/me exactly.
			me.With(s.rate(s.limiter.Account)).Delete("/", s.handleDeleteAccount)
			me.With(s.rate(s.limiter.UserData)).Patch("/", s.handleUpdateProfile)
			me.With(s.rate(s.limiter.UserData)).Get("/watchlist", s.handleListWatchlist)
			me.With(s.rate(s.limiter.UserData)).Put("/watchlist/{animeId}", s.handlePutWatchlist)
			me.With(s.rate(s.limiter.UserData)).Patch("/watchlist/{animeId}", s.handlePatchWatchlist)
			me.With(s.rate(s.limiter.UserData)).Delete("/watchlist/{animeId}", s.handleDeleteWatchlist)
			me.With(s.rate(s.limiter.UserData)).Get("/progress", s.handleGetProgress)
			me.With(s.rate(s.limiter.UserData)).Put("/progress", s.handlePutProgress)
			me.With(s.rate(s.limiter.UserData)).Get("/progress/recent", s.handleRecentProgress)
			me.With(s.rate(s.limiter.UserData)).Get("/history", s.handleListHistory)
			me.With(s.rate(s.limiter.UserData)).Put("/history", s.handlePutHistory)
			me.With(s.rate(s.limiter.UserData)).Get("/preferences", s.handleGetPreferences)
			me.With(s.rate(s.limiter.UserData)).Put("/preferences", s.handlePutPreferences)

			// Friendship and notifications. All relationships are keyed by the caller's session.
			me.With(s.rate(s.limiter.UserData)).Get("/friends/code", s.handleFriendCode)
			me.With(s.rate(s.limiter.UserData)).Get("/friends/search", s.handleSearchUsers)
			me.With(s.rate(s.limiter.Account)).Post("/friends/requests", s.handleSendFriendRequest)
			me.With(s.rate(s.limiter.UserData)).Get("/friends/requests", s.handleListFriendRequests)
			me.With(s.rate(s.limiter.Account)).Post("/friends/requests/{id}/{action}", s.handleRespondFriendRequest)
			me.With(s.rate(s.limiter.UserData)).Get("/friends", s.handleListFriends)
			me.With(s.rate(s.limiter.Account)).Delete("/friends/{id}", s.handleRemoveFriend)
			me.With(s.rate(s.limiter.Account)).Post("/blocks/{id}", s.handleBlockUser)
			me.With(s.rate(s.limiter.Account)).Delete("/blocks/{id}", s.handleUnblockUser)
			me.With(s.rate(s.limiter.UserData)).Get("/notifications", s.handleListNotifications)
			me.With(s.rate(s.limiter.Account)).Post("/notifications/{id}/read", s.handleReadNotification)

			// Library ownership and selected-friend grants. The owner's collections are private
			// until a visibility is explicitly changed.
			me.With(s.rate(s.limiter.UserData)).Get("/collections", s.handleListOwnCollections)
			me.With(s.rate(s.limiter.Account)).Post("/collections", s.handleCreateCollection)
			me.With(s.rate(s.limiter.Account)).Patch("/collections/{id}", s.handleUpdateCollection)
			me.With(s.rate(s.limiter.Account)).Delete("/collections/{id}", s.handleDeleteCollection)
			me.With(s.rate(s.limiter.Account)).Post("/collections/{id}/shows", s.handleAddCollectionShow)
			me.With(s.rate(s.limiter.Account)).Delete("/collections/{id}/shows/{showID}", s.handleRemoveCollectionShow)
			me.With(s.rate(s.limiter.UserData)).Get("/collections/{id}/grants", s.handleListCollectionGrants)
			me.With(s.rate(s.limiter.Account)).Put("/collections/{id}/grants/{userID}", s.handleSetCollectionGrant)
			me.With(s.rate(s.limiter.UserData)).Get("/profile-shares", s.handleListProfileShares)
			me.With(s.rate(s.limiter.Account)).Put("/profile-shares/{userID}", s.handleSetProfileShare)
			me.With(s.rate(s.limiter.Account)).Delete("/profile-shares/{userID}", s.handleDeleteProfileShare)
		})

		// Libraries shared with the signed-in viewer. These are separate from /api/shows so a
		// client cannot fall back to the legacy catalog when access is revoked.
		api.Route("/shared", func(shared chi.Router) {
			shared.Use(s.RequireAuth)
			shared.With(s.rate(s.limiter.UserData)).Get("/collections", s.handleListSharedCollections)
			shared.With(s.rate(s.limiter.UserData)).Get("/collections/{id}/shows", s.handleSharedCollectionShows)
			shared.With(s.rate(s.limiter.UserData)).Get("/shows/{id}", s.handleSharedShowDetail)
		})

		// Watch party lookup over HTTP, so a client can validate a code before asking the
		// user to open the matching episode.
		api.With(s.rate(s.limiter.PublicRead), s.RequireAuth).Get("/syncplay/rooms/{code}", s.handleRoomLookup)

		// Torrent search and downloads. Both are local-storage features: in s3 mode the
		// handlers answer 501. "events" must precede "{id}" or chi captures it as a job id.
		api.With(s.rate(s.limiter.TorrentSearch), s.RequireAuth).Get("/torrents/search", s.handleTorrentSearch)
		api.With(s.rate(s.limiter.DownloadCreate), s.RequireAuth, MaxBody(maxJSONBody)).Post("/downloads", s.handleDownloadCreate)
		api.With(s.rate(s.limiter.DownloadRead), s.RequireAuth).Get("/downloads", s.handleDownloadList)
		api.With(s.rate(s.limiter.DownloadEvents), s.RequireAuth).Get("/downloads/events", s.handleDownloadEvents)
		api.With(s.rate(s.limiter.DownloadRead), s.RequireAuth).Get("/downloads/{id}", s.handleDownloadGet)
		api.With(s.rate(s.limiter.DownloadWrite), s.RequireAuth, MaxBody(maxJSONBody)).Patch("/downloads/{id}", s.handleDownloadPatch)
		api.With(s.rate(s.limiter.DownloadWrite), s.RequireAuth).Delete("/downloads/{id}", s.handleDownloadDelete)
		api.With(s.rate(s.limiter.Trending), s.RequireAuth).Get("/search/trending", s.handleSearchTrending)

		// Administration.
		api.Route("/admin", func(admin chi.Router) {
			admin.Use(s.RequireAuth, s.RequireAdmin, MaxBody(maxJSONBody))
			admin.With(s.rate(s.limiter.Admin)).Get("/users", s.handleAdminUsers)
			admin.With(s.rate(s.limiter.Admin)).Patch("/users/{id}", s.handleAdminSetUserAdmin)
			admin.With(s.rate(s.limiter.Admin)).Post("/users/{id}/approve", s.handleAdminApproveUser)
			admin.With(s.rate(s.limiter.Admin)).Post("/users/{id}/status/{status}", s.handleAdminSetUserStatus)
			admin.With(s.rate(s.limiter.Admin)).Post("/owner", s.handleAdminClaimOwner)
			admin.With(s.rate(s.limiter.Admin)).Get("/invitations", s.handleAdminListInvitations)
			admin.With(s.rate(s.limiter.Admin)).Post("/invitations", s.handleAdminCreateInvitation)
			admin.With(s.rate(s.limiter.Admin)).Post("/invitations/{id}/revoke", s.handleAdminRevokeInvitation)
			admin.With(s.rate(s.limiter.Admin)).Delete("/shows/{id}", s.handleAdminDeleteShow)
			admin.With(s.rate(s.limiter.Admin)).Post("/scan", s.handleAdminScan)
			admin.With(s.rate(s.limiter.Admin)).Get("/metrics", s.handleAdminMetrics)
			admin.With(s.rate(s.limiter.Admin)).Post("/library/cleanup", s.handleAdminCleanupCaches)
		})
	})

	// The old website's desktop handoff page is served here, so a stock Qt player
	// pointed at this origin can still pair a device.
	r.With(adminSecurityHeaders, s.rate(s.limiter.Login)).Get("/desktop-auth", s.handleDesktopAuthPage)
	r.With(adminSecurityHeaders, s.rate(s.limiter.Login), MaxBody(maxJSONBody), s.adminCSRF).
		Post("/desktop-auth/login", s.handleDesktopAuthLogin)
	r.With(adminSecurityHeaders, s.rate(s.limiter.Login), MaxBody(maxJSONBody), s.adminCSRF).
		Post("/desktop-auth/confirm", s.handleDesktopAuthConfirm)

	// The website is the admin console, server-rendered from embedded templates, so there is
	// no separate frontend build or static asset deployment.
	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "/admin", http.StatusSeeOther)
	})
	r.Route("/admin", func(admin chi.Router) {
		admin.Use(adminSecurityHeaders)
		admin.Get("/static/admin.css", s.handleAdminCSS)
		admin.With(s.rate(s.limiter.Login), MaxBody(maxJSONBody)).Get("/login", s.handleAdminLoginPage)
		admin.With(s.rate(s.limiter.Login), MaxBody(maxJSONBody), s.adminCSRF).Post("/login", s.handleAdminLoginSubmit)

		admin.Group(func(page chi.Router) {
			// The limiter runs before authentication so an unauthenticated flood cannot reach
			// the session store. A 429 is JSON; that is acceptable for an operator surface.
			page.Use(s.rate(s.limiter.Admin), MaxBody(maxJSONBody), s.requireAdminPage, s.adminCSRF)
			page.Get("/", s.handleAdminUIDashboard)
			page.Get("/users", s.handleAdminUIUsers)
			page.Get("/users/{id}", s.handleAdminUIUser)
			page.Post("/logout", s.handleAdminLogout)
			page.Post("/users/{id}/flags", s.handleAdminUIUserFlags)
			page.Post("/users/{id}/sessions/{sessionId}/revoke", s.handleAdminRevokeWebSession)
			page.Post("/users/{id}/devices/{sessionId}/revoke", s.handleAdminRevokeDesktop)
			page.Get("/users/{id}/sessions/revoke-all", s.handleAdminConfirmRevokeAll)
			page.Post("/users/{id}/sessions/revoke-all", s.handleAdminRevokeAllSessions)
			page.Get("/users/{id}/delete", s.handleAdminConfirmDeleteUser)
			page.Post("/users/{id}/delete", s.handleAdminDeleteUser)
			page.Get("/invitations", s.handleAdminUIInvitations)
			page.Post("/invitations", s.handleAdminUICreateInvitation)
			page.Post("/invitations/{id}/revoke", s.handleAdminUIRevokeInvitation)
			page.Post("/users/{id}/approve", s.handleAdminUIApproveUser)
			page.Post("/owner", s.handleAdminUIClaimOwner)
			page.Get("/library", s.handleAdminUILibrary)
			page.Post("/library/scan", s.handleAdminUIScan)
			page.Post("/library/cleanup", s.handleAdminUICleanup)
			page.Get("/shows/{id}/delete", s.handleAdminConfirmDeleteShow)
			page.Post("/shows/{id}/delete", s.handleAdminUIDeleteShow)
		})
	})

	// Watch party sockets live under the same /api prefix as the REST routes.
	if s.hub != nil {
		s.hub.Register(r, s.rate(s.limiter.SocketHandshake))
	}

	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		WriteError(w, http.StatusNotFound, "Not found.")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, req *http.Request) {
		WriteError(w, http.StatusMethodNotAllowed, "Method not allowed.")
	})
	return r
}

// ListenAndServe starts the HTTP server and blocks until Shutdown or a fatal error.
func (s *Server) ListenAndServe() error {
	s.httpServer = &http.Server{
		Addr:         s.cfg.Addr(),
		Handler:      s.Router(),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0, // Media responses stream for as long as the client watches.
		IdleTimeout:  120 * time.Second,
		// 1 MiB header budget keeps a request line attack bounded.
		MaxHeaderBytes: 1 << 20,
	}
	s.logger.Info("server listening",
		slog.String("addr", s.cfg.Addr()),
		slog.String("env", s.cfg.Env),
		slog.String("storage_mode", string(s.cfg.Storage.Mode)))

	if err := s.startMetricsListener(); err != nil {
		return err
	}

	err := s.httpServer.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// startMetricsListener opens the scrape port. A failure here is fatal: a server that cannot
// be observed will be debugged by guessing.
func (s *Server) startMetricsListener() error {
	if s.metrics == nil {
		return nil
	}
	// Bound synchronously so a port conflict is a startup failure, not a dashboard with no
	// target three minutes later.
	listener, err := net.Listen("tcp", s.cfg.Metrics.Addr)
	if err != nil {
		return fmt.Errorf("httpx: metrics listener on %s: %w", s.cfg.Metrics.Addr, err)
	}
	s.metricsServer = &http.Server{
		Handler:      s.metricsHandler(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	s.logger.Info("metrics listening", slog.String("addr", s.cfg.Metrics.Addr),
		slog.String("path", s.cfg.Metrics.Path))

	go func() {
		if err := s.metricsServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("metrics listener stopped", slog.String("error", err.Error()))
		}
	}()
	return nil
}

// Shutdown stops accepting connections and lets in-flight media streams finish.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.metricsServer != nil {
		_ = s.metricsServer.Shutdown(ctx)
	}
	if s.httpServer == nil {
		return nil
	}
	err := s.httpServer.Shutdown(ctx)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// ── Shared handler helpers ───────────────────────────────────────────────────

// requirePrincipal resolves the authenticated caller or writes the failure response.
func (s *Server) requirePrincipal(w http.ResponseWriter, r *http.Request) (*auth.Principal, bool) {
	principal := PrincipalFromContext(r.Context())
	if principal == nil {
		WriteError(w, http.StatusUnauthorized, "Missing or invalid authorization token.")
		return nil, false
	}
	return principal, true
}

// setSessionCookie installs the browser session cookie. HttpOnly keeps the token out of page
// scripts, so an XSS in a web client cannot read it; bearer clients get it in the body instead.
func (s *Server) setSessionCookie(w http.ResponseWriter, token string, expiresAt time.Time, remember bool) {
	name := SessionCookieName
	if s.cfg.Auth.SecureCookies {
		name = SecureSessionCookieName
	}
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.Auth.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		Expires:  expiresAt,
		MaxAge:   int(time.Until(expiresAt).Seconds()),
	})
	_ = remember
}

// clearSessionCookie expires both the hardened and legacy names immediately.
func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	for _, name := range []string{SecureSessionCookieName, SessionCookieName} {
		http.SetCookie(w, &http.Cookie{
			Name: name, Value: "", Path: "/", HttpOnly: true,
			Secure: s.cfg.Auth.SecureCookies, SameSite: http.SameSiteLaxMode,
			Expires: time.Unix(0, 0), MaxAge: -1,
		})
	}
}

// serveLocalFile writes a local media file honouring a single HTTP range request.
//
// Range support makes seeking work in both players, and the chunk cap keeps one connection from
// holding a worker for the whole file. A request past the end gets 416 with the total size.
func serveLocalFile(w http.ResponseWriter, r *http.Request, file io.ReadSeeker, size int64, mimeType string, chunkSize int64, cacheable bool) {
	header := w.Header()
	header.Set("Content-Type", mimeType)
	header.Set("Accept-Ranges", "bytes")
	if cacheable {
		header.Set("Cache-Control", "private, max-age=120")
	} else {
		header.Set("Cache-Control", "no-store")
	}
	header.Set("X-Content-Type-Options", "nosniff")

	rangeHeader := r.Header.Get("Range")
	if rangeHeader == "" {
		header.Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, file)
		return
	}

	start, end, err := parseRange(rangeHeader, size, chunkSize)
	if err != nil {
		header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		WriteError(w, http.StatusRequestedRangeNotSatisfiable, "Range is not satisfiable.")
		return
	}

	if _, err := file.Seek(start, io.SeekStart); err != nil {
		WriteError(w, http.StatusInternalServerError, "Could not seek in the media file.")
		return
	}
	length := end - start + 1
	header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	header.Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(http.StatusPartialContent)

	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	_, _ = io.CopyN(w, file, length)
}

// parseRange resolves a single-range header to a concrete byte span.
func parseRange(header string, size, chunkSize int64) (start, end int64, err error) {
	const prefix = "bytes="
	if !strings.HasPrefix(header, prefix) {
		return 0, 0, errors.New("unsupported range unit")
	}
	spec := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	if strings.Contains(spec, ",") {
		// Multi-range requests are not needed by either player, and answering with the first
		// span would be wrong, so they are refused.
		return 0, 0, errors.New("only a single range is supported")
	}
	rawStart, rawEnd, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, errors.New("malformed range")
	}

	switch {
	case rawStart == "" && rawEnd == "":
		return 0, 0, errors.New("malformed range")
	case rawStart == "":
		// A suffix range ("bytes=-500") means the last 500 bytes.
		suffix, err := strconv.ParseInt(rawEnd, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, errors.New("malformed suffix range")
		}
		if suffix > size {
			suffix = size
		}
		startOffset := size - suffix
		endOffset := size - 1
		if chunkSize > 0 && endOffset-startOffset+1 > chunkSize {
			endOffset = startOffset + chunkSize - 1
		}
		return startOffset, endOffset, nil
	default:
		startOffset, err := strconv.ParseInt(rawStart, 10, 64)
		if err != nil || startOffset < 0 || startOffset >= size {
			return 0, 0, errors.New("range start is outside the file")
		}
		endOffset := size - 1
		if rawEnd != "" {
			requested, err := strconv.ParseInt(rawEnd, 10, 64)
			if err != nil || requested < startOffset {
				return 0, 0, errors.New("range end is invalid")
			}
			if requested < endOffset {
				endOffset = requested
			}
		}
		if chunkSize > 0 && endOffset-startOffset+1 > chunkSize {
			endOffset = startOffset + chunkSize - 1
		}
		return startOffset, endOffset, nil
	}
}
