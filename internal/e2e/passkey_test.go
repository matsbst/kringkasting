package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/matsbst/kringkasting/internal/clock"
)

var b64 = base64.RawURLEncoding

// softKey is a software passkey device: what Face ID and the iCloud
// Keychain do, with an ECDSA P-256 key in memory and no attestation.
type softKey struct {
	key       *ecdsa.PrivateKey
	id        []byte
	userID    []byte
	signCount uint32
	noUV      bool // omit the UV flag to simulate a presence-only roaming key
}

func newSoftKey(t *testing.T) *softKey {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &softKey{key: key, id: id}
}

type publicKeyOptions struct {
	PublicKey struct {
		Challenge        string `json:"challenge"`
		UserVerification string `json:"userVerification"`
		User             struct {
			ID string `json:"id"`
		} `json:"user"`
		AuthenticatorSelection struct {
			ResidentKey      string `json:"residentKey"`
			UserVerification string `json:"userVerification"`
		} `json:"authenticatorSelection"`
	} `json:"publicKey"`
}

func (k *softKey) clientData(kind, challenge string) []byte {
	data, _ := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return data
}

func (k *softKey) authData(attested bool) []byte {
	rpIDHash := sha256.Sum256([]byte(strings.TrimPrefix(origin, "https://")))
	data := append([]byte{}, rpIDHash[:]...)
	flags := byte(0x01) // user present
	if !k.noUV {
		flags |= 0x04 // user verified
	}
	if attested {
		flags |= 0x40
	}
	data = append(data, flags)
	data = binary.BigEndian.AppendUint32(data, k.signCount)
	if attested {
		data = append(data, make([]byte, 16)...) // AAGUID
		data = binary.BigEndian.AppendUint16(data, uint16(len(k.id)))
		data = append(data, k.id...)
		x, y := k.key.X.FillBytes(make([]byte, 32)), k.key.Y.FillBytes(make([]byte, 32))
		coseKey, _ := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
		data = append(data, coseKey...)
	}
	return data
}

// create answers navigator.credentials.create.
func (k *softKey) create(t *testing.T, options []byte) []byte {
	var o publicKeyOptions
	if err := json.Unmarshal(options, &o); err != nil {
		t.Fatalf("creation options: %v\n%s", err, options)
	}
	k.userID, _ = b64.DecodeString(o.PublicKey.User.ID)
	attestation, _ := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": k.authData(true)})
	body, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(k.id), "rawId": b64.EncodeToString(k.id), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(k.clientData("webauthn.create", o.PublicKey.Challenge)),
			"attestationObject": b64.EncodeToString(attestation),
			"transports":        []string{"internal"},
		},
	})
	return body
}

// get answers navigator.credentials.get.
func (k *softKey) get(t *testing.T, options []byte) []byte {
	var o publicKeyOptions
	if err := json.Unmarshal(options, &o); err != nil {
		t.Fatalf("request options: %v\n%s", err, options)
	}
	k.signCount++
	authData := k.authData(false)
	clientData := k.clientData("webauthn.get", o.PublicKey.Challenge)
	clientHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, k.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(k.id), "rawId": b64.EncodeToString(k.id), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(clientData),
			"authenticatorData": b64.EncodeToString(authData),
			"signature":         b64.EncodeToString(signature),
			"userHandle":        b64.EncodeToString(k.userID),
		},
	})
	return body
}

// ceremony runs begin and finish against /admin/passkey/{kind}, as
// admin.js does; answer turns the options into the device's response.
func ceremony(t *testing.T, app *instance, kind, cookie string, answer func([]byte) []byte) (*http.Response, string) {
	t.Helper()
	return ceremonyFrom(t, app, kind, cookie, "203.0.113.77", answer)
}

func ceremonyFrom(t *testing.T, app *instance, kind, cookie, remote string, answer func([]byte) []byte) (*http.Response, string) {
	t.Helper()
	headers := map[string]string{"Content-Type": "application/json"}
	if cookie != "" {
		headers["Cookie"] = cookie
	}
	begin := app.do(request{method: http.MethodPost, path: "/admin/passkey/" + kind + "/begin", headers: headers,
		body: `{"name":"Testnøkkel"}`, remote: remote})
	options := body(begin)
	if begin.StatusCode != http.StatusOK {
		t.Fatalf("%s begin: %d %s", kind, begin.StatusCode, options)
	}
	ceremonyCookie, _, _ := strings.Cut(begin.Header.Get("Set-Cookie"), ";")
	finishHeaders := map[string]string{"Content-Type": "application/json", "Cookie": ceremonyCookie}
	if cookie != "" {
		finishHeaders["Cookie"] = cookie + "; " + ceremonyCookie
	}
	finish := app.do(request{method: http.MethodPost, path: "/admin/passkey/" + kind + "/finish", headers: finishHeaders,
		body: string(answer([]byte(options))), remote: remote})
	return finish, ceremonyCookie
}

// Register a passkey while signed in with the token, sign in with it,
// and check what must fail: a replayed or tampered answer, token login
// with ADMIN_PASSKEY_ONLY, and a removed passkey.
func TestAdminPasskeys(t *testing.T) {
	app := start(t, options{env: adminEnv()})
	if strings.Contains(body(app.do(request{path: "/admin"})), "Logg inn med passnøkkel") {
		t.Error("no passkey is registered yet")
	}

	device := newSoftKey(t)
	resp, _ := ceremony(t, app, "register", app.adminCookie(t), func(o []byte) []byte { return device.create(t, o) })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register finish: %d %s", resp.StatusCode, body(resp))
	}
	dashboard := app.admin(t, "/innstillinger")
	if !strings.Contains(dashboard, "Testnøkkel") || !strings.Contains(dashboard, "sist brukt aldri") {
		t.Fatal("the new passkey isn't listed")
	}

	// registering needs a session
	unauthenticated := app.do(request{method: http.MethodPost, path: "/admin/passkey/register/begin",
		headers: map[string]string{"Content-Type": "application/json"}, body: "{}"})
	if unauthenticated.StatusCode != http.StatusUnauthorized {
		t.Errorf("register without a session: %d", unauthenticated.StatusCode)
	}

	if !strings.Contains(body(app.do(request{path: "/admin"})), "Logg inn med passnøkkel") {
		t.Error("the login page must offer the passkey")
	}
	var answer []byte
	resp, ceremonyCookie := ceremony(t, app, "login", "", func(o []byte) []byte { answer = device.get(t, o); return answer })
	session, _, _ := strings.Cut(resp.Header.Get("Set-Cookie"), ";")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(session, "kringkasting_admin=") {
		t.Fatalf("passkey login: %d %q %s", resp.StatusCode, session, body(resp))
	}
	if html := body(app.do(request{path: "/admin/innstillinger", headers: map[string]string{"Cookie": session}})); !strings.Contains(html, "Logg ut") ||
		strings.Contains(html, "sist brukt aldri") {
		t.Error("the passkey session must sign in, and the passkey show its use")
	}

	// a ceremony can be finished once
	replay := app.do(request{method: http.MethodPost, path: "/admin/passkey/login/finish", body: string(answer),
		headers: map[string]string{"Content-Type": "application/json", "Cookie": ceremonyCookie}})
	if replay.StatusCode == http.StatusOK {
		t.Error("a replayed login was accepted")
	}
	// another key's signature isn't the registered passkey's
	impostor := newSoftKey(t)
	impostor.id, impostor.userID = device.id, device.userID
	resp, _ = ceremony(t, app, "login", "", func(o []byte) []byte { return impostor.get(t, o) })
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(resp.Header.Get("Set-Cookie"), "kringkasting_admin=") {
		t.Errorf("a wrong signature: %d %q", resp.StatusCode, resp.Header.Get("Set-Cookie"))
	}

	// ADMIN_PASSKEY_ONLY: token login is off for both wrong and real tokens
	// (identical response, so posting a candidate token cannot verify it).
	app.stop(t)
	env := adminEnv()
	env["ADMIN_PASSKEY_ONLY"] = "true"
	strict := start(t, options{env: env, dbPath: app.dbPath})
	wrong := strict.do(request{method: http.MethodPost, path: "/admin", remote: "203.0.113.78",
		headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, body: url.Values{"token": {"wrong-token"}}.Encode()})
	wrongHTML := body(wrong)
	login := strict.do(request{method: http.MethodPost, path: "/admin", remote: "203.0.113.78",
		headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, body: url.Values{"token": {adminToken}}.Encode()})
	rightHTML := body(login)
	if wrong.StatusCode != http.StatusOK || !strings.Contains(wrongHTML, "Innlogging med token er slått av") || strings.Contains(wrongHTML, "Feil token") {
		t.Fatalf("wrong token login with ADMIN_PASSKEY_ONLY: %d", wrong.StatusCode)
	}
	if login.StatusCode != http.StatusOK || !strings.Contains(rightHTML, "Innlogging med token er slått av") || strings.Contains(rightHTML, "Feil token") {
		t.Fatalf("token login with ADMIN_PASSKEY_ONLY: %d", login.StatusCode)
	}
	if wrongHTML != rightHTML {
		t.Error("ADMIN_PASSKEY_ONLY must return the same response for wrong and real tokens")
	}
	if page := body(strict.do(request{path: "/admin"})); strings.Contains(page, `name="token"`) {
		t.Error("the token field must be gone with ADMIN_PASSKEY_ONLY")
	}
	resp, _ = ceremony(t, strict, "login", "", func(o []byte) []byte { return device.get(t, o) })
	session, _, _ = strings.Cut(resp.Header.Get("Set-Cookie"), ";")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("passkey login with ADMIN_PASSKEY_ONLY: %d %s", resp.StatusCode, body(resp))
	}

	// removing the passkey brings token login back
	html := body(strict.do(request{path: "/admin/innstillinger", headers: map[string]string{"Cookie": session}}))
	id := html[strings.Index(html, `name="passkey" value="`)+len(`name="passkey" value="`):]
	id = id[:strings.Index(id, `"`)]
	strict.do(request{method: http.MethodPost, path: "/admin", body: url.Values{"action": {"passkey-delete"}, "passkey": {id}}.Encode(),
		headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Cookie": session}})
	if page := body(strict.do(request{path: "/admin"})); strings.Contains(page, "Logg inn med passnøkkel") || !strings.Contains(page, `name="token"`) {
		t.Error("with no passkey left, the token must work again")
	}
}

// Without an https address there are no passkeys, and the dashboard says
// why.
func TestAdminPasskeysNeedHTTPS(t *testing.T) {
	env := adminEnv()
	env["APP_ORIGIN"] = "http://192.168.1.20:8000"
	app := start(t, options{env: env})
	if !strings.Contains(app.admin(t, "/innstillinger"), "Passnøkler krever en fast https-adresse") {
		t.Error("the dashboard must explain why passkeys are missing")
	}
	resp := app.do(request{method: http.MethodPost, path: "/admin/passkey/login/begin", body: "{}"})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("passkey routes without https: %d", resp.StatusCode)
	}
}

// Adding or removing a passkey needs a login within the last 10 minutes,
// so a stolen session cookie can't plant a passkey and escalate to a fresh
// session.
func TestAdminPasskeysRequireFreshSession(t *testing.T) {
	app := start(t, options{env: adminEnv()})
	staleCookie := app.adminCookie(t)

	first := newSoftKey(t)
	resp, _ := ceremony(t, app, "register", staleCookie, func(o []byte) []byte { return first.create(t, o) })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial register: %d %s", resp.StatusCode, body(resp))
	}
	html := app.admin(t, "/innstillinger")
	id := html[strings.Index(html, `name="passkey" value="`)+len(`name="passkey" value="`):]
	id = id[:strings.Index(id, `"`)]

	// Start a registration ceremony while the session is still fresh (9 min),
	// then let the session go stale (11 min) before finishing it while the
	// 3-minute ceremony is still unexpired.
	clock.Pin(fixedStart.Add(9 * time.Minute))
	begin := app.do(request{method: http.MethodPost, path: "/admin/passkey/register/begin",
		headers: map[string]string{"Content-Type": "application/json", "Cookie": staleCookie},
		body:    `{"name":"Sen nøkkel"}`, remote: "203.0.113.79"})
	options := body(begin)
	if begin.StatusCode != http.StatusOK {
		t.Fatalf("register begin at 9m: %d %s", begin.StatusCode, options)
	}
	ceremonyCookie, _, _ := strings.Cut(begin.Header.Get("Set-Cookie"), ";")
	second := newSoftKey(t)
	answer := second.create(t, []byte(options))

	clock.Pin(fixedStart.Add(11 * time.Minute))

	// register/finish with a ceremony started earlier must be refused once the session is stale
	finishEarly := app.do(request{method: http.MethodPost, path: "/admin/passkey/register/finish",
		headers: map[string]string{"Content-Type": "application/json", "Cookie": staleCookie + "; " + ceremonyCookie},
		body:    string(answer), remote: "203.0.113.79"})
	if text := body(finishEarly); finishEarly.StatusCode != http.StatusForbidden || !strings.Contains(text, "Logg inn på nytt") {
		t.Errorf("stale register/finish (earlier ceremony): %d %s", finishEarly.StatusCode, text)
	}

	// register/begin with a stale session must be refused
	staleBegin := app.do(request{method: http.MethodPost, path: "/admin/passkey/register/begin",
		headers: map[string]string{"Content-Type": "application/json", "Cookie": staleCookie},
		body:    `{"name":"Angriper"}`, remote: "203.0.113.79"})
	if text := body(staleBegin); staleBegin.StatusCode != http.StatusForbidden || !strings.Contains(text, "Logg inn på nytt") {
		t.Errorf("stale register/begin: %d %s", staleBegin.StatusCode, text)
	}

	// register/finish without a ceremony on a stale session must still fail with 403
	staleFinish := app.do(request{method: http.MethodPost, path: "/admin/passkey/register/finish",
		headers: map[string]string{"Content-Type": "application/json", "Cookie": staleCookie},
		body:    "{}", remote: "203.0.113.79"})
	if text := body(staleFinish); staleFinish.StatusCode != http.StatusForbidden || !strings.Contains(text, "Logg inn på nytt") {
		t.Errorf("stale register/finish: %d %s", staleFinish.StatusCode, text)
	}

	// passkey-delete with a stale session must be refused and leave the passkey intact
	staleDelete := app.do(request{method: http.MethodPost, path: "/admin",
		body:    url.Values{"action": {"passkey-delete"}, "passkey": {id}}.Encode(),
		headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Cookie": staleCookie}})
	notice, _ := url.QueryUnescape(strings.TrimPrefix(staleDelete.Header.Get("Location"), "/admin/innstillinger?m="))
	if staleDelete.StatusCode != http.StatusSeeOther || !strings.Contains(notice, "Logg inn på nytt") {
		t.Errorf("stale passkey-delete: %d %q", staleDelete.StatusCode, notice)
	}
	if app.Store.CountPasskeys() != 1 {
		t.Fatalf("stale passkey-delete or register changed passkey count to %d", app.Store.CountPasskeys())
	}

	// /admin/innstillinger locks the passkey controls for a stale session
	stalePage := body(app.do(request{path: "/admin/innstillinger", headers: map[string]string{"Cookie": staleCookie}}))
	for _, want := range []string{
		"For å legge til eller fjerne passnøkler må du ha logget inn de siste 10 minuttene",
		`<input id="passkey-name" name="name" maxlength="60" placeholder="Navn, f.eks. iPhone" disabled`,
		`name="action" value="passkey-delete"/><input type="hidden" name="passkey" value="` + id + `"/><button type="submit" disabled`,
	} {
		if !strings.Contains(stalePage, want) {
			t.Errorf("stale settings page missing %q", want)
		}
	}

	// Signing in again with the passkey yields a fresh session that can register and delete
	loginResp, _ := ceremony(t, app, "login", "", func(o []byte) []byte { return first.get(t, o) })
	freshCookie, _, _ := strings.Cut(loginResp.Header.Get("Set-Cookie"), ";")
	if loginResp.StatusCode != http.StatusOK || !strings.HasPrefix(freshCookie, "kringkasting_admin=") {
		t.Fatalf("fresh passkey login: %d %q %s", loginResp.StatusCode, freshCookie, body(loginResp))
	}
	freshPage := body(app.do(request{path: "/admin/innstillinger", headers: map[string]string{"Cookie": freshCookie}}))
	if strings.Contains(freshPage, "For å legge til eller fjerne passnøkler") {
		t.Error("fresh session should not show passkey lock banner")
	}

	resp, _ = ceremony(t, app, "register", freshCookie, func(o []byte) []byte { return second.create(t, o) })
	if resp.StatusCode != http.StatusOK || app.Store.CountPasskeys() != 2 {
		t.Fatalf("fresh register: %d %s (count=%d)", resp.StatusCode, body(resp), app.Store.CountPasskeys())
	}

	freshDelete := app.do(request{method: http.MethodPost, path: "/admin",
		body:    url.Values{"action": {"passkey-delete"}, "passkey": {id}}.Encode(),
		headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Cookie": freshCookie}})
	deleteNotice, _ := url.QueryUnescape(strings.TrimPrefix(freshDelete.Header.Get("Location"), "/admin/innstillinger?m="))
	if freshDelete.StatusCode != http.StatusSeeOther || !strings.Contains(deleteNotice, "Passnøkkelen er fjernet") || app.Store.CountPasskeys() != 1 {
		t.Fatalf("fresh passkey-delete: %d %q (count=%d)", freshDelete.StatusCode, deleteNotice, app.Store.CountPasskeys())
	}
}

// Passkey ceremonies require user verification (UV=1) on both registration
// and login, and login/begin is rate limited.
func TestAdminPasskeysRequireUVAndRateLimitBegin(t *testing.T) {
	app := start(t, options{env: adminEnv()})
	adminCookie := app.adminCookie(t)

	// Registration options must require user verification, and a presence-only
	// attestation (UV=0) must be rejected.
	presenceOnly := newSoftKey(t)
	presenceOnly.noUV = true
	resp, _ := ceremony(t, app, "register", adminCookie, func(o []byte) []byte {
		var parsed publicKeyOptions
		if err := json.Unmarshal(o, &parsed); err != nil {
			t.Fatalf("parse creation options: %v", err)
		}
		if parsed.PublicKey.AuthenticatorSelection.ResidentKey != "required" {
			t.Errorf("register residentKey = %q, want required", parsed.PublicKey.AuthenticatorSelection.ResidentKey)
		}
		if parsed.PublicKey.AuthenticatorSelection.UserVerification != "required" {
			t.Errorf("register userVerification = %q, want required", parsed.PublicKey.AuthenticatorSelection.UserVerification)
		}
		return presenceOnly.create(t, o)
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("presence-only registration (UV=0): got %d %s, want 400", resp.StatusCode, body(resp))
	}

	// Register a normal UV-capable passkey.
	device := newSoftKey(t)
	resp, _ = ceremony(t, app, "register", adminCookie, func(o []byte) []byte { return device.create(t, o) })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("UV=1 registration: %d %s", resp.StatusCode, body(resp))
	}

	// Login options must require user verification, and a presence-only
	// assertion (UV=0) from the registered passkey must be rejected.
	device.noUV = true
	resp, _ = ceremony(t, app, "login", "", func(o []byte) []byte {
		var parsed publicKeyOptions
		if err := json.Unmarshal(o, &parsed); err != nil {
			t.Fatalf("parse assertion options: %v", err)
		}
		if parsed.PublicKey.UserVerification != "required" {
			t.Errorf("login userVerification = %q, want required", parsed.PublicKey.UserVerification)
		}
		return device.get(t, o)
	})
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(resp.Header.Get("Set-Cookie"), "kringkasting_admin=") {
		t.Fatalf("presence-only login (UV=0): got %d %q %s, want 401 without session", resp.StatusCode, resp.Header.Get("Set-Cookie"), body(resp))
	}

	// The same passkey with UV=1 succeeds.
	device.noUV = false
	resp, _ = ceremony(t, app, "login", "", func(o []byte) []byte { return device.get(t, o) })
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Set-Cookie"), "kringkasting_admin=") {
		t.Fatalf("UV=1 login: got %d %q %s, want 200 with session", resp.StatusCode, resp.Header.Get("Set-Cookie"), body(resp))
	}

	// Unauthenticated login/begin is rate limited per client (burst 10).
	const floodIP = "203.0.113.88"
	for i := range 10 {
		r := app.do(request{method: http.MethodPost, path: "/admin/passkey/login/begin",
			headers: map[string]string{"Content-Type": "application/json"}, body: "{}", remote: floodIP})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("login/begin %d within burst: got %d %s, want 200", i+1, r.StatusCode, body(r))
		}
	}
	limited := app.do(request{method: http.MethodPost, path: "/admin/passkey/login/begin",
		headers: map[string]string{"Content-Type": "application/json"}, body: "{}", remote: floodIP})
	if limited.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("11th login/begin from %s: got %d %s, want 429", floodIP, limited.StatusCode, body(limited))
	}
	if !strings.Contains(body(limited), "For mange forsøk") {
		t.Errorf("429 response missing Norwegian message: %s", body(limited))
	}
}

// Flooding token login (draining the global adminlogin bucket) or flooding
// /admin/passkey/login/finish with junk requests from multiple IPv4/IPv6
// addresses — or even from the admin's own IP without a ceremony cookie — must
// never lock out a valid passkey login, including under ADMIN_PASSKEY_ONLY=true.
func TestAdminPasskeyLoginNotLockedOutByFloods(t *testing.T) {
	app := start(t, options{env: adminEnv()})
	device := newSoftKey(t)
	resp, _ := ceremony(t, app, "register", app.adminCookie(t), func(o []byte) []byte { return device.create(t, o) })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register finish: %d %s", resp.StatusCode, body(resp))
	}

	// 1) Drain the global adminlogin bucket (burst 20) via wrong token logins
	// from 5 distinct client IPs, and confirm token login is globally limited.
	for i := range 5 {
		ip := fmt.Sprintf("198.51.100.%d", 10+i)
		for range 5 {
			app.do(request{
				method:  http.MethodPost,
				path:    "/admin",
				remote:  ip,
				headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
				body:    url.Values{"token": {"wrong-token"}}.Encode(),
			})
		}
	}
	tokenLimited := body(app.do(request{
		method:  http.MethodPost,
		path:    "/admin",
		remote:  "198.51.100.99",
		headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
		body:    url.Values{"token": {"wrong-token"}}.Encode(),
	}))
	if !strings.Contains(tokenLimited, "For mange forsøk") {
		t.Fatalf("expected global adminlogin bucket to be drained before passkey login, got: %s", tokenLimited)
	}

	// 2) Flood /admin/passkey/login/finish with junk POSTs (no ceremony cookie)
	// from multiple IPv4 and IPv6 addresses, plus 20 junk POSTs from the admin's
	// own IP. None should consume passkeyfinish tokens.
	for i := range 6 {
		ip := fmt.Sprintf("203.0.113.%d", 10+i)
		for range 6 {
			r := app.do(request{method: http.MethodPost, path: "/admin/passkey/login/finish",
				headers: map[string]string{"Content-Type": "application/json"}, body: "{}", remote: ip})
			if r.StatusCode != http.StatusBadRequest {
				t.Fatalf("junk finish from %s: got %d, want 400", ip, r.StatusCode)
			}
		}
	}
	for subnet := range 4 {
		ip := fmt.Sprintf("2001:db8:abcd:%x::1", subnet)
		for range 6 {
			r := app.do(request{method: http.MethodPost, path: "/admin/passkey/login/finish",
				headers: map[string]string{"Content-Type": "application/json"}, body: "{}", remote: ip})
			if r.StatusCode != http.StatusBadRequest {
				t.Fatalf("junk finish from %s: got %d, want 400", ip, r.StatusCode)
			}
		}
	}
	const adminIP = "203.0.113.99"
	for i := range 20 {
		r := app.do(request{method: http.MethodPost, path: "/admin/passkey/login/finish",
			headers: map[string]string{"Content-Type": "application/json"}, body: "{}", remote: adminIP})
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("junk finish %d from admin IP: got %d, want 400", i+1, r.StatusCode)
		}
	}

	// Valid passkey login from that same IP (and a fresh IP) still succeeds even
	// while adminlogin is globally drained and after 20 junk finish POSTs.
	for _, ip := range []string{adminIP, "203.0.113.100"} {
		resp, _ = ceremonyFrom(t, app, "login", "", ip, func(o []byte) []byte { return device.get(t, o) })
		session, _, _ := strings.Cut(resp.Header.Get("Set-Cookie"), ";")
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(session, "kringkasting_admin=") {
			t.Fatalf("passkey login from %s after floods: got %d %q %s, want 200 with session", ip, resp.StatusCode, session, body(resp))
		}
		if html := body(app.do(request{path: "/admin/innstillinger", headers: map[string]string{"Cookie": session}})); !strings.Contains(html, "Logg ut") {
			t.Fatalf("session from %s did not authenticate dashboard", ip)
		}
	}

	// 3) Repeat under ADMIN_PASSKEY_ONLY=true with both junk POSTs and real
	// bad-signature failures from multiple IPv4/IPv6 addresses.
	app.stop(t)
	env := adminEnv()
	env["ADMIN_PASSKEY_ONLY"] = "true"
	strict := start(t, options{env: env, dbPath: app.dbPath})

	impostor := newSoftKey(t)
	impostor.id, impostor.userID = device.id, device.userID
	for _, attackerIP := range []string{"203.0.113.21", "203.0.113.22", "203.0.113.23", "2001:db8:cafe:1::1", "2001:db8:cafe:2::1"} {
		for i := range 5 {
			r, _ := ceremonyFrom(t, strict, "login", "", attackerIP, func(o []byte) []byte { return impostor.get(t, o) })
			if r.StatusCode != http.StatusUnauthorized {
				t.Fatalf("attacker %s bad assertion %d: got %d, want 401", attackerIP, i+1, r.StatusCode)
			}
		}
		r, _ := ceremonyFrom(t, strict, "login", "", attackerIP, func(o []byte) []byte { return impostor.get(t, o) })
		if r.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("attacker %s 6th bad assertion: got %d, want 429", attackerIP, r.StatusCode)
		}
	}
	const strictAdminIP = "203.0.113.101"
	for i := range 20 {
		r := strict.do(request{method: http.MethodPost, path: "/admin/passkey/login/finish",
			headers: map[string]string{"Content-Type": "application/json"}, body: "{}", remote: strictAdminIP})
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("strict junk finish %d from admin IP: got %d, want 400", i+1, r.StatusCode)
		}
	}
	resp, _ = ceremonyFrom(t, strict, "login", "", strictAdminIP, func(o []byte) []byte { return device.get(t, o) })
	session, _, _ := strings.Cut(resp.Header.Get("Set-Cookie"), ";")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(session, "kringkasting_admin=") {
		t.Fatalf("ADMIN_PASSKEY_ONLY login from %s after floods: got %d %q %s, want 200 with session", strictAdminIP, resp.StatusCode, session, body(resp))
	}
	if html := body(strict.do(request{path: "/admin/innstillinger", headers: map[string]string{"Cookie": session}})); !strings.Contains(html, "Logg ut") {
		t.Fatalf("ADMIN_PASSKEY_ONLY session from %s did not authenticate dashboard", strictAdminIP)
	}
}
