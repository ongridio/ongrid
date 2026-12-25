package user

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"

	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/auth"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const minPasswordLength = 8

var (
	emailRegex = regexp.MustCompile("^[a-zA-Z0-9!#$%&'*+/=?^_`{|}~-]+(?:\\.[a-zA-Z0-9!#$%&'*+/=?^_`{|}~-]+)*@(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?\\.)+[a-zA-Z]{2,}$")
	phoneRegex = regexp.MustCompile(`^(?:\+?86)?1[3-9]\d{9}$|^\+[1-9]\d{6,14}$`)
)

func validateEmail(email string) bool {
	if len(email) < 3 || len(email) > 254 {
		return false
	}
	return emailRegex.MatchString(email)
}

func validatePhone(phone string) bool {
	if phone == "" {
		return true
	}
	return phoneRegex.MatchString(phone)
}

type SessionPolicy interface {
	Advance(context.Context, *model.User, *model.LoginSession, string) error
}

// Usecase is the iam/user biz facade. It owns the authentication flows and
// the admin-side user management operations.
type Usecase struct {
	repo          Repo
	sessionPolicy SessionPolicy
	signer        *auth.Signer
	log           *slog.Logger
}

// NewUsecase builds the usecase. log may be nil.
func NewUsecase(repo Repo, signer *auth.Signer, log *slog.Logger) *Usecase {
	return &Usecase{repo: repo, signer: signer, log: log}
}

func (u *Usecase) SetSessionPolicy(policy SessionPolicy) { u.sessionPolicy = policy }

// TokenPair is the return value of Login / Refresh.
type TokenPair struct {
	ProviderID   uint64
	Provider     string
	AccessToken  string
	RefreshToken string
	ExpiresIn    int64 // seconds until access token expiry
	Role         string
	UserID       uint64
}

// Register creates a new user with the given role. role must be RoleAdmin or
// RoleUser. The caller (HTTP layer) is responsible for enforcing "only
// existing admins may register new users".
func (u *Usecase) Register(ctx context.Context, email, password, role string) (*model.User, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" || password == "" {
		return nil, fmt.Errorf("%w: email and password required", errs.ErrInvalid)
	}
	if !validateEmail(email) {
		return nil, fmt.Errorf("%w: invalid email format", errs.ErrInvalid)
	}
	if utf8.RuneCountInString(password) < minPasswordLength {
		return nil, fmt.Errorf("%w: password must be at least %d characters", errs.ErrInvalid, minPasswordLength)
	}
	if role == "" {
		role = model.RoleUser
	}
	if !model.IsValidRole(role) {
		return nil, fmt.Errorf("%w: unknown role %q", errs.ErrInvalid, role)
	}

	if existing, err := u.repo.GetByEmail(ctx, email); err == nil && existing != nil {
		return nil, fmt.Errorf("%w: email already registered", errs.ErrConflict)
	} else if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return nil, err
	}

	ph, err := hashPassword(password)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	user := &model.User{
		Email:    email,
		PassHash: ph,
		Role:     role,
		Status:   model.StatusActive,
	}
	if err := u.repo.Create(ctx, user); err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}
	// Never echo the hash back.
	user.PassHash = ""
	return user, nil
}

// Login verifies credentials and returns a fresh access/refresh pair.
func (u *Usecase) Login(ctx context.Context, email, password string) (*TokenPair, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" || password == "" {
		return nil, fmt.Errorf("%w: email and password required", errs.ErrInvalid)
	}
	user, err := u.repo.GetByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, errs.ErrUnauthorized
		}
		return nil, err
	}
	if user.Status != model.StatusActive {
		return nil, errs.ErrUnauthorized
	}
	if user.PassHash == "" || !verifyPassword(password, user.PassHash) {
		return nil, errs.ErrUnauthorized
	}
	pair, err := u.issuePair(ctx, user, 0, nil)
	if errors.Is(err, errs.ErrForbidden) {
		// Expose the required sign-in method only after password verification.
		return nil, ErrOIDCRequired
	}
	return pair, err
}

var ErrOIDCRequired = errors.New("OIDC sign-in required")

// NewSSOViewer checks the address format. The provider policy decides
// whether the passwordless account also needs a verified email.
func NewSSOViewer(email, name string) *model.User {
	email = strings.ToLower(strings.TrimSpace(email))
	if !validateEmail(email) {
		return nil
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name, _, _ = strings.Cut(email, "@")
	}
	if utf8.RuneCountInString(name) > 128 {
		name = string([]rune(name)[:128])
	}
	return &model.User{Email: email, DisplayName: name, Role: model.RoleViewer, Status: model.StatusActive}
}

// HasPassword prevents the UI from offering to remove a sole sign-in method.
func (u *Usecase) HasPassword(ctx context.Context, id uint64) (bool, error) {
	account, err := u.repo.GetByID(ctx, id)
	if err != nil {
		return false, err
	}
	return account.Status == model.StatusActive && account.PassHash != "", nil
}

// CheckPassword is required to add or remove a sign-in method.
func (u *Usecase) CheckPassword(ctx context.Context, id uint64, password string) error {
	account, err := u.repo.GetByID(ctx, id)
	if err != nil || account.Status != model.StatusActive || password == "" || account.PassHash == "" || !verifyPassword(password, account.PassHash) {
		return errs.ErrUnauthorized
	}
	return nil
}

// IssueForSSO rechecks current local status and privileges after OIDC verification.
func (u *Usecase) IssueForSSO(ctx context.Context, id, bindingID uint64) (*TokenPair, string, error) {
	account, err := u.repo.GetByID(ctx, id)
	if err != nil || account.Status != model.StatusActive || bindingID == 0 || u.sessionPolicy == nil {
		return nil, "", errs.ErrForbidden
	}
	pair, err := u.issuePair(ctx, account, bindingID, nil)
	return pair, account.Email, err
}

// Refresh verifies a refresh token and issues a new access/refresh pair.
// Recheck the binding and any required sign-in method before extending a session.
func (u *Usecase) Refresh(ctx context.Context, refreshToken string) (*TokenPair, error) {
	if refreshToken == "" {
		return nil, fmt.Errorf("%w: refresh_token required", errs.ErrInvalid)
	}
	claims, err := u.signer.VerifyRefresh(refreshToken)
	if err != nil {
		return nil, errs.ErrUnauthorized
	}
	user, err := u.repo.GetByID(ctx, claims.UserID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, errs.ErrUnauthorized
		}
		return nil, err
	}
	if user.Status != model.StatusActive {
		return nil, errs.ErrUnauthorized
	}
	pair, err := u.issuePair(ctx, user, claims.OIDCBindingID, claims)
	if errors.Is(err, errs.ErrForbidden) {
		return nil, errs.ErrUnauthorized
	}
	return pair, err
}

// BootstrapAdmin seeds the first admin on a fresh DB. Idempotent: if the
// users table is non-empty it returns nil without touching anything.
func (u *Usecase) BootstrapAdmin(ctx context.Context, email, password string) error {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" || password == "" {
		return nil
	}
	n, err := u.repo.Count(ctx)
	if err != nil {
		return fmt.Errorf("count users: %w", err)
	}
	if n > 0 {
		if u.log != nil {
			u.log.Info("bootstrap admin skipped; users table non-empty", "existing", n)
		}
		return nil
	}
	ph, err := hashPassword(password)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	user := &model.User{
		Email: email,
		// Default DisplayName fixed to "admin" so the SPA shows a clean
		// label in the sidebar / user menu instead of the email address.
		// Operators can rename via /v1/users/{id} later.
		DisplayName: "admin",
		PassHash:    ph,
		Role:        model.RoleAdmin,
		IsSuperuser: true,
		Status:      model.StatusActive,
	}
	if err := u.repo.Create(ctx, user); err != nil {
		return fmt.Errorf("create admin: %w", err)
	}
	if u.log != nil {
		u.log.Info("bootstrap admin created", "email", email, "id", user.ID)
	}
	return nil
}

// GetByID returns a user by id with PassHash cleared.
func (u *Usecase) GetByID(ctx context.Context, id uint64) (*model.User, error) {
	user, err := u.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	user.PassHash = ""
	return user, nil
}

// List returns all users with PassHash cleared.
func (u *Usecase) List(ctx context.Context) ([]*model.User, error) {
	users, err := u.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, user := range users {
		user.PassHash = ""
	}
	return users, nil
}

// Delete removes a user by id.
func (u *Usecase) Delete(ctx context.Context, id uint64) error {
	return u.repo.Delete(ctx, id)
}

// ErrAdminPasswordRequired prevents a promotion that would leave a platform
// administrator dependent on a single external sign-in method.
var ErrAdminPasswordRequired = fmt.Errorf("%w: admin requires password sign-in", errs.ErrConflict)

// ErrLastLocalAdmin preserves a recovery path if the identity provider is unavailable.
var ErrLastLocalAdmin = fmt.Errorf("%w: at least one active password administrator is required", errs.ErrConflict)

// SetRole updates a user's role. The legacy is_superuser column
// is kept in sync (admin ⇔ superuser) so the
// casbin short-circuit in authzmw / JWT claim stay correct.
func (u *Usecase) SetRole(ctx context.Context, id uint64, role string) error {
	if !model.IsValidRole(role) {
		return fmt.Errorf("%w: unknown role %q", errs.ErrInvalid, role)
	}
	return u.repo.UpdateRole(ctx, id, role)
}

// AccountPatch distinguishes omitted fields from an explicit empty value.
type AccountPatch struct {
	DisplayName *string
	Phone       *string
	Status      *string
}

func (u *Usecase) UpdateAccount(ctx context.Context, id uint64, patch AccountPatch) error {
	if patch.DisplayName != nil {
		name := strings.TrimSpace(*patch.DisplayName)
		if len(name) > 128 {
			return fmt.Errorf("%w: display_name too long (max 128)", errs.ErrInvalid)
		}
		patch.DisplayName = &name
	}
	if patch.Phone != nil {
		phone := strings.TrimSpace(*patch.Phone)
		if len(phone) > 32 {
			return fmt.Errorf("%w: phone too long (max 32)", errs.ErrInvalid)
		}
		if !validatePhone(phone) {
			return fmt.Errorf("%w: invalid phone format", errs.ErrInvalid)
		}
		patch.Phone = &phone
	}
	if patch.Status != nil && *patch.Status != model.StatusActive && *patch.Status != model.StatusDisabled {
		return fmt.Errorf("%w: unknown status %q", errs.ErrInvalid, *patch.Status)
	}
	return u.repo.UpdateAccount(ctx, id, patch)
}

func (u *Usecase) UpdateProfile(ctx context.Context, id uint64, displayName, phone string) error {
	return u.UpdateAccount(ctx, id, AccountPatch{DisplayName: &displayName, Phone: &phone})
}

func (u *Usecase) SetStatus(ctx context.Context, id uint64, status string) error {
	return u.UpdateAccount(ctx, id, AccountPatch{Status: &status})
}

// SetSuperuser was retired May 2026 — the privilege tier is now a
// single field (role). The DB column + JWT claim + casbin short-circuit
// stay for back-compat, but admin and superuser are kept in sync via
// SetRole / Create and the boot-time EnsureSuperuser migration.

// ResetPassword overwrites the user's password hash. Admin-only flow.
func (u *Usecase) ResetPassword(ctx context.Context, id uint64, newPassword string) error {
	if newPassword == "" {
		return fmt.Errorf("%w: password required", errs.ErrInvalid)
	}
	if utf8.RuneCountInString(newPassword) < minPasswordLength {
		return fmt.Errorf("%w: password must be at least %d characters", errs.ErrInvalid, minPasswordLength)
	}
	ph, err := hashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	return u.repo.UpdatePassHash(ctx, id, ph)
}

// CreateInput is the form payload for the admin "invite user" flow.
// Privilege tier collapsed to Role only (May 2026); the legacy
// is_superuser column is derived from Role inside Create.
type CreateInput struct {
	Email       string
	Password    string
	DisplayName string
	Phone       string
	Role        string // admin | user
}

// Create persists a new user with full profile fields. Admin-only;
// caller enforces permission. Returns the user with PassHash cleared.
func (u *Usecase) Create(ctx context.Context, in CreateInput) (*model.User, error) {
	email := strings.TrimSpace(strings.ToLower(in.Email))
	if email == "" {
		return nil, fmt.Errorf("%w: email required", errs.ErrInvalid)
	}
	if !validateEmail(email) {
		return nil, fmt.Errorf("%w: invalid email format", errs.ErrInvalid)
	}
	phone := strings.TrimSpace(in.Phone)
	if phone != "" && !validatePhone(phone) {
		return nil, fmt.Errorf("%w: invalid phone format", errs.ErrInvalid)
	}
	if in.Password == "" {
		return nil, fmt.Errorf("%w: password required", errs.ErrInvalid)
	}
	if utf8.RuneCountInString(in.Password) < minPasswordLength {
		return nil, fmt.Errorf("%w: password must be at least %d characters", errs.ErrInvalid, minPasswordLength)
	}
	role := in.Role
	if role == "" {
		role = model.RoleUser
	}
	if !model.IsValidRole(role) {
		return nil, fmt.Errorf("%w: unknown role %q", errs.ErrInvalid, role)
	}
	if existing, err := u.repo.GetByEmail(ctx, email); err == nil && existing != nil {
		return nil, fmt.Errorf("%w: email already registered", errs.ErrConflict)
	} else if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return nil, err
	}
	ph, err := hashPassword(in.Password)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	// Display name fallback: when the form arrives without one (older
	// SPA / API caller), default to the email's local-part so the
	// sidebar / chat author / membership list don't silently fall back
	// to showing the full email address — the new SPA marks the field
	// required and auto-suggests the local-part as the user types
	// email, this branch covers anything that bypasses the SPA.
	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		if at := strings.Index(email, "@"); at > 0 {
			displayName = email[:at]
		} else {
			displayName = email
		}
	}
	user := &model.User{
		Email:       email,
		PassHash:    ph,
		DisplayName: displayName,
		Phone:       strings.TrimSpace(in.Phone),
		Role:        role,
		IsSuperuser: role == model.RoleAdmin,
		Status:      model.StatusActive,
	}
	if err := u.repo.Create(ctx, user); err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}
	user.PassHash = ""
	return user, nil
}

// EnsureSuperuser idempotently flips legacy admins (Role == admin) to
// IsSuperuser=true. Used by the boot migration so the existing JWT-
// based admin flag aligns with the new column. Same boot pass also
// backfills empty display_name → email local-part so existing rows
// stop showing the full email in the sidebar / chat author position.
func (u *Usecase) EnsureSuperuser(ctx context.Context) error {
	users, err := u.repo.List(ctx)
	if err != nil {
		return err
	}
	for _, user := range users {
		if user.Role == model.RoleAdmin && !user.IsSuperuser {
			if err := u.repo.UpdateSuperuser(ctx, user.ID, true); err != nil {
				return fmt.Errorf("ensure superuser %d: %w", user.ID, err)
			}
			if u.log != nil {
				u.log.Info("migrated legacy admin → is_superuser=true",
					slog.Uint64("user_id", user.ID))
			}
		}
		// Display-name backfill — see Create() for the rationale.
		if strings.TrimSpace(user.DisplayName) == "" {
			derived := user.Email
			if at := strings.Index(user.Email, "@"); at > 0 {
				derived = user.Email[:at]
			}
			if err := u.repo.UpdateAccount(ctx, user.ID, AccountPatch{DisplayName: &derived}); err != nil {
				if u.log != nil {
					u.log.Warn("backfill display_name failed",
						slog.Uint64("user_id", user.ID),
						slog.Any("err", err))
				}
				continue
			}
			if u.log != nil {
				u.log.Info("backfilled empty display_name from email local-part",
					slog.Uint64("user_id", user.ID),
					slog.String("display_name", derived))
			}
		}
	}
	return nil
}

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func refreshDigest(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:])
}

func (u *Usecase) issuePair(ctx context.Context, user *model.User, bindingID uint64, prior *auth.Claims) (*TokenPair, error) {
	if u.sessionPolicy == nil {
		return nil, errs.ErrNotWiredYet
	}
	jti := randomID()
	session := model.LoginSession{UserID: user.ID, BindingID: bindingID, RefreshDigest: refreshDigest(jti), ExpiresAt: time.Now().Add(u.signer.RefreshTTL())}
	var previous string
	if prior != nil {
		session.ID = prior.SessionID
		previous = refreshDigest(prior.ID)
	} else {
		session.ID = randomID()
	}
	if err := u.sessionPolicy.Advance(ctx, user, &session, previous); err != nil {
		return nil, err
	}
	expires := min(u.signer.AccessTTL(), time.Until(session.ExpiresAt))
	base := auth.Claims{
		SessionID:     session.ID,
		OIDCBindingID: bindingID,
		UserID:        user.ID,
		Email:         user.Email,
		Role:          user.Role,
		IsSuperuser:   user.IsSuperuser,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   fmt.Sprintf("%d", user.ID),
			ExpiresAt: jwt.NewNumericDate(session.ExpiresAt),
		},
	}
	access, err := u.signer.SignAccess(base)
	if err != nil {
		return nil, fmt.Errorf("sign access: %w", err)
	}
	base.ID = jti
	refresh, err := u.signer.SignRefresh(base)
	if err != nil {
		return nil, fmt.Errorf("sign refresh: %w", err)
	}
	return &TokenPair{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresIn:    int64(expires / time.Second),
		Provider:     session.Provider,
		ProviderID:   session.ProviderID,
		Role:         user.Role,
		UserID:       user.ID,
	}, nil
}

// AuthorizeApproval 对审批重新读取当前账号权限，避免撤权后继续使用旧登录凭证。
func (u *Usecase) AuthorizeApproval(ctx context.Context, userID uint64) error {
	user, err := u.repo.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	if user.Status != "active" || user.Role != "admin" {
		return errs.ErrForbidden
	}
	return nil
}
