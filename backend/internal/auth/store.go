package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"
)

const sessionDuration = 30 * 24 * time.Hour // 30 days
const mfaChallengeDuration = 5 * time.Minute
const verificationTokenDuration = 48 * time.Hour

type Store struct {
	db *sql.DB
	// For the audit log's IP column, read the way the rate limiters read it.
	trustedProxies []*net.IPNet
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

// SetTrustedProxies configures the proxies whose forwarding headers the audit
// log believes. See clientIP.
func (s *Store) SetTrustedProxies(cidrs []string) {
	s.trustedProxies = parseCIDRs(cidrs)
}

// ---- User CRUD ----

const userColumns = `id, email, role, password_hash, must_change_password, email_verified, totp_enabled, created_at, temp_password_expires_at, device_epoch, auth_version, kek_iterations`

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.Role, &u.PasswordHash, &u.MustChangePassword, &u.EmailVerified, &u.TOTPEnabled, &u.CreatedAt, &u.TempPasswordExpiresAt, &u.DeviceEpoch, &u.AuthVersion, &u.KDFIterations)
	return &u, err
}

func (s *Store) CreateUser(ctx context.Context, email, passwordHash, role string, mustChangePassword bool) (*User, error) {
	return s.CreateUserFull(ctx, email, passwordHash, role, mustChangePassword, true)
}

func (s *Store) CreateUserFull(ctx context.Context, email, passwordHash, role string, mustChangePassword, emailVerified bool) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`INSERT INTO users (email, password_hash, role, must_change_password, email_verified) VALUES (lower($1), $2, $3, $4, $5)
		 RETURNING `+userColumns,
		email, passwordHash, role, mustChangePassword, emailVerified,
	))
	if err != nil {
		return nil, fmt.Errorf("creating user: %w", err)
	}
	return u, nil
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx,
		// Case-insensitive, matching idx_users_email_ci. An exact comparison
		// here would let somebody sign in only with the capitalisation they
		// happened to register with.
		`SELECT `+userColumns+` FROM users WHERE lower(email) = lower($1)`, email,
	))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting user by email: %w", err)
	}
	return u, nil
}

func (s *Store) GetUserByID(ctx context.Context, id int) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE id = $1`, id,
	))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting user by id: %w", err)
	}
	return u, nil
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, email, role, must_change_password, email_verified, totp_enabled, created_at FROM users ORDER BY id`,
	)
	if err != nil {
		return nil, fmt.Errorf("listing users: %w", err)
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Email, &u.Role, &u.MustChangePassword, &u.EmailVerified, &u.TOTPEnabled, &u.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning user: %w", err)
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// UpdatePassword stores the hash of a new auth key. Every password set since
// key separation is one the browser turned into an auth key, so the account is
// version 2 from here on, whatever it was before. See kdf.go.
func (s *Store) UpdatePassword(ctx context.Context, userID int, newHash string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET password_hash = $1, auth_version = 2 WHERE id = $2`,
		newHash, userID,
	)
	return err
}

// ChangePassword stores a new password, and with it the vault key wrapped
// under that password, in one statement — and clears a must-change.
//
// One statement because they belong together. The client once stored the new
// wrap first, in a request of its own, and only then asked for the password
// change; a mistyped current password was refused after the wrap had already
// moved, and the vault no longer opened with the password the account still
// had. An empty encryptedMEK leaves the stored wrap alone: an administrator,
// or an account with no vault yet, has none to re-wrap.
func (s *Store) ChangePassword(ctx context.Context, userID int, newHash, encryptedMEK string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users
		 SET password_hash = $1, auth_version = 2,
		     must_change_password = FALSE, temp_password_expires_at = NULL,
		     encrypted_mek = COALESCE(NULLIF($3, ''), encrypted_mek)
		 WHERE id = $2`,
		newHash, userID, encryptedMEK,
	)
	return err
}

// CredentialState is what an account still lacks of version 2.
type CredentialState struct {
	AuthVersion     int
	HasVault        bool
	HasRecovery     bool
	RecoveryVersion int
}

// NeedsAuth reports whether the account still signs in with its password.
func (c CredentialState) NeedsAuth() bool { return c.AuthVersion < AuthVersionKey }

// NeedsRecovery reports whether the account's recovery key is still one the
// server received in the clear.
func (c CredentialState) NeedsRecovery() bool {
	return c.HasVault && c.HasRecovery && c.RecoveryVersion < 2
}

func (s *Store) GetCredentialState(ctx context.Context, userID int) (CredentialState, error) {
	var c CredentialState
	err := s.db.QueryRowContext(ctx,
		`SELECT auth_version, encrypted_mek IS NOT NULL, recovery_key_hash IS NOT NULL, recovery_version
		   FROM users WHERE id = $1`, userID,
	).Scan(&c.AuthVersion, &c.HasVault, &c.HasRecovery, &c.RecoveryVersion)
	return c, err
}

// Upgrade stores what an account needs for version 2, all of it at once.
// Each argument left empty leaves its column alone. It applies only while the
// account is still at fromAuthVersion, so two tabs migrating together cannot
// both write; the second gets ErrUpgradeRaced.
func (s *Store) Upgrade(ctx context.Context, userID, fromAuthVersion int, authHash, encryptedMEK, recoveryHash, encryptedMEKRecovery string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET
		    password_hash          = COALESCE(NULLIF($3, ''), password_hash),
		    auth_version           = CASE WHEN $3 = '' THEN auth_version ELSE 2 END,
		    encrypted_mek          = COALESCE(NULLIF($4, ''), encrypted_mek),
		    recovery_key_hash      = COALESCE(NULLIF($5, ''), recovery_key_hash),
		    encrypted_mek_recovery = COALESCE(NULLIF($6, ''), encrypted_mek_recovery),
		    recovery_version       = CASE WHEN $5 = '' THEN recovery_version ELSE 2 END
		  WHERE id = $1 AND auth_version = $2`,
		userID, fromAuthVersion, authHash, encryptedMEK, recoveryHash, encryptedMEKRecovery,
	)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrUpgradeRaced
	}
	return nil
}

// ErrUpgradeRaced: the account changed version while the upgrade was prepared.
var ErrUpgradeRaced = errors.New("account was upgraded meanwhile")

// SetTemporaryPassword gives a user a password somebody else chose, which they
// must change at their next sign-in and which stops working at expiresAt.
//
// One statement for all of it, so there is no moment, and no failure, in
// which the password has been replaced and is not yet temporary: the flag used
// to be set separately afterwards, and an error there was only logged. The
// same statement retires the account's trusted devices (see device.go): a
// reset answers "someone else may have this".
// SetTemporaryPassword is the admin reset. It also removes the account's
// passkeys: a reset answers "someone else may know this password", and a
// passkey added by whoever knew it would sign them straight back in. Nothing
// tells the owner's passkeys from theirs, so all go, and the owner adds theirs
// again. Their sessions end with them (sessions.passkey_id cascades).
func (s *Store) SetTemporaryPassword(ctx context.Context, userID int, passwordHash string, expiresAt time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = $2, auth_version = 2, must_change_password = TRUE, temp_password_expires_at = $3,
		        device_epoch = device_epoch + 1 WHERE id = $1`,
		userID, passwordHash, expiresAt,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM passkeys WHERE user_id = $1`, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SetEmailVerified(ctx context.Context, userID int) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET email_verified = TRUE WHERE id = $1`,
		userID,
	)
	return err
}

func (s *Store) SetTOTPEnabled(ctx context.Context, userID int, enabled bool) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET totp_enabled = $1 WHERE id = $2`,
		enabled, userID,
	)
	return err
}

// DeleteUser removes a user with no checks at all.
//
// Nothing that serves a request may call this: it will happily delete the only
// account able to administer the app. Handlers use
// DeleteUserGuardingLastAdmin. This stays for test fixtures, which create and
// tear down admins deliberately.
func (s *Store) DeleteUser(ctx context.Context, userID int) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = $1`, userID)
	return err
}

// ErrLastAdmin says the deletion was refused because it would leave the app
// with nobody able to administer it.
var ErrLastAdmin = fmt.Errorf("cannot delete the last administrator")

// DeleteUserGuardingLastAdmin removes a user unless that would leave no admin.
//
// **There is no way back from a zero-admin app.** A role is fixed when the
// account is created and no endpoint changes one, so an app whose last admin is
// gone has no invitations, no user administration, no audit log and no way to
// promote anybody — it can only be repaired by editing the database by hand.
//
// Counted and deleted under one advisory lock, the way CreateFirstUser guards
// the first account. Row locks cannot do this job: two admins deleting each
// other touch different rows, so nothing makes them wait for one another, and
// both would read two admins, both proceed, and both succeed. The count and the
// delete have to be a single decision.
//
// Deleting a user that is already gone is not an error, matching DeleteUser.
func (s *Store) DeleteUserGuardingLastAdmin(ctx context.Context, userID int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// A different key from CreateFirstUser's: this serialises changes to the
	// admin roster, which is a different question from whether setup has run.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(3)`); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}

	var role string
	err = tx.QueryRowContext(ctx, `SELECT role FROM users WHERE id = $1`, userID).Scan(&role)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading role: %w", err)
	}

	if role == RoleAdmin {
		var admins int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM users WHERE role = $1`, RoleAdmin,
		).Scan(&admins); err != nil {
			return fmt.Errorf("counting admins: %w", err)
		}
		if admins <= 1 {
			return ErrLastAdmin
		}
	}

	if err := redactAuditMetadata(ctx, tx, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = $1`, userID); err != nil {
		return fmt.Errorf("deleting user: %w", err)
	}
	return tx.Commit()
}

// redactAuditMetadata removes from the audit log what still names an account
// once it is gone: its address and its id, wherever an event copied them into
// the metadata. The foreign key nulls audit_log.user_id, but a failed sign-in
// keeps the address that was typed, an invitation the invitee's address, a
// reset its target's. The events stay, so the log still says what happened;
// only who it happened to goes.
//
// Addresses are compared without case: a failed sign-in stores the address as
// it was typed, the account its lower-case form.
func redactAuditMetadata(ctx context.Context, tx *sql.Tx, userID int) error {
	var email string
	if err := tx.QueryRowContext(ctx, `SELECT lower(email) FROM users WHERE id = $1`, userID).Scan(&email); err != nil {
		return fmt.Errorf("reading email: %w", err)
	}
	id := strconv.Itoa(userID)
	_, err := tx.ExecContext(ctx, `
		UPDATE audit_log SET metadata = metadata
			- (CASE WHEN lower(metadata->>'email') = $1 THEN 'email' ELSE '' END)
			- (CASE WHEN lower(metadata->>'invited_email') = $1 THEN 'invited_email' ELSE '' END)
			- (CASE WHEN lower(metadata->>'target_email') = $1 THEN 'target_email' ELSE '' END)
			- (CASE WHEN metadata->>'invited_user_id' = $2 THEN 'invited_user_id' ELSE '' END)
			- (CASE WHEN metadata->>'target_user_id' = $2 THEN 'target_user_id' ELSE '' END)
		WHERE metadata IS NOT NULL
		  AND (lower(metadata->>'email') = $1 OR lower(metadata->>'invited_email') = $1
		    OR lower(metadata->>'target_email') = $1
		    OR metadata->>'invited_user_id' = $2 OR metadata->>'target_user_id' = $2)`,
		email, id)
	if err != nil {
		return fmt.Errorf("redacting audit metadata: %w", err)
	}
	return nil
}

func (s *Store) UserCount(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count)
	return count, err
}

func (s *Store) CreateFirstUser(ctx context.Context, email, passwordHash string) (*User, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(2)`); err != nil {
		return nil, fmt.Errorf("advisory lock: %w", err)
	}

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return nil, fmt.Errorf("counting users: %w", err)
	}
	if count > 0 {
		return nil, ErrSetupAlreadyDone
	}

	u, err := scanUser(tx.QueryRowContext(ctx,
		`INSERT INTO users (email, password_hash, role, must_change_password, email_verified) VALUES (lower($1), $2, $3, FALSE, TRUE)
		 RETURNING `+userColumns,
		email, passwordHash, RoleAdmin,
	))
	if err != nil {
		return nil, fmt.Errorf("creating first user: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return u, nil
}

var ErrSetupAlreadyDone = fmt.Errorf("setup already completed")

// ---- Sessions ----

func hashToken(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

func (s *Store) CreateSession(ctx context.Context, userID int) (*Session, error) {
	return s.createSession(ctx, userID, nil)
}

func (s *Store) createSession(ctx context.Context, userID int, passkeyID *int) (*Session, error) {
	token, err := generateToken()
	if err != nil {
		return nil, fmt.Errorf("generating session token: %w", err)
	}

	sess := &Session{
		Token:     token,
		TokenHash: hashToken(token),
		UserID:    userID,
		PasskeyID: passkeyID,
		ExpiresAt: time.Now().Add(sessionDuration),
	}

	err = s.db.QueryRowContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, expires_at, passkey_id) VALUES ($1, $2, $3, $4)
		 RETURNING created_at`,
		sess.TokenHash, sess.UserID, sess.ExpiresAt, passkeyID,
	).Scan(&sess.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("creating session: %w", err)
	}
	return sess, nil
}

func (s *Store) GetSession(ctx context.Context, token string) (*Session, error) {
	var sess Session
	h := hashToken(token)
	err := s.db.QueryRowContext(ctx,
		`SELECT token_hash, user_id, expires_at, created_at, passkey_id FROM sessions
		 WHERE token_hash = $1 AND expires_at > NOW()`,
		h,
	).Scan(&sess.TokenHash, &sess.UserID, &sess.ExpiresAt, &sess.CreatedAt, &sess.PasskeyID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting session: %w", err)
	}
	return &sess, nil
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = $1`, hashToken(token))
	return err
}

func (s *Store) DeleteUserSessions(ctx context.Context, userID int) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
	return err
}

func (s *Store) DeleteExpiredSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= NOW()`)
	return err
}

func generateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

// ---- Verification Tokens ----

// CreateVerificationToken creates a token for email verification or password reset.
// Returns the raw token (to include in the email link). The hash is stored in DB.
func (s *Store) CreateVerificationToken(ctx context.Context, userID int, purpose string) (string, error) {
	raw, err := generateToken()
	if err != nil {
		return "", fmt.Errorf("generating verification token: %w", err)
	}

	h := hashToken(raw)
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO verification_tokens (user_id, token_hash, purpose, expires_at)
		 VALUES ($1, $2, $3, $4)`,
		userID, h, purpose, time.Now().Add(verificationTokenDuration),
	)
	if err != nil {
		return "", fmt.Errorf("storing verification token: %w", err)
	}

	return raw, nil
}

// ValidateVerificationToken looks up a token by its raw value and purpose.
// Returns the user_id if valid, or 0 if not found / expired.
func (s *Store) ValidateVerificationToken(ctx context.Context, rawToken, purpose string) (int, error) {
	h := hashToken(rawToken)
	var userID int
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id FROM verification_tokens
		 WHERE token_hash = $1 AND purpose = $2 AND expires_at > NOW()`,
		h, purpose,
	).Scan(&userID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("validating verification token: %w", err)
	}
	return userID, nil
}

// DeleteVerificationTokens removes all tokens for a user+purpose.
func (s *Store) DeleteVerificationTokens(ctx context.Context, userID int, purpose string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM verification_tokens WHERE user_id = $1 AND purpose = $2`,
		userID, purpose,
	)
	return err
}

func (s *Store) DeleteExpiredVerificationTokens(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM verification_tokens WHERE expires_at <= NOW()`)
	return err
}

// ---- TOTP Secrets ----

func (s *Store) SaveTOTPSecret(ctx context.Context, userID int, encryptedSecret string) error {
	// A new secret starts its codes over: last_used_step belonged to the old one.
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO totp_secrets (user_id, encrypted_secret) VALUES ($1, $2)
		 ON CONFLICT (user_id) DO UPDATE SET encrypted_secret = $2, last_used_step = NULL`,
		userID, encryptedSecret,
	)
	return err
}

func (s *Store) GetTOTPSecret(ctx context.Context, userID int) (string, error) {
	var encrypted string
	err := s.db.QueryRowContext(ctx,
		`SELECT encrypted_secret FROM totp_secrets WHERE user_id = $1`,
		userID,
	).Scan(&encrypted)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("getting TOTP secret: %w", err)
	}
	return encrypted, nil
}

func (s *Store) DeleteTOTPSecret(ctx context.Context, userID int) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM totp_secrets WHERE user_id = $1`, userID)
	return err
}

// RemoveSecondFactor turns an account's 2FA off and removes everything that
// belongs to it, together: the secret, the recovery codes, pending sign-in
// challenges, every session and every trusted device.
func (s *Store) RemoveSecondFactor(ctx context.Context, userID int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	for _, q := range []string{
		`UPDATE users SET totp_enabled = FALSE, device_epoch = device_epoch + 1 WHERE id = $1`,
		`DELETE FROM totp_secrets WHERE user_id = $1`,
		`DELETE FROM recovery_codes WHERE user_id = $1`,
		`DELETE FROM mfa_challenges WHERE user_id = $1`,
		// A passkey signs in without a code, so it is a second factor too,
		// and one somebody else may have added.
		`DELETE FROM passkeys WHERE user_id = $1`,
		`DELETE FROM sessions WHERE user_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, userID); err != nil {
			return fmt.Errorf("removing second factor: %w", err)
		}
	}
	return tx.Commit()
}

// ForgetDevices retires every trusted-device cookie of an account. See
// device.go.
func (s *Store) ForgetDevices(ctx context.Context, userID int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET device_epoch = device_epoch + 1 WHERE id = $1`, userID)
	return err
}

// ClaimTOTPStep records that a code from this time step has been used, and
// reports false when one from it or a later step already was — the code has
// been spent. See validateTOTPCode.
func (s *Store) ClaimTOTPStep(ctx context.Context, userID int, step int64) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE totp_secrets SET last_used_step = $2
		  WHERE user_id = $1 AND (last_used_step IS NULL OR last_used_step < $2)`,
		userID, step,
	)
	if err != nil {
		return false, fmt.Errorf("claiming TOTP step: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ---- Recovery Codes ----

func (s *Store) SaveRecoveryCodes(ctx context.Context, userID int, codeHashes []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// Delete existing codes
	if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("deleting old codes: %w", err)
	}

	for _, h := range codeHashes {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO recovery_codes (user_id, code_hash) VALUES ($1, $2)`,
			userID, h,
		); err != nil {
			return fmt.Errorf("inserting recovery code: %w", err)
		}
	}

	return tx.Commit()
}

func (s *Store) GetRecoveryCodes(ctx context.Context, userID int) ([]RecoveryCode, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, user_id, code_hash, used FROM recovery_codes WHERE user_id = $1`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("getting recovery codes: %w", err)
	}
	defer rows.Close()

	var codes []RecoveryCode
	for rows.Next() {
		var c RecoveryCode
		if err := rows.Scan(&c.ID, &c.UserID, &c.CodeHash, &c.Used); err != nil {
			return nil, fmt.Errorf("scanning recovery code: %w", err)
		}
		codes = append(codes, c)
	}
	return codes, rows.Err()
}

// ClaimRecoveryCode spends a recovery code, and reports whether this call was
// the one that spent it. A code two requests both found unused is claimed by
// one of them only.
func (s *Store) ClaimRecoveryCode(ctx context.Context, codeID int) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE recovery_codes SET used = TRUE WHERE id = $1 AND NOT used`,
		codeID,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) DeleteRecoveryCodes(ctx context.Context, userID int) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id = $1`, userID)
	return err
}

// ---- MFA Challenges ----

// CreateMFAChallenge creates a short-lived token that bridges the password step and TOTP step.
// Returns the raw token.
func (s *Store) CreateMFAChallenge(ctx context.Context, userID int) (string, error) {
	raw, err := generateToken()
	if err != nil {
		return "", fmt.Errorf("generating MFA challenge: %w", err)
	}

	h := hashToken(raw)
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO mfa_challenges (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		h, userID, time.Now().Add(mfaChallengeDuration),
	)
	if err != nil {
		return "", fmt.Errorf("storing MFA challenge: %w", err)
	}

	return raw, nil
}

// ValidateMFAChallenge validates and consumes a MFA challenge.
// Returns the user_id if valid, 0 if not found/expired.
func (s *Store) ValidateMFAChallenge(ctx context.Context, rawToken string) (int, error) {
	h := hashToken(rawToken)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	var userID int
	err = tx.QueryRowContext(ctx,
		`SELECT user_id FROM mfa_challenges WHERE token_hash = $1 AND expires_at > NOW()`,
		h,
	).Scan(&userID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("validating MFA challenge: %w", err)
	}

	// Delete the challenge (single-use)
	if _, err := tx.ExecContext(ctx, `DELETE FROM mfa_challenges WHERE token_hash = $1`, h); err != nil {
		return 0, fmt.Errorf("deleting MFA challenge: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}

	return userID, nil
}

func (s *Store) DeleteExpiredMFAChallenges(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM mfa_challenges WHERE expires_at <= NOW()`)
	return err
}

// ---- App Settings ----

func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM app_settings WHERE key = $1`, key,
	).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("getting setting %s: %w", key, err)
	}
	return value, nil
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO app_settings (key, value) VALUES ($1, $2)
		 ON CONFLICT (key) DO UPDATE SET value = $2`,
		key, value,
	)
	return err
}

func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM app_settings WHERE key = $1`, key)
	return err
}

// ---- Audit Log ----

type AuditLogEntry struct {
	ID        int64           `json:"id"`
	UserID    *int            `json:"user_id"`
	UserEmail *string         `json:"user_email"`
	Event     string          `json:"event"`
	IPAddress string          `json:"ip_address"`
	UserAgent string          `json:"user_agent"`
	Metadata  json.RawMessage `json:"metadata"`
	CreatedAt time.Time       `json:"created_at"`
}

func (s *Store) ListAuditLogs(ctx context.Context, limit, offset int, eventFilter string, userIDFilter *int) ([]AuditLogEntry, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	// Build WHERE clauses
	where := ""
	args := []any{}
	argIdx := 1

	if eventFilter != "" {
		where += fmt.Sprintf(" AND a.event = $%d", argIdx)
		args = append(args, eventFilter)
		argIdx++
	}
	if userIDFilter != nil {
		where += fmt.Sprintf(" AND a.user_id = $%d", argIdx)
		args = append(args, *userIDFilter)
		argIdx++
	}

	// Count total
	countQuery := `SELECT COUNT(*) FROM audit_log a WHERE TRUE` + where
	var total int
	if err := s.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting audit logs: %w", err)
	}

	// Fetch entries
	query := fmt.Sprintf(
		`SELECT a.id, a.user_id, u.email, a.event, COALESCE(a.ip_address,''), COALESCE(a.user_agent,''), COALESCE(a.metadata, 'null'::jsonb), a.created_at
		 FROM audit_log a
		 LEFT JOIN users u ON u.id = a.user_id
		 WHERE TRUE%s
		 ORDER BY a.id DESC
		 LIMIT $%d OFFSET $%d`,
		where, argIdx, argIdx+1,
	)
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing audit logs: %w", err)
	}
	defer rows.Close()

	var entries []AuditLogEntry
	for rows.Next() {
		var e AuditLogEntry
		if err := rows.Scan(&e.ID, &e.UserID, &e.UserEmail, &e.Event, &e.IPAddress, &e.UserAgent, &e.Metadata, &e.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("scanning audit log: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating audit logs: %w", err)
	}

	return entries, total, nil
}
