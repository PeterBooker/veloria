package auth

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/antonlindstrom/pgstore"
	"github.com/google/uuid"
	"github.com/gorilla/sessions"
	"github.com/markbates/goth/gothic"
	"gorm.io/gorm"

	"veloria/internal/config"
	"veloria/internal/user"
)

type contextKey string

// UserContextKey is the context key for storing the current user.
const UserContextKey contextKey = "user"

const sessionName = "veloria-session"

const (
	userSessionMaxAge = 86400 * 7
	// A pending OAuth flow only has to outlive the round trip to the provider.
	oauthFlowMaxAge = 10 * 60
)

var sessionCleanupInterval = 5 * time.Minute

// SessionStore manages user sessions.
type SessionStore struct {
	store      sessions.Store
	closeStore func()
	closeOnce  sync.Once
	db         *gorm.DB
}

// NewSessionStore creates a new session store using PostgreSQL. It deletes
// expired session rows in the background until Close is called.
func NewSessionStore(sqlDB *sql.DB, db *gorm.DB, cfg *config.Config) (*SessionStore, error) {
	options := func(maxAge int) *sessions.Options {
		return &sessions.Options{
			Path:     "/",
			MaxAge:   maxAge,
			HttpOnly: true,
			Secure:   cfg.Env != "development",
			SameSite: http.SameSiteLaxMode,
		}
	}

	store, err := pgstore.NewPGStoreFromPool(sqlDB, []byte(cfg.SessionSecret))
	if err != nil {
		return nil, err
	}
	store.Options = options(userSessionMaxAge)

	flowStore, err := pgstore.NewPGStoreFromPool(sqlDB, []byte(cfg.SessionSecret))
	if err != nil {
		return nil, err
	}
	flowStore.Options = options(oauthFlowMaxAge)
	gothic.Store = flowStore

	// Both stores write to http_sessions, so one cleanup covers them.
	quit, done := store.Cleanup(sessionCleanupInterval)

	return &SessionStore{store: store, db: db, closeStore: func() {
		store.StopCleanup(quit, done)
		store.Close()
	}}, nil
}

// Close stops the expired-session cleanup and closes the session store.
func (s *SessionStore) Close() {
	s.closeOnce.Do(func() {
		if s.closeStore != nil {
			s.closeStore()
		}
	})
}

// SetUser signs the user in on a new session. The session the request
// presented is destroyed and its ID is never reused, so an ID that was known
// before login cannot become an authenticated one.
func (s *SessionStore) SetUser(w http.ResponseWriter, r *http.Request, userID uuid.UUID) error {
	session, _ := s.store.Get(r, sessionName)

	if session.ID != "" {
		// A negative MaxAge makes the store delete the row. The expired cookie
		// it writes is dropped: the response carries the new session's cookie.
		maxAge := session.Options.MaxAge
		session.Options.MaxAge = -1
		err := s.store.Save(r, discardResponseWriter{header: http.Header{}}, session)
		session.Options.MaxAge = maxAge
		if err != nil {
			return fmt.Errorf("destroying pre-login session: %w", err)
		}
	}

	// With no ID the store generates a fresh one on save.
	session.ID = ""
	session.IsNew = true
	session.Values = map[any]any{"user_id": userID.String()}
	return s.store.Save(r, w, session)
}

// discardResponseWriter is an http.ResponseWriter whose output is thrown away.
type discardResponseWriter struct {
	header http.Header
}

func (d discardResponseWriter) Header() http.Header       { return d.header }
func (discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (discardResponseWriter) WriteHeader(int)             {}

// GetUser retrieves the current user from the session.
func (s *SessionStore) GetUser(r *http.Request) (*user.User, error) {
	session, err := s.store.Get(r, sessionName)
	if err != nil {
		return nil, nil
	}

	userIDStr, ok := session.Values["user_id"].(string)
	if !ok || userIDStr == "" {
		return nil, nil
	}

	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		return nil, nil
	}

	var u user.User
	if err := s.db.First(&u, "id = ? AND deleted_at IS NULL", userID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}

	return &u, nil
}

// ClearSession removes the user from the session.
func (s *SessionStore) ClearSession(w http.ResponseWriter, r *http.Request) error {
	session, _ := s.store.Get(r, sessionName)
	session.Values["user_id"] = ""
	session.Options.MaxAge = -1
	return session.Save(r, w)
}

// UserFromContext retrieves the user from request context.
func UserFromContext(ctx context.Context) *user.User {
	u, _ := ctx.Value(UserContextKey).(*user.User)
	return u
}
