//go:build integration

package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-chi/chi/v5"
	"github.com/pquerna/otp/totp"
)

// softKey is a passkey held in memory: enough of an authenticator to make and
// use one, so the ceremonies can be tested end to end without a browser.
type softKey struct {
	t      *testing.T
	priv   *ecdsa.PrivateKey
	id     []byte
	handle []byte // the user handle the passkey was made for
	rpID   string
	origin string
	count  uint32
}

var b64 = base64.RawURLEncoding

func newSoftKey(t *testing.T) *softKey {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	rand.Read(id)
	return &softKey{t: t, priv: priv, id: id, rpID: "localhost", origin: "http://localhost:3000"}
}

// authData builds authenticator data: user present, user verified, and the
// new credential when creating one.
func (k *softKey) authData(create bool) []byte {
	rp := sha256.Sum256([]byte(k.rpID))
	flags := byte(0x01 | 0x04)
	if create {
		flags |= 0x40
	}
	var buf bytes.Buffer
	buf.Write(rp[:])
	buf.WriteByte(flags)
	binary.Write(&buf, binary.BigEndian, k.count)
	if create {
		buf.Write(make([]byte, 16)) // AAGUID
		binary.Write(&buf, binary.BigEndian, uint16(len(k.id)))
		buf.Write(k.id)
		pub, err := cbor.Marshal(map[int]any{
			1: 2, 3: -7, -1: 1,
			-2: k.priv.PublicKey.X.FillBytes(make([]byte, 32)),
			-3: k.priv.PublicKey.Y.FillBytes(make([]byte, 32)),
		})
		if err != nil {
			k.t.Fatal(err)
		}
		buf.Write(pub)
	}
	return buf.Bytes()
}

func (k *softKey) clientData(kind, challenge string) []byte {
	b, _ := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": k.origin})
	return b
}

// options pulls the challenge and user handle out of a ceremony's options.
func options(t *testing.T, body []byte) (token, challenge string, userHandle []byte) {
	t.Helper()
	var c struct {
		Token   string `json:"token"`
		Options struct {
			PublicKey struct {
				Challenge string `json:"challenge"`
				User      struct {
					ID string `json:"id"`
				} `json:"user"`
			} `json:"publicKey"`
		} `json:"options"`
	}
	if err := json.Unmarshal(body, &c); err != nil {
		t.Fatalf("ceremony options: %v (%s)", err, body)
	}
	if c.Options.PublicKey.User.ID != "" {
		userHandle, _ = b64.DecodeString(c.Options.PublicKey.User.ID)
	}
	return c.Token, c.Options.PublicKey.Challenge, userHandle
}

// create answers a registration ceremony.
func (k *softKey) create(challenge string, handle []byte) json.RawMessage {
	k.handle = handle
	att, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": k.authData(true)})
	if err != nil {
		k.t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(k.id), "rawId": b64.EncodeToString(k.id), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(k.clientData("webauthn.create", challenge)),
			"attestationObject": b64.EncodeToString(att),
			"transports":        []string{"internal"},
		},
		"clientExtensionResults": map[string]any{"prf": map[string]any{"enabled": true}},
	})
	return b
}

// get answers a sign-in or unlock ceremony. tamper spoils the signature.
func (k *softKey) get(challenge string, tamper bool) json.RawMessage {
	k.count++
	ad := k.authData(false)
	cd := k.clientData("webauthn.get", challenge)
	h := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, k.priv, digest[:])
	if err != nil {
		k.t.Fatal(err)
	}
	if tamper {
		sig[len(sig)-1] ^= 0xff
	}
	b, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(k.id), "rawId": b64.EncodeToString(k.id), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(cd),
			"authenticatorData": b64.EncodeToString(ad),
			"signature":         b64.EncodeToString(sig),
			"userHandle":        b64.EncodeToString(k.handle),
		},
		"clientExtensionResults": map[string]any{"prf": map[string]any{}},
	})
	return b
}

// passkeyApp is the auth routes the passkey flows touch, wired as server.go
// wires them.
type passkeyApp struct {
	t     *testing.T
	srv   *httptest.Server
	store *Store
	deps  *HandlerDeps
}

func newPasskeyApp(t *testing.T) *passkeyApp {
	truncateTables(t)
	store := NewStore(testDB)
	limiter := NewLoginRateLimiter(1000, time.Minute)
	wa, err := NewWebAuthn("http://localhost:3000")
	if err != nil {
		t.Fatal(err)
	}
	deps := testDeps()
	for _, l := range []**LoginRateLimiter{&deps.LoginLimiter, &deps.LoginAccountLimiter, &deps.SetupLimiter,
		&deps.VerifyEmailLimiter, &deps.Verify2FALimiter, &deps.LoginEmailLimiter, &deps.Verify2FAUserLimiter,
		&deps.PasswordCheckLimiter, &deps.DeviceLimiter, &deps.PreloginLimiter} {
		*l = limiter
	}
	deps.Store, deps.WebAuthn = store, wa
	r := chi.NewRouter()
	r.Get("/auth/needs-setup", HandleNeedsSetup(deps))
	r.With(RequirePasskeys(deps)).Post("/auth/passkeys/login/begin", HandlePasskeyLoginBegin(deps))
	r.With(RequirePasskeys(deps)).Post("/auth/passkeys/login/finish", HandlePasskeyLoginFinish(deps))
	r.Group(func(r chi.Router) {
		r.Use(RequireAuth(store))
		r.Get("/auth/me", HandleMe)
		r.Post("/auth/settings/allow-passkeys", HandleAdminAllowPasskeys(deps))
		r.Delete("/auth/passkeys/{id}", HandleDeletePasskey(deps))
		r.Group(func(r chi.Router) {
			r.Use(RequirePasskeys(deps))
			r.Get("/auth/passkeys", HandleListPasskeys(deps))
			r.Post("/auth/passkeys/register/begin", HandlePasskeyRegisterBegin(deps))
			r.Post("/auth/passkeys/register/finish", HandlePasskeyRegisterFinish(deps))
			r.Post("/auth/passkeys/unlock/begin", HandlePasskeyUnlockBegin(deps))
			r.Post("/auth/passkeys/unlock/finish", HandlePasskeyUnlockFinish(deps))
			r.Put("/auth/passkeys/{id}/vault-key", HandlePasskeyVaultKey(deps))
		})
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &passkeyApp{t: t, srv: srv, store: store, deps: deps}
}

// signedIn makes an account and a password session for it.
func (a *passkeyApp) signedIn(email, role string) (*User, string) {
	a.t.Helper()
	ctx := context.Background()
	u, err := a.store.CreateUser(ctx, email, mustHash("password1"), role, false)
	if err != nil {
		a.t.Fatal(err)
	}
	sess, err := a.store.CreateSession(ctx, u.ID)
	if err != nil {
		a.t.Fatal(err)
	}
	return u, sess.Token
}

func (a *passkeyApp) do(method, path, cookie string, body any) (int, []byte, *http.Response) {
	a.t.Helper()
	var rd *bytes.Reader
	if body == nil {
		rd = bytes.NewReader(nil)
	} else {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.srv.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "session", Value: cookie})
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	var out bytes.Buffer
	out.ReadFrom(res.Body)
	return res.StatusCode, out.Bytes(), res
}

func (a *passkeyApp) want(status int, method, path, cookie string, body any) []byte {
	a.t.Helper()
	got, out, _ := a.do(method, path, cookie, body)
	if got != status {
		a.t.Fatalf("%s %s = %d, want %d: %s", method, path, got, status, out)
	}
	return out
}

// enrol adds a passkey for the session's account and returns its id.
func (a *passkeyApp) enrol(cookie string, key *softKey) int {
	a.t.Helper()
	token, challenge, handle := options(a.t, a.want(200, "POST", "/auth/passkeys/register/begin", cookie, map[string]string{"auth_key": "password1"}))
	out := a.want(201, "POST", "/auth/passkeys/register/finish", cookie, map[string]any{
		"token": token, "name": "  Test phone  ", "credential": key.create(challenge, handle),
	})
	var p Passkey
	json.Unmarshal(out, &p)
	if p.Name != "Test phone" || p.Unlocks {
		a.t.Fatalf("new passkey = %+v, want named and not yet unlocking", p)
	}
	return p.ID
}

// signIn runs a passkey sign-in and returns the new session's cookie.
func (a *passkeyApp) signIn(key *softKey) (string, passkeyLoginResponse) {
	a.t.Helper()
	token, challenge, _ := options(a.t, a.want(200, "POST", "/auth/passkeys/login/begin", "", nil))
	_, out, res := a.do("POST", "/auth/passkeys/login/finish", "", map[string]any{"token": token, "credential": key.get(challenge, false)})
	if res.StatusCode != 200 {
		a.t.Fatalf("passkey sign-in = %d: %s", res.StatusCode, out)
	}
	var body passkeyLoginResponse
	json.Unmarshal(out, &body)
	for _, c := range res.Cookies() {
		if c.Name == "session" {
			return c.Value, body
		}
	}
	a.t.Fatal("passkey sign-in set no session cookie")
	return "", body
}

func TestPasskeysAreInvisibleUntilAllowed(t *testing.T) {
	a := newPasskeyApp(t)
	_, cookie := a.signedIn("anna@example.com", RoleUser)

	var setup map[string]bool
	json.Unmarshal(a.want(200, "GET", "/auth/needs-setup", "", nil), &setup)
	if setup["passkeys"] {
		t.Error("needs-setup offers passkeys before an admin allowed them")
	}
	a.want(404, "POST", "/auth/passkeys/login/begin", "", nil)
	a.want(404, "GET", "/auth/passkeys", cookie, nil)
	a.want(404, "POST", "/auth/passkeys/register/begin", cookie, map[string]string{"auth_key": "password1"})
}

func TestOnlyAnAdminAllowsPasskeys(t *testing.T) {
	a := newPasskeyApp(t)
	_, user := a.signedIn("anna@example.com", RoleUser)
	a.want(403, "POST", "/auth/settings/allow-passkeys", user, map[string]bool{"allow": true})

	_, admin := a.signedIn("admin@example.com", RoleAdmin)
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})

	var setup map[string]bool
	json.Unmarshal(a.want(200, "GET", "/auth/needs-setup", "", nil), &setup)
	if !setup["passkeys"] {
		t.Error("needs-setup does not offer passkeys once allowed")
	}
}

func TestPasskeyEnrolSignInAndUnlock(t *testing.T) {
	a := newPasskeyApp(t)
	_, admin := a.signedIn("admin@example.com", RoleAdmin)
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})
	anna, cookie := a.signedIn("anna@example.com", RoleUser)
	key := newSoftKey(t)

	// Adding one asks for the password.
	a.want(401, "POST", "/auth/passkeys/register/begin", cookie, map[string]string{"auth_key": "wrong-one"})
	id := a.enrol(cookie, key)

	// It signs in, and the session knows it came from a passkey.
	session, login := a.signIn(key)
	if login.User.ID != anna.ID || !login.User.PasskeySession {
		t.Fatalf("signed in as %+v, want anna by passkey", login.User)
	}
	if login.EncryptedMEKPRF != nil {
		t.Error("a passkey with no vault key handed one back")
	}
	var me meResponse
	json.Unmarshal(a.want(200, "GET", "/auth/me", session, nil), &me)
	if !me.PasskeySession {
		t.Error("/auth/me does not report the passkey session")
	}
	json.Unmarshal(a.want(200, "GET", "/auth/me", cookie, nil), &me)
	if me.PasskeySession {
		t.Error("/auth/me reports a password session as a passkey one")
	}

	// Storing the wrap makes it a passkey that opens the vault.
	a.want(400, "PUT", "/auth/passkeys/"+strconv.Itoa(id)+"/vault-key", cookie, map[string]string{})
	a.want(200, "PUT", "/auth/passkeys/"+strconv.Itoa(id)+"/vault-key", cookie, map[string]string{"encrypted_mek_prf": "wrapped"})
	var list []Passkey
	json.Unmarshal(a.want(200, "GET", "/auth/passkeys", cookie, nil), &list)
	if len(list) != 1 || !list[0].Unlocks || list[0].LastUsedAt == nil {
		t.Fatalf("passkeys = %+v, want one that unlocks and has been used", list)
	}

	_, login = a.signIn(key)
	if login.EncryptedMEKPRF == nil || *login.EncryptedMEKPRF != "wrapped" {
		t.Errorf("sign-in vault key = %v, want the stored wrap", login.EncryptedMEKPRF)
	}

	// Unlocking from a session: the wrap comes back after the passkey answers.
	token, challenge, _ := options(t, a.want(200, "POST", "/auth/passkeys/unlock/begin", cookie, nil))
	var unlocked passkeyUnlockResponse
	json.Unmarshal(a.want(200, "POST", "/auth/passkeys/unlock/finish", cookie, map[string]any{
		"token": token, "credential": key.get(challenge, false),
	}), &unlocked)
	if unlocked.PasskeyID != id || unlocked.EncryptedMEKPRF == nil {
		t.Errorf("unlock = %+v, want passkey %d with its wrap", unlocked, id)
	}
}

func TestPasskeySignInRefusesForgeryAndReplay(t *testing.T) {
	a := newPasskeyApp(t)
	_, admin := a.signedIn("admin@example.com", RoleAdmin)
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})
	_, cookie := a.signedIn("anna@example.com", RoleUser)
	key := newSoftKey(t)
	a.enrol(cookie, key)

	token, challenge, _ := options(t, a.want(200, "POST", "/auth/passkeys/login/begin", "", nil))
	a.want(401, "POST", "/auth/passkeys/login/finish", "", map[string]any{"token": token, "credential": key.get(challenge, true)})

	// The challenge went with the failed attempt; a good answer to it is too late.
	a.want(400, "POST", "/auth/passkeys/login/finish", "", map[string]any{"token": token, "credential": key.get(challenge, false)})

	// A passkey nobody enrolled.
	stranger := newSoftKey(t)
	stranger.handle = []byte("nobody")
	token, challenge, _ = options(t, a.want(200, "POST", "/auth/passkeys/login/begin", "", nil))
	a.want(401, "POST", "/auth/passkeys/login/finish", "", map[string]any{"token": token, "credential": stranger.get(challenge, false)})

	// A registration challenge is not a sign-in challenge.
	token, challenge, _ = options(t, a.want(200, "POST", "/auth/passkeys/register/begin", cookie, map[string]string{"auth_key": "password1"}))
	a.want(400, "POST", "/auth/passkeys/login/finish", "", map[string]any{"token": token, "credential": key.get(challenge, false)})
}

func TestRemovingAPasskeyEndsItsSessions(t *testing.T) {
	a := newPasskeyApp(t)
	_, admin := a.signedIn("admin@example.com", RoleAdmin)
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})
	_, cookie := a.signedIn("anna@example.com", RoleUser)
	key := newSoftKey(t)
	id := a.enrol(cookie, key)
	session, _ := a.signIn(key)

	// Somebody else cannot remove it, nor give it a vault key.
	_, ben := a.signedIn("ben@example.com", RoleUser)
	a.want(404, "DELETE", "/auth/passkeys/"+strconv.Itoa(id), ben, nil)
	a.want(404, "PUT", "/auth/passkeys/"+strconv.Itoa(id)+"/vault-key", ben, map[string]string{"encrypted_mek_prf": "x"})

	a.want(200, "DELETE", "/auth/passkeys/"+strconv.Itoa(id), cookie, nil)
	a.want(401, "GET", "/auth/me", session, nil)
	a.want(200, "GET", "/auth/me", cookie, nil)
}

func TestTurningPasskeysOffKeepsThem(t *testing.T) {
	a := newPasskeyApp(t)
	_, admin := a.signedIn("admin@example.com", RoleAdmin)
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})
	_, cookie := a.signedIn("anna@example.com", RoleUser)
	key := newSoftKey(t)
	id := a.enrol(cookie, key)

	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": false})
	a.want(404, "POST", "/auth/passkeys/login/begin", "", nil)

	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})
	a.signIn(key)

	// Off again: removing one still works, so nobody is stuck with it.
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": false})
	a.want(200, "DELETE", "/auth/passkeys/"+strconv.Itoa(id), cookie, nil)
}

func TestRenewKeys_NoPasskeyKeepsTheOldVaultKey(t *testing.T) {
	// Renewal replaces the MEK. A passkey's wrap still holds the old one, and
	// would hand it to whoever opens the vault with that passkey.
	deps := loginDeps(t)
	u, hh, at, token := renewalAccount(t, deps)
	var pk int
	if err := testDB.QueryRow(`INSERT INTO passkeys (user_id, credential_id, credential, name, encrypted_mek_prf)
	                           VALUES ($1, '\x01', '{}', 'Phone', 'old-mek-prf') RETURNING id`, u.ID).Scan(&pk); err != nil {
		t.Fatal(err)
	}

	if w := renewAs(t, deps, u, token, renewBody(`[{"id":`+strconv.Itoa(hh)+`,"wrapped_key":"new-hk"}]`, at)); w.Code != http.StatusOK {
		t.Fatalf("renew = %d %s", w.Code, w.Body.String())
	}
	var wrap sql.NullString
	var still int
	testDB.QueryRow(`SELECT encrypted_mek_prf FROM passkeys WHERE id = $1`, pk).Scan(&wrap)
	testDB.QueryRow(`SELECT count(*) FROM passkeys WHERE id = $1`, pk).Scan(&still)
	if wrap.Valid {
		t.Errorf("after renewal the passkey still wraps %q", wrap.String)
	}
	if still != 1 {
		t.Error("renewal removed the passkey; it should only lose its vault key")
	}
}

func TestRequireEnrolment_APasskeySessionIsNotHeld(t *testing.T) {
	// A passkey sign-in is two factors already; the instance's 2FA rule
	// asks nothing more of it. A password session of the same account is
	// still held.
	deps := loginDeps(t)
	deps.EncryptionKey = make([]byte, 32)
	store := deps.Store
	ctx := context.Background()
	store.SetSetting(ctx, "require_2fa", "true")
	father, _ := store.GetUserByEmail(ctx, "father@example.ch")
	var pk int
	if err := testDB.QueryRow(`INSERT INTO passkeys (user_id, credential_id, credential, name)
	                           VALUES ($1, '\x02', '{}', 'Phone') RETURNING id`, father.ID).Scan(&pk); err != nil {
		t.Fatal(err)
	}
	withPasskey, err := store.createSession(ctx, father.ID, &pk)
	if err != nil {
		t.Fatal(err)
	}
	withPassword, _ := store.CreateSession(ctx, father.ID)

	r := chi.NewRouter()
	r.Route("/api", func(r chi.Router) {
		r.Use(RequireAuth(store), RequireEnrolment(deps))
		r.Get("/vault", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	})
	call := func(token string) int {
		req := httptest.NewRequest("GET", "/api/vault", nil)
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if got := call(withPasskey.Token); got != http.StatusOK {
		t.Errorf("passkey session: GET /api/vault = %d, want 200", got)
	}
	if got := call(withPassword.Token); got != http.StatusForbidden {
		t.Errorf("password session: GET /api/vault = %d, want 403", got)
	}
}

// withTOTP turns on an authenticator for u and returns a function giving the
// current code. The app's key is set so the code can be checked.
func (a *passkeyApp) withTOTP(u *User) func() string {
	a.t.Helper()
	a.deps.EncryptionKey = make([]byte, 32)
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "nafin", AccountName: u.Email})
	if err != nil {
		a.t.Fatal(err)
	}
	enc, err := Encrypt([]byte(key.Secret()), a.deps.EncryptionKey)
	if err != nil {
		a.t.Fatal(err)
	}
	ctx := context.Background()
	if err := a.store.SaveTOTPSecret(ctx, u.ID, enc); err != nil {
		a.t.Fatal(err)
	}
	if err := a.store.SetTOTPEnabled(ctx, u.ID, true); err != nil {
		a.t.Fatal(err)
	}
	return func() string {
		code, _ := totp.GenerateCode(key.Secret(), time.Now())
		return code
	}
}

func TestAddingAPasskeyAsksForTheCodeWhere2FAIsOn(t *testing.T) {
	// A passkey signs in without a code. Where 2FA is on, a session and the
	// password alone must not be enough to add one: that is what turning 2FA
	// off is refused for.
	a := newPasskeyApp(t)
	_, admin := a.signedIn("admin@example.com", RoleAdmin)
	anna, cookie := a.signedIn("anna@example.com", RoleUser)
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})
	code := a.withTOTP(anna)

	a.want(400, "POST", "/auth/passkeys/register/begin", cookie, map[string]string{"auth_key": "password1"})
	a.want(401, "POST", "/auth/passkeys/register/begin", cookie, map[string]string{"auth_key": "password1", "code": "000000"})
	token, challenge, handle := options(t, a.want(200, "POST", "/auth/passkeys/register/begin", cookie,
		map[string]string{"auth_key": "password1", "code": code()}))
	a.want(201, "POST", "/auth/passkeys/register/finish", cookie, map[string]any{
		"token": token, "name": "Phone", "credential": newSoftKey(t).create(challenge, handle),
	})
}

func TestAResetOrRemoving2FATakesThePasskeysWithIt(t *testing.T) {
	// Whoever knew the password may have added a passkey of their own. A
	// reset, or an admin removing the second factor, must not leave it.
	for _, c := range []struct {
		name string
		do   func(s *Store, uid int) error
	}{
		{"admin reset", func(s *Store, uid int) error {
			return s.SetTemporaryPassword(context.Background(), uid, mustHash("temp"), time.Now().Add(time.Hour))
		}},
		{"admin removes 2FA", func(s *Store, uid int) error { return s.RemoveSecondFactor(context.Background(), uid) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newPasskeyApp(t)
			_, admin := a.signedIn("admin@example.com", RoleAdmin)
			anna, cookie := a.signedIn("anna@example.com", RoleUser)
			a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})
			key := newSoftKey(t)
			a.enrol(cookie, key)
			passkeySession, _ := a.signIn(key)

			if err := c.do(a.store, anna.ID); err != nil {
				t.Fatal(err)
			}
			var left int
			testDB.QueryRow(`SELECT count(*) FROM passkeys WHERE user_id = $1`, anna.ID).Scan(&left)
			if left != 0 {
				t.Errorf("%d passkeys left after %s", left, c.name)
			}
			a.want(401, "GET", "/auth/me", passkeySession, nil)
			token, challenge, _ := options(t, a.want(200, "POST", "/auth/passkeys/login/begin", "", nil))
			if _, out, res := a.do("POST", "/auth/passkeys/login/finish", "", map[string]any{"token": token, "credential": key.get(challenge, false)}); res.StatusCode != 401 {
				t.Errorf("passkey sign-in after %s = %d %s, want 401", c.name, res.StatusCode, out)
			}
		})
	}
}

func TestThePasskeyLimitHoldsWhenCeremoniesOverlap(t *testing.T) {
	// Begun while under the limit, finished after it was reached.
	a := newPasskeyApp(t)
	_, admin := a.signedIn("admin@example.com", RoleAdmin)
	anna, cookie := a.signedIn("anna@example.com", RoleUser)
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})

	type ceremony struct {
		token, challenge string
		handle           []byte
	}
	var begun []ceremony
	for i := 0; i < maxPasskeysPerUser+2; i++ {
		token, challenge, handle := options(t, a.want(200, "POST", "/auth/passkeys/register/begin", cookie, map[string]string{"auth_key": "password1"}))
		begun = append(begun, ceremony{token, challenge, handle})
	}
	refused := 0
	for _, c := range begun {
		_, _, res := a.do("POST", "/auth/passkeys/register/finish", cookie, map[string]any{
			"token": c.token, "name": "Key", "credential": newSoftKey(t).create(c.challenge, c.handle),
		})
		if res.StatusCode == 409 {
			refused++
		}
	}
	var n int
	testDB.QueryRow(`SELECT count(*) FROM passkeys WHERE user_id = $1`, anna.ID).Scan(&n)
	if n != maxPasskeysPerUser || refused != 2 {
		t.Errorf("stored %d passkeys (%d refused), want %d and 2", n, refused, maxPasskeysPerUser)
	}
}

func TestAPaddedPasskeyIsNotStored(t *testing.T) {
	// The request may be a megabyte; what is kept of a passkey may not.
	a := newPasskeyApp(t)
	_, admin := a.signedIn("admin@example.com", RoleAdmin)
	anna, cookie := a.signedIn("anna@example.com", RoleUser)
	a.want(200, "POST", "/auth/settings/allow-passkeys", admin, map[string]bool{"allow": true})

	key := newSoftKey(t)
	token, challenge, handle := options(t, a.want(200, "POST", "/auth/passkeys/register/begin", cookie, map[string]string{"auth_key": "password1"}))
	var cred map[string]any
	json.Unmarshal(key.create(challenge, handle), &cred)
	var cd map[string]any
	json.Unmarshal(key.clientData("webauthn.create", challenge), &cd)
	cd["padding"] = strings.Repeat("A", 200_000)
	padded, _ := json.Marshal(cd)
	cred["response"].(map[string]any)["clientDataJSON"] = b64.EncodeToString(padded)

	a.want(400, "POST", "/auth/passkeys/register/finish", cookie, map[string]any{"token": token, "name": "Big", "credential": cred})
	var n int
	testDB.QueryRow(`SELECT count(*) FROM passkeys WHERE user_id = $1`, anna.ID).Scan(&n)
	if n != 0 {
		t.Errorf("a padded passkey was stored")
	}

	id := a.enrol(cookie, newSoftKey(t))
	a.want(400, "PUT", "/auth/passkeys/"+strconv.Itoa(id)+"/vault-key", cookie, map[string]string{"encrypted_mek_prf": strings.Repeat("A", 10_000)})
	a.want(200, "PUT", "/auth/passkeys/"+strconv.Itoa(id)+"/vault-key", cookie, map[string]string{"encrypted_mek_prf": strings.Repeat("A", 80)})
}
