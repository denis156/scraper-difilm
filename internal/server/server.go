// Package server wires the HTTP routes, authentication, CORS, caching, logging,
// and signed stream proxy together.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/denis156/scraper-difilm/internal/cache"
	"github.com/denis156/scraper-difilm/internal/config"
	"github.com/denis156/scraper-difilm/internal/httpx"
	"github.com/denis156/scraper-difilm/internal/provider"
	"github.com/denis156/scraper-difilm/internal/stream"
)

const (
	maxCacheEntries = 512
	maxTMDBID       = 1_000_000_000
	maxSeason       = 10_000
	maxEpisode      = 100_000
)

// Server holds the HTTP dependencies for the scraper service.
type Server struct {
	cfg             config.Config
	providers       map[string]provider.Provider
	defaultProvider string
	logger          *slog.Logger
	proxy           *stream.Proxy
	cache           *cache.Cache[*provider.Result]
	mux             *http.ServeMux
	allowedOrigins  map[string]struct{}
}

// New constructs a Server with a registry of providers. Requests select a
// provider with the "provider" query parameter; when absent defaultProvider is
// used. client is used by the stream/subtitle proxy; pass httpx.NewClient() in
// production and an httptest-compatible client in tests.
func New(cfg config.Config, providers []provider.Provider, defaultProvider string, signer *stream.Signer, linker *stream.Linker, client *http.Client, logger *slog.Logger) (*Server, error) {
	if len(providers) == 0 {
		return nil, errors.New("server: at least one provider is required")
	}
	registry := make(map[string]provider.Provider, len(providers))
	for _, p := range providers {
		if p == nil {
			return nil, errors.New("server: provider is required")
		}
		name := strings.ToLower(strings.TrimSpace(p.Name()))
		if name == "" {
			return nil, errors.New("server: provider name is required")
		}
		if _, exists := registry[name]; exists {
			return nil, fmt.Errorf("server: duplicate provider %q", name)
		}
		registry[name] = p
	}
	defaultProvider = strings.ToLower(strings.TrimSpace(defaultProvider))
	if defaultProvider == "" {
		defaultProvider = strings.ToLower(strings.TrimSpace(providers[0].Name()))
	}
	if _, ok := registry[defaultProvider]; !ok {
		return nil, fmt.Errorf("server: default provider %q is not registered", defaultProvider)
	}
	if signer == nil || linker == nil {
		return nil, errors.New("server: signer and linker are required")
	}
	if cfg.APIKey == "" {
		return nil, errors.New("server: API key is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	if client == nil {
		client = httpx.NewClient()
	}

	origins := make(map[string]struct{}, len(cfg.AllowedOrigins))
	for _, origin := range cfg.AllowedOrigins {
		origins[strings.ToLower(origin)] = struct{}{}
	}

	s := &Server{
		cfg:             cfg,
		providers:       registry,
		defaultProvider: defaultProvider,
		logger:          logger,
		proxy:           stream.NewProxy(client, signer, cfg.StreamURLTTL, logger),
		cache:           cache.New[*provider.Result](cfg.CacheTTL, maxCacheEntries),
		allowedOrigins:  origins,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("/healthz", s.handleMethodNotAllowed)
	mux.Handle("GET /api/v1/movie/{id}", s.requireAPIKey(http.HandlerFunc(s.handleMovie)))
	mux.HandleFunc("/api/v1/movie/{id}", s.handleMethodNotAllowed)
	mux.Handle("GET /api/v1/tv/{id}/seasons/{season}/episodes/{episode}", s.requireAPIKey(http.HandlerFunc(s.handleTV)))
	mux.HandleFunc("/api/v1/tv/{id}/seasons/{season}/episodes/{episode}", s.handleMethodNotAllowed)
	mux.HandleFunc("GET /stream/{token}/{path...}", s.handleStream)
	mux.HandleFunc("/stream/{token}/{path...}", s.handleMethodNotAllowed)
	mux.HandleFunc("GET /stream/{token}", s.handleStream)
	mux.HandleFunc("/stream/{token}", s.handleMethodNotAllowed)
	mux.HandleFunc("GET /subtitle/{token}", s.handleSubtitle)
	mux.HandleFunc("/subtitle/{token}", s.handleMethodNotAllowed)
	mux.HandleFunc("/", s.handleNotFound)
	s.mux = mux
	return s, nil
}

// Handler returns the full middleware-wrapped HTTP handler.
func (s *Server) Handler() http.Handler {
	var h http.Handler = s.mux
	h = s.corsMiddleware(h)
	h = s.recoverMiddleware(h)
	h = s.logMiddleware(h)
	return h
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "scraper-difilm"})
}

var languageRE = regexp.MustCompile(`^[a-z]{2,3}$`)

// languageParam reads the optional TMDB original_language code (e.g. "ja").
// Invalid values are ignored so older clients keep working.
func languageParam(r *http.Request) string {
	lang := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("lang")))
	if !languageRE.MatchString(lang) {
		return ""
	}
	return lang
}

func (s *Server) handleMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIntParam(r.PathValue("id"), 1, maxTMDBID)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_id", "movie id must be a positive integer")
		return
	}
	s.serveMedia(w, r, provider.Media{Type: "movie", TMDBID: id, Language: languageParam(r)})
}

func (s *Server) handleTV(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIntParam(r.PathValue("id"), 1, maxTMDBID)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_id", "show id must be a positive integer")
		return
	}
	// Season 0 dipakai TMDB untuk episode Specials.
	season, ok := parseIntParam(r.PathValue("season"), 0, maxSeason)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_season", "season must be a non-negative integer")
		return
	}
	episode, ok := parseIntParam(r.PathValue("episode"), 1, maxEpisode)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_episode", "episode must be a positive integer")
		return
	}
	s.serveMedia(w, r, provider.Media{Type: "tv", TMDBID: id, Season: season, Episode: episode, Language: languageParam(r)})
}

func (s *Server) selectProvider(r *http.Request) (provider.Provider, error) {
	name := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("provider")))
	if name == "" {
		name = s.defaultProvider
	}
	p, ok := s.providers[name]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", name)
	}
	return p, nil
}

func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request, media provider.Media) {
	selected, err := s.selectProvider(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_provider", "unknown provider")
		return
	}
	key := selected.Name() + ":" + media.Key()
	result, hit, err := s.cache.GetOrLoad(r.Context(), key, func(ctx context.Context) (*provider.Result, error) {
		// Detach from the first caller's cancellation so one aborted client does
		// not fail other requests sharing this in-flight scrape. The provider
		// timeout still bounds the work.
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ProviderTimeout)
		defer cancel()
		res, err := selected.Fetch(loadCtx, media)
		if err == nil && res == nil {
			return nil, errors.New("provider returned an empty result")
		}
		return res, err
	})
	if err != nil {
		s.writeProviderError(w, media, selected.Name(), err)
		return
	}

	if hit {
		w.Header().Set("X-Cache", "HIT")
	} else {
		w.Header().Set("X-Cache", "MISS")
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) writeProviderError(w http.ResponseWriter, media provider.Media, providerName string, err error) {
	switch {
	case errors.Is(err, provider.ErrNoSources):
		writeError(w, http.StatusNotFound, "no_sources", "no playable sources were found for this media")
	case errors.Is(err, context.DeadlineExceeded):
		s.logger.Warn("provider timeout", "provider", providerName, "media", media.Key())
		writeError(w, http.StatusGatewayTimeout, "provider_timeout", "provider request timed out")
	case errors.Is(err, context.Canceled):
		writeError(w, http.StatusServiceUnavailable, "request_canceled", "request was canceled")
	default:
		s.logger.Warn("provider fetch failed", "provider", providerName, "media", media.Key(), "error", err)
		writeError(w, http.StatusBadGateway, "provider_error", "provider is currently unavailable")
	}
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	s.proxy.ServeStream(w, r, r.PathValue("token"))
}

func (s *Server) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	s.proxy.ServeSubtitle(w, r, r.PathValue("token"))
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, "not_found", "route not found")
}

func (s *Server) handleMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "GET, HEAD, OPTIONS")
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
}

func (s *Server) requireAPIKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("X-API-Key"))
		if key == "" {
			if auth := r.Header.Get("Authorization"); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
				key = strings.TrimSpace(auth[7:])
			}
		}
		// Compare fixed-length digests so neither the key value nor its length
		// leaks through timing.
		gotHash := sha256.Sum256([]byte(key))
		wantHash := sha256.Sum256([]byte(s.cfg.APIKey))
		if key == "" || subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="scraper-difilm"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid API key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			if _, ok := s.allowedOrigins[strings.ToLower(origin)]; ok {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
				w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges, X-Cache")
				if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
					w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
					w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Range, X-API-Key")
					w.Header().Set("Access-Control-Max-Age", "600")
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
		r.ResponseWriter.WriteHeader(code)
	}
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.WriteHeader(http.StatusOK)
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)

		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		attrs := []any{
			"method", r.Method,
			"route", route,
			"status", status,
			"bytes", rec.bytes,
			"duration_ms", float64(time.Since(start).Microseconds()) / 1000,
		}
		if route == "GET /healthz" {
			s.logger.Debug("request", attrs...)
			return
		}
		s.logger.Info("request", attrs...)
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("panic recovered", "panic", fmt.Sprint(rec), "route", r.Pattern, "stack", string(debug.Stack()))
				writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func parseIntParam(raw string, min, max int) (int, bool) {
	v, err := strconv.Atoi(raw)
	if err != nil || v < min || v > max {
		return 0, false
	}
	return v, true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorEnvelope{Error: errorBody{Code: code, Message: message}})
}
