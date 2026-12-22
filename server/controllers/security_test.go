package controllers

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/akhilrex/hammond/db"
	"github.com/gin-contrib/location/v2"
	"github.com/gin-gonic/gin"
)

func secRouter(t *testing.T) (*gin.Engine, db.User) {
	t.Helper()
	u := testDB(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(location.Default())
	api := r.Group("/api")
	RegisterAnonController(api)
	RegisterSecurityAnonController(api)
	api.Use(func(c *gin.Context) { c.Set("userId", u.ID) }) // stands in for the JWT middleware
	RegisterSecurityController(api)
	return r, u
}

func post(r *gin.Engine, path string, body interface{}) (int, map[string]interface{}) {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "fuel.test")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestTOTPVector(t *testing.T) { // RFC 6238 appendix B, SHA-1, T = 59 s, last 6 digits of 94287082
	if got := totpAt("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", 59/30); got != "287082" {
		t.Fatalf("totp = %s", got)
	}
}

func TestTOTPLogin(t *testing.T) {
	r, u := secRouter(t)
	if s, _ := post(r, "/api/me/2fa/setup", map[string]string{"password": "wrong"}); s != http.StatusForbidden {
		t.Fatalf("setup without password: %d", s)
	}
	s, setup := post(r, "/api/me/2fa/setup", map[string]string{"password": "secret-pass1"})
	secret, _ := setup["secret"].(string)
	if s != http.StatusOK || secret == "" {
		t.Fatalf("setup: %d %v", s, setup)
	}
	now := time.Now().Unix() / 30
	if s, _ := post(r, "/api/me/2fa/enable", map[string]string{"code": totpAt(secret, now)}); s != http.StatusOK {
		t.Fatalf("enable: %d", s)
	}
	login := map[string]string{"email": u.Email, "password": "secret-pass1"}
	if s, out := post(r, "/api/login", login); s != http.StatusUnauthorized || out["twoFactor"] != true {
		t.Fatalf("password only: %d %v", s, out)
	}
	login["code"] = totpAt(secret, now+1) // the enable code (now) is used up
	if s, out := post(r, "/api/login", login); s != http.StatusOK || out["token"] == nil {
		t.Fatalf("password + code: %d %v", s, out)
	}
	if s, _ := post(r, "/api/login", login); s != http.StatusForbidden {
		t.Fatalf("same code twice: %d", s)
	}
}

func TestPasskey(t *testing.T) {
	r, u := secRouter(t)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	enc := base64.RawURLEncoding.EncodeToString
	credID := enc([]byte("cred-1"))
	cd := func(typ, challenge, origin string) string {
		b, _ := json.Marshal(map[string]string{"type": typ, "challenge": challenge, "origin": origin})
		return enc(b)
	}

	if s, _ := post(r, "/api/me/passkeys/options", map[string]string{}); s != http.StatusForbidden {
		t.Fatalf("add without password: %d", s)
	}
	_, opt := post(r, "/api/me/passkeys/options", map[string]string{"password": "secret-pass1"})
	if opt["rpId"] != "fuel.test" {
		t.Fatalf("options: %v", opt)
	}
	if s, out := post(r, "/api/me/passkeys", map[string]string{"name": "Phone", "id": credID, "publicKey": enc(spki),
		"clientDataJSON": cd("webauthn.create", opt["challenge"].(string), "https://fuel.test")}); s != http.StatusCreated {
		t.Fatalf("add: %d %v", s, out)
	}

	// a browser's login: sign authenticator data + hash of the client data
	assertion := func(flags byte, origin string) map[string]string {
		_, o := post(r, "/api/auth/passkey/options", nil)
		rp := sha256.Sum256([]byte("fuel.test"))
		auth := append(rp[:], flags, 0, 0, 0, 0)
		client := cd("webauthn.get", o["challenge"].(string), origin)
		raw, _ := base64.RawURLEncoding.DecodeString(client)
		ch := sha256.Sum256(raw)
		h := sha256.Sum256(append(append([]byte{}, auth...), ch[:]...))
		sig, _ := ecdsa.SignASN1(rand.Reader, key, h[:])
		return map[string]string{"id": credID, "clientDataJSON": client, "authenticatorData": enc(auth), "signature": enc(sig)}
	}
	good := assertion(0x05, "https://fuel.test")
	if s, out := post(r, "/api/auth/passkey/login", good); s != http.StatusOK || out["email"] != u.Email || out["token"] == nil {
		t.Fatalf("passkey login: %d %v", s, out)
	}
	if s, _ := post(r, "/api/auth/passkey/login", good); s != http.StatusForbidden {
		t.Fatalf("replayed login: %d", s)
	}
	if s, _ := post(r, "/api/auth/passkey/login", assertion(0x01, "https://fuel.test")); s != http.StatusForbidden {
		t.Fatalf("without user verification: %d", s)
	}
	if s, _ := post(r, "/api/auth/passkey/login", assertion(0x05, "https://evil.test")); s != http.StatusForbidden {
		t.Fatalf("other origin: %d", s)
	}
	bad := assertion(0x05, "https://fuel.test")
	bad["signature"] = good["signature"]
	if s, _ := post(r, "/api/auth/passkey/login", bad); s != http.StatusForbidden {
		t.Fatalf("wrong signature: %d", s)
	}
}
