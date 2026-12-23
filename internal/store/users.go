package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// User is a dashboard account. Role "owner" manages everything and is held
// only by the bootstrap account — it is never granted, demoted, or deleted;
// "user" can
// sign in and manage their own account (namespace membership scopes what they
// see — added with namespaces).
// RoleSuperadmin administers the instance itself — policy, plans, storage,
// every organization and every user. It is not a tenant: it owns no account
// and holds no caches, because running the service and buying it are different
// jobs and an audit line is only worth reading while they stay apart. Seeded
// from the configured password when the container first starts.
const RoleSuperadmin = "superadmin"

// RoleUser is everyone else: a login, whose reach is the organizations it is a
// member of. Note that account_members.role has its own vocabulary (owner /
// admin / user) for authority *inside* an organization — a user with no
// instance role at all is the owner of their own workspace.
const RoleUser = "user"

type User struct {
	ID          int64
	Name        string
	Email       string // optional; unique when set; usable for sign-in
	PassHash    string
	Role        string // RoleSuperadmin | RoleUser
	Status      string // "active" | "pending" (awaiting approval)
	TOTPEnabled bool
	Theme       string // dashboard palette id ("" = default); light/dark is a browser choice
	Locale      string // UI language id ("" = fall back to Accept-Language)
	Created     int64
}

// Superadmin reports whether this login administers the instance. Always ask
// this rather than comparing Role: "owner" also names an organization role,
// and the two meanings sat on the same string for a long time.
func (u *User) Superadmin() bool { return u != nil && u.Role == RoleSuperadmin }

// ErrNameTaken means the username/account slug is already in use. The slug
// namespace is public (caches mount at /c/{slug}), so surfacing this to the
// client is fine — unlike an email collision, which must stay generic.
var ErrNameTaken = errors.New("name already taken")

const userCols = `id,username,COALESCE(email,''),password_hash,role,status,totp_enabled,theme,locale,created`

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	var totp int
	if err := row.Scan(&u.ID, &u.Name, &u.Email, &u.PassHash, &u.Role, &u.Status, &totp, &u.Theme, &u.Locale, &u.Created); err != nil {
		return nil, err
	}
	u.TOTPEnabled = totp != 0
	return &u, nil
}

// CreateUser inserts a dashboard user with a bcrypt password hash, plus their
// personal account (kind "user", slug == username) with the user as its
// admin. Usernames and account slugs share one global pool. It returns the
// stored row, so what callers render and mail is the record validation
// accepted — never the raw form echo.
func (db *DB) CreateUser(name, email, passHash, role string) (*User, error) {
	return db.createUser(name, email, passHash, role, "active")
}

// Signup is a self-registration: the user, their own account on the chosen plan
// (0 = none), and an organization of theirs when Org names one.
type Signup struct {
	Name, Email, PassHash string
	Status                string
	PlanID                int64
	Org                   string
}

// SignUp stores a registration whole or not at all, so nobody ends up outside
// the plan they signed up for.
func (db *DB) SignUp(in Signup) (*User, error) {
	u := &User{Name: in.Name, Email: in.Email, PassHash: in.PassHash, Role: "user", Status: in.Status, Created: time.Now().Unix()}
	err := db.write(func(tx *sql.Tx) error {
		workspace, err := insertUser(tx, u)
		if err != nil {
			return err
		}
		if err := setAccountPlan(tx, workspace, in.PlanID); err != nil {
			return err
		}
		if in.Org == "" {
			return nil
		}
		return createOrg(tx, &Account{Slug: in.Org, Kind: "org", Created: u.Created}, u.ID, in.PlanID)
	})
	if err != nil {
		return nil, err
	}
	return db.GetUser(u.ID)
}

func (db *DB) createUser(name, email, passHash, role, status string) (*User, error) {
	u := &User{Name: name, Email: email, PassHash: passHash, Role: role, Status: status, Created: time.Now().Unix()}
	err := db.write(func(tx *sql.Tx) error {
		_, err := insertUser(tx, u)
		return err
	})
	if err != nil {
		return nil, err
	}
	return db.GetUser(u.ID)
}

// insertUser returns the id of the account that came with the user, 0 for a
// superadmin: that role administers organizations and is not in one. Everyone
// else gets a workspace named after them, which is what their caches hang off.
func insertUser(tx *sql.Tx, u *User) (workspace int64, err error) {
	if !ValidSlug(u.Name) {
		return 0, errors.New("invalid username (lowercase letters, digits, - and _)")
	}
	var taken int
	if err := tx.QueryRow(`SELECT 1 FROM accounts WHERE slug=?`, u.Name).Scan(&taken); err == nil {
		return 0, ErrNameTaken
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var email any
	if u.Email != "" {
		email = u.Email
	}
	if err := tx.QueryRow(
		`INSERT INTO users (username,email,password_hash,role,status,created) VALUES (?,?,?,?,?,?) RETURNING id`,
		u.Name, email, u.PassHash, u.Role, u.Status, u.Created).Scan(&u.ID); err != nil {
		return 0, err
	}
	if u.Role == RoleSuperadmin {
		return 0, nil
	}
	if err := tx.QueryRow(`INSERT INTO accounts (slug, kind, created) VALUES (?,?,?) RETURNING id`,
		u.Name, "org", u.Created).Scan(&workspace); err != nil {
		return 0, err
	}
	return workspace, makeOwner(tx, workspace, u.ID)
}

// GetUser resolves a live user; a soft-deleted one reads as ErrNotFound. The
// activity entries keep the actor's name at write time, so it needs no lookup here.
func (db *DB) GetUser(id int64) (*User, error) {
	u, err := scanUser(db.r.QueryRow(`SELECT `+userCols+` FROM users WHERE id=? AND status<>'deleted'`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// GetUserByName resolves a live (not soft-deleted) user by username. Used only
// by the sign-in path, which must never match a deleted account.
func (db *DB) GetUserByName(name string) (*User, error) {
	u, err := scanUser(db.r.QueryRow(`SELECT `+userCols+` FROM users WHERE username=? AND status<>'deleted'`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// GetUserByLogin resolves a sign-in identifier: username, or email when it
// contains an @.
func (db *DB) GetUserByLogin(login string) (*User, error) {
	if strings.Contains(login, "@") {
		u, err := scanUser(db.r.QueryRow(`SELECT `+userCols+` FROM users WHERE email=? AND status<>'deleted'`, login))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return u, err
	}
	return db.GetUserByName(login)
}

func (db *DB) ListUsers() ([]User, error) {
	rows, err := db.r.Query(`SELECT ` + userCols + ` FROM users WHERE status<>'deleted' ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// UsersExist reports whether any account exists (first-run detection).
func (db *DB) UsersExist() bool {
	var one int
	return db.r.QueryRow(`SELECT 1 FROM users LIMIT 1`).Scan(&one) == nil
}

func (db *DB) SetUserPassword(id int64, passHash string) error {
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE users SET password_hash=? WHERE id=?`, passHash, id)
		return err
	})
}

// ErrPasswordChanged refuses a change authorized by a password that is no
// longer the current one.
var ErrPasswordChanged = errors.New("the password was changed meanwhile")

// ReplaceUserPassword changes a password only while it is still the one the
// request was checked against.
func (db *DB) ReplaceUserPassword(id int64, currentHash, newHash string) error {
	return db.write(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE users SET password_hash=? WHERE id=? AND password_hash=?`, newHash, id, currentHash)
		if err != nil {
			return fmt.Errorf("replace the password of user %d: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("replace the password of user %d: %w", id, err)
		}
		if n == 0 {
			return ErrPasswordChanged
		}
		return nil
	})
}

// bcrypt ignores what follows its 72nd byte.
const (
	MinPassword = 8
	MaxPassword = 72
)

var (
	ErrPasswordShort = fmt.Errorf("passwords need at least %d characters", MinPassword)
	ErrPasswordLong  = fmt.Errorf("passwords are at most %d bytes", MaxPassword)
)

// ValidPassword is the rule every new password goes through.
func ValidPassword(pw string) error {
	switch {
	case len(pw) < MinPassword:
		return ErrPasswordShort
	case len(pw) > MaxPassword:
		return ErrPasswordLong
	}
	return nil
}

// SetUserStatus flips approval state ("active" | "pending").
func (db *DB) SetUserStatus(id int64, status string) error {
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE users SET status=? WHERE id=?`, status, id)
		return err
	})
}

// SetUserEmail updates the sign-in alias ("" clears it).
func (db *DB) SetUserEmail(id int64, email string) error {
	return db.write(func(tx *sql.Tx) error {
		var v any
		if email != "" {
			v = email
		}
		_, err := tx.Exec(`UPDATE users SET email=? WHERE id=?`, v, id)
		return err
	})
}

// SetUserTheme stores the user's dashboard palette id ("" = default).
func (db *DB) SetUserTheme(id int64, theme string) error {
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE users SET theme=? WHERE id=?`, theme, id)
		return err
	})
}

// SetUserLocale stores the user's UI language id ("" = follow the browser).
func (db *DB) SetUserLocale(id int64, locale string) error {
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE users SET locale=? WHERE id=?`, locale, id)
		return err
	})
}

// DeleteUser soft-deletes a user: their access is revoked for real (passkeys,
// sessions, org memberships and personal-account tokens all go), but the users
// row and personal account are kept, flagged status='deleted', so audit-log
// references to them still resolve. The email is cleared to free the unique
// index for a future signup; the username/slug stays reserved (the row keeps
// it). Personal-account caches are left in place (orphaned, super-admin
// managed) rather than cascading data away.
func (db *DB) DeleteUser(id int64) error {
	return db.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM passkeys WHERE user_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id=?`, id); err != nil {
			return err
		}
		var name string
		if err := tx.QueryRow(`SELECT username FROM users WHERE id=?`, id).Scan(&name); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM account_members WHERE user_id=?`, id); err != nil {
			return err
		}
		// Credentials die with the user: every token of their personal account
		// is revoked (org tokens belong to the org, not to its members).
		if _, err := tx.Exec(`UPDATE tokens SET revoked=1 WHERE account_id IN
			(SELECT id FROM accounts WHERE slug=?)`, name); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE accounts SET status='deleted' WHERE slug=?`, name); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE users SET status='deleted', email=NULL WHERE id=?`, id)
		return err
	})
}

// UserTOTP returns a user's enrolled secret (nil if none) and enabled state.
func (db *DB) UserTOTP(id int64) (secret []byte, enabled bool, err error) {
	var e int
	err = db.r.QueryRow(`SELECT totp_secret, totp_enabled FROM users WHERE id=?`, id).Scan(&secret, &e)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	secret, err = db.unseal(secret)
	return secret, e != 0, err
}

var ErrTOTPEnabled = errors.New("two-factor authentication is already enabled")

// SetUserTOTPSecret stores a freshly-generated secret (not yet enabled).
func (db *DB) SetUserTOTPSecret(id int64, secret []byte) error {
	sealed, err := db.seal(secret)
	if err != nil {
		return err
	}
	return db.write(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE users SET totp_secret=? WHERE id=? AND totp_enabled=0`, sealed, id)
		if err != nil {
			return fmt.Errorf("store totp secret of user %d: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store totp secret of user %d: %w", id, err)
		}
		if n == 0 {
			return ErrTOTPEnabled
		}
		return nil
	})
}

// SetUserTOTPEnabled toggles 2FA; disabling clears the secret.
func (db *DB) SetUserTOTPEnabled(id int64, enabled bool) error {
	return db.write(func(tx *sql.Tx) error {
		if !enabled {
			_, err := tx.Exec(`UPDATE users SET totp_enabled=0, totp_secret=NULL WHERE id=?`, id)
			return err
		}
		_, err := tx.Exec(`UPDATE users SET totp_enabled=1 WHERE id=?`, id)
		return err
	})
}
