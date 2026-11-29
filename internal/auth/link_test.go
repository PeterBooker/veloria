package auth

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/markbates/goth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type fakeUser struct {
	id      string
	email   string
	isAdmin bool
}

type fakeIdentity struct {
	userID     string
	provider   string
	providerID string
}

// userDB is a database/sql connector that answers the statements
// findOrCreateUser sends for the users and oauth_identities tables from
// memory, so the real GORM queries run without Postgres.
type userDB struct {
	mu         sync.Mutex
	users      []fakeUser
	identities []fakeIdentity
}

func (d *userDB) Connect(context.Context) (driver.Conn, error) { return userConn{d}, nil }
func (d *userDB) Driver() driver.Driver                        { return userDriver{d} }

type userDriver struct{ d *userDB }

func (u userDriver) Open(string) (driver.Conn, error) { return userConn(u), nil }

type userConn struct{ d *userDB }

func (userConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("prepare not supported") }
func (userConn) Close() error                        { return nil }
func (userConn) Begin() (driver.Tx, error)           { return userTx{}, nil }

type userTx struct{}

func (userTx) Commit() error   { return nil }
func (userTx) Rollback() error { return nil }

type fakeRows struct {
	cols []string
	rows [][]driver.Value
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

var (
	insertColumns   = regexp.MustCompile(`^INSERT INTO "\w+" \(([^)]*)\)`)
	returningColumn = regexp.MustCompile(`RETURNING (.*)$`)
)

func argString(args []driver.NamedValue, i int) string {
	s, _ := args[i].Value.(string)
	return s
}

// inserted maps the column names of an INSERT to the values bound to them.
func inserted(query string, args []driver.NamedValue) map[string]string {
	m := insertColumns.FindStringSubmatch(query)
	values := make(map[string]string)
	if m == nil {
		return values
	}
	for i, col := range strings.Split(m[1], ",") {
		if i < len(args) {
			values[strings.Trim(col, `"`)] = argString(args, i)
		}
	}
	return values
}

func returning(query string) *fakeRows {
	out := &fakeRows{}
	m := returningColumn.FindStringSubmatch(query)
	if m == nil {
		return out
	}
	row := []driver.Value{}
	for col := range strings.SplitSeq(m[1], ",") {
		col = strings.Trim(strings.TrimSpace(col), `"`)
		out.cols = append(out.cols, col)
		if col == "id" {
			row = append(row, uuid.NewString())
		} else {
			row = append(row, nil)
		}
	}
	out.rows = [][]driver.Value{row}
	return out
}

func userRow(u fakeUser) []driver.Value {
	return []driver.Value{u.id, u.email, u.email, u.isAdmin}
}

var userColumns = []string{"id", "name", "email", "is_admin"}

func (c userConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	d := c.d
	d.mu.Lock()
	defer d.mu.Unlock()

	switch {
	case strings.HasPrefix(query, `SELECT * FROM "oauth_identities" WHERE provider = $1 AND provider_id = $2`):
		out := &fakeRows{cols: []string{"id", "user_id", "provider", "provider_id"}}
		for _, i := range d.identities {
			if i.provider == argString(args, 0) && i.providerID == argString(args, 1) {
				out.rows = append(out.rows, []driver.Value{uuid.NewString(), i.userID, i.provider, i.providerID})
			}
		}
		return out, nil

	case strings.HasPrefix(query, `SELECT * FROM "users" WHERE id = $1`):
		out := &fakeRows{cols: userColumns}
		for _, u := range d.users {
			if u.id == argString(args, 0) {
				out.rows = append(out.rows, userRow(u))
			}
		}
		return out, nil

	case strings.HasPrefix(query, `SELECT * FROM "users" WHERE email = $1`):
		out := &fakeRows{cols: userColumns}
		for _, u := range d.users {
			if u.email == argString(args, 0) {
				out.rows = append(out.rows, userRow(u))
			}
		}
		return out, nil

	case strings.HasPrefix(query, `INSERT INTO "users"`):
		values := inserted(query, args)
		rows := returning(query)
		d.users = append(d.users, fakeUser{id: rows.rows[0][0].(string), email: values["email"]})
		return rows, nil

	case strings.HasPrefix(query, `INSERT INTO "oauth_identities"`):
		values := inserted(query, args)
		d.identities = append(d.identities, fakeIdentity{
			userID:     values["user_id"],
			provider:   values["provider"],
			providerID: values["provider_id"],
		})
		return returning(query), nil
	}
	return nil, fmt.Errorf("unexpected query: %s", query)
}

func (c userConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(query, "UPDATE ") {
		return driver.RowsAffected(1), nil
	}
	return nil, fmt.Errorf("unexpected exec: %s", query)
}

func (d *userDB) gorm(t *testing.T) *gorm.DB {
	t.Helper()
	sqlDB := sql.OpenDB(d)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	return db
}

func (d *userDB) identitiesOf(userID string) []fakeIdentity {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []fakeIdentity
	for _, i := range d.identities {
		if i.userID == userID {
			out = append(out, i)
		}
	}
	return out
}

func (d *userDB) userCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.users)
}

const adminEmail = "admin@example.test"

var adminID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("admin")).String()

// newUserDB holds one admin who signed in earlier with a GitHub account.
func newUserDB() *userDB {
	return &userDB{
		users:      []fakeUser{{id: adminID, email: adminEmail, isAdmin: true}},
		identities: []fakeIdentity{{userID: adminID, provider: "github", providerID: "1"}},
	}
}

// withDatabase makes the fixture resolve users with the real findOrCreateUser.
func (f *authFixture) withDatabase(d *userDB) {
	f.auth.db = d.gorm(f.t)
	f.auth.resolveUser = f.auth.findOrCreateUser
}

// An Atlassian account the Veloria user has never used must not be attached
// to an existing account by an email Atlassian does not vouch for, and an
// unvouched email must not claim a new account either: the address owner's
// later verified login would join it.
func TestCallbackRefusesUnverifiedEmail(t *testing.T) {
	tests := []struct {
		name    string
		profile string
	}{
		{
			name:    "email_verified false matches an existing account",
			profile: `{"account_id":"mallory","email":"admin@example.test","email_verified":false}`,
		},
		{
			name:    "email_verified missing matches an existing account",
			profile: `{"account_id":"mallory","email":"admin@example.test"}`,
		},
		{
			name:    "email_verified false on a new address",
			profile: `{"account_id":"mallory","email":"someone-else@example.test","email_verified":false}`,
		},
		{
			name:    "empty email",
			profile: `{"account_id":"mallory","email":"","email_verified":true}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newUserDB()
			d.users = append(d.users, fakeUser{id: uuid.NewString(), email: ""})
			usersBefore := d.userCount()

			f := newAuthFixture(t)
			f.withDatabase(d)
			f.idp.grant("code", "mallory")
			f.idp.profile("mallory", tt.profile)

			b := f.browser()
			res := b.complete("code")

			assert.Equal(t, "/login?error=email_unverified", res.Header.Get("Location"))
			assert.Empty(t, b.cookie(sessionName), "a session was issued")
			assert.Len(t, d.identitiesOf(adminID), 1, "an identity was linked to the admin")
			assert.Equal(t, usersBefore, d.userCount(), "a user was created")
		})
	}
}

func TestCallbackRefusesEmptyAccountID(t *testing.T) {
	d := newUserDB()
	f := newAuthFixture(t)
	f.withDatabase(d)
	f.idp.grant("code", "mallory")
	f.idp.profile("mallory", `{"account_id":"","email":"admin@example.test","email_verified":true}`)

	b := f.browser()
	res := b.complete("code")

	assert.Equal(t, "/login?error=user_failed", res.Header.Get("Location"))
	assert.Empty(t, b.cookie(sessionName), "a session was issued")
	assert.Len(t, d.identitiesOf(adminID), 1, "an identity was linked to the admin")
}

func TestCallbackSignsInWithVerifiedOrKnownIdentity(t *testing.T) {
	t.Run("verified email links to the existing account", func(t *testing.T) {
		d := newUserDB()
		f := newAuthFixture(t)
		f.withDatabase(d)
		f.idp.grant("code", "admin-atlassian")
		f.idp.profile("admin-atlassian", `{"account_id":"admin-atlassian","email":"admin@example.test","email_verified":true}`)

		b := f.browser()
		b.signIn("code")

		assert.Equal(t, adminID, f.store.userIDFor(t, b.cookie(sessionName)))
		assert.Len(t, d.identitiesOf(adminID), 2)
	})

	t.Run("verified email on a new address creates an account", func(t *testing.T) {
		d := newUserDB()
		f := newAuthFixture(t)
		f.withDatabase(d)
		f.idp.grant("code", "newcomer")
		f.idp.profile("newcomer", `{"account_id":"newcomer","email":"new@example.test","email_verified":true}`)

		b := f.browser()
		b.signIn("code")

		userID := f.store.userIDFor(t, b.cookie(sessionName))
		assert.NotEqual(t, adminID, userID)
		assert.Len(t, d.identitiesOf(userID), 1)
		assert.Equal(t, 2, d.userCount())
	})

	t.Run("linked identity signs in without a verified email", func(t *testing.T) {
		d := newUserDB()
		d.identities = append(d.identities, fakeIdentity{userID: adminID, provider: "atlassian", providerID: "admin-atlassian"})
		f := newAuthFixture(t)
		f.withDatabase(d)
		f.idp.grant("code", "admin-atlassian")
		f.idp.profile("admin-atlassian", `{"account_id":"admin-atlassian","email":"changed@example.test","email_verified":false}`)

		b := f.browser()
		b.signIn("code")

		assert.Equal(t, adminID, f.store.userIDFor(t, b.cookie(sessionName)))
	})
}

// GitHub through goth only reports a verified address; GitLab and any other
// provider must say so in the profile before the email can claim an account.
func TestFindOrCreateUserEmailVerificationByProvider(t *testing.T) {
	tests := []struct {
		name string
		user goth.User
		link bool
	}{
		{
			name: "github",
			user: goth.User{Provider: "github", UserID: "2", Email: adminEmail},
			link: true,
		},
		{
			name: "gitlab confirmed",
			user: goth.User{Provider: "gitlab", UserID: "7", Email: adminEmail,
				RawData: map[string]any{"confirmed_at": "2024-01-02T03:04:05Z"}},
			link: true,
		},
		{
			name: "gitlab unconfirmed",
			user: goth.User{Provider: "gitlab", UserID: "7", Email: adminEmail,
				RawData: map[string]any{"confirmed_at": nil}},
		},
		{
			name: "gitlab without confirmation data",
			user: goth.User{Provider: "gitlab", UserID: "7", Email: adminEmail},
		},
		{
			name: "github without an email",
			user: goth.User{Provider: "github", UserID: "2"},
		},
		{
			name: "unknown provider",
			user: goth.User{Provider: "other", UserID: "9", Email: adminEmail,
				RawData: map[string]any{"email_verified": true}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newUserDB()
			d.users = append(d.users, fakeUser{id: uuid.NewString(), email: ""})
			usersBefore := d.userCount()
			h := NewHandler(nil, nil, nil)
			h.db = d.gorm(t)

			u, err := h.findOrCreateUser(tt.user)

			if tt.link {
				require.NoError(t, err)
				assert.Equal(t, adminID, u.ID.String())
				assert.Len(t, d.identitiesOf(adminID), 2)
				return
			}
			assert.Error(t, err)
			assert.Nil(t, u)
			assert.Len(t, d.identitiesOf(adminID), 1, "an identity was linked to the admin")
			assert.Equal(t, usersBefore, d.userCount(), "a user was created")
		})
	}
}
