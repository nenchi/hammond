package controllers

// Login security: authenticator app (TOTP, RFC 6238), passkeys (WebAuthn) and linking an OIDC user.
//
// ponytail: stdlib only. Passkeys use the browser's getPublicKey() (SubjectPublicKeyInfo DER), so there is
// no CBOR/COSE parsing and no attestation check (not needed: adding one needs the logged-in user's
// password). Logging in checks challenge, origin, RP ID hash, user presence + verification and the signature.
// Pending challenges/link tokens live in memory (5 min): a restart only cancels a login in progress.

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/akhilrex/hammond/common"
	"github.com/akhilrex/hammond/db"
	"github.com/akhilrex/hammond/models"
	"github.com/gin-contrib/location/v2"
	"github.com/gin-gonic/gin"
)

// anonymous: passkey login
func RegisterSecurityAnonController(router *gin.RouterGroup) {
	router.POST("/auth/passkey/options", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"challenge": pendingPut("passkey-login", ""), "rpId": rpID(c)})
	})
	router.POST("/auth/passkey/login", passkeyLogin)
}

// logged in: Settings → Login security
func RegisterSecurityController(router *gin.RouterGroup) {
	router.GET("/me/security", func(c *gin.Context) {
		u := meUser(c)
		var keys []db.Passkey
		db.DB.Where("user_id = ?", u.ID).Order("created_at").Find(&keys)
		c.JSON(http.StatusOK, gin.H{"totpEnabled": u.TotpEnabled, "oidcName": OIDCName(), "oidcLinked": u.OidcSub != "",
			"passkeys": keys})
	})
	router.POST("/me/2fa/setup", withPassword(func(c *gin.Context, u db.User, _ map[string]string) {
		if u.TotpEnabled {
			secFail(c, "2FA is already on")
			return
		}
		key := make([]byte, 20)
		rand.Read(key)
		secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(key)
		db.DB.Model(&u).Update("totp_secret", secret)
		issuer := "Hammond (" + rpID(c) + ")"
		c.JSON(http.StatusOK, gin.H{"secret": secret, "uri": "otpauth://totp/" + url.PathEscape(issuer+":"+u.Email) + "?" +
			url.Values{"secret": {secret}, "issuer": {issuer}}.Encode()})
	}))
	router.POST("/me/2fa/enable", func(c *gin.Context) {
		var req struct {
			Code string `json:"code"`
		}
		c.ShouldBindJSON(&req)
		u := meUser(c)
		if u.TotpEnabled || u.TotpSecret == "" || !totpCheck(&u, req.Code) {
			secFail(c, "wrong code: check the time on your phone and try the next code")
			return
		}
		db.DB.Model(&u).Update("totp_enabled", true)
		c.JSON(http.StatusOK, gin.H{"totpEnabled": true})
	})
	router.POST("/me/2fa/disable", withPassword(func(c *gin.Context, u db.User, _ map[string]string) {
		db.DB.Model(&u).Updates(map[string]interface{}{"totp_enabled": false, "totp_secret": ""})
		c.JSON(http.StatusOK, gin.H{"totpEnabled": false})
	}))

	router.POST("/me/passkeys/options", withPassword(func(c *gin.Context, u db.User, _ map[string]string) {
		var keys []db.Passkey
		db.DB.Where("user_id = ? AND rp_id = ?", u.ID, rpID(c)).Find(&keys)
		exclude := []string{}
		for _, k := range keys {
			exclude = append(exclude, k.CredID)
		}
		c.JSON(http.StatusOK, gin.H{"challenge": pendingPut("passkey-add", u.ID), "rpId": rpID(c), "exclude": exclude,
			"user": gin.H{"id": base64.RawURLEncoding.EncodeToString([]byte(u.ID)), "name": u.Email, "displayName": u.Name}})
	}))
	router.POST("/me/passkeys", passkeyAdd)
	router.DELETE("/me/passkeys/:id", func(c *gin.Context) {
		if db.DB.Where("id = ? AND user_id = ?", c.Param("id"), c.MustGet("userId")).Delete(&db.Passkey{}).RowsAffected == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		c.JSON(http.StatusNoContent, gin.H{})
	})

	// link: the browser then goes to /api/auth/oidc/login?link=<token> (a page load carries no JWT)
	router.POST("/me/oidc/link", withPassword(func(c *gin.Context, u db.User, _ map[string]string) {
		if OIDCName() == "" {
			secFail(c, "OIDC login is not configured")
			return
		}
		c.JSON(http.StatusOK, gin.H{"url": oidcCookiePath + "/login?link=" + pendingPut("oidc-link", u.ID)})
	}))
	router.DELETE("/me/oidc", func(c *gin.Context) {
		db.DB.Model(&db.User{}).Where("id = ?", c.MustGet("userId")).Update("oidc_sub", "")
		c.JSON(http.StatusNoContent, gin.H{})
	})
}

func meUser(c *gin.Context) db.User {
	var u db.User
	db.DB.First(&u, "id = ?", c.MustGet("userId"))
	return u
}

func secFail(c *gin.Context, msg string) {
	c.JSON(http.StatusUnprocessableEntity, gin.H{"errors": gin.H{"security": msg}})
}

// changes to login security need the password (a stolen session alone is not enough)
func withPassword(h func(*gin.Context, db.User, map[string]string)) gin.HandlerFunc {
	return func(c *gin.Context) {
		var body map[string]string
		c.ShouldBindJSON(&body)
		u := meUser(c)
		if u.ID == "" || u.CheckPassword(body["password"]) != nil {
			c.JSON(http.StatusForbidden, gin.H{"errors": gin.H{"security": "wrong password"}})
			return
		}
		h(c, u, body)
	}
}

// --- pending challenges and link tokens (one use, 5 minutes) ---

type pendingEntry struct {
	kind, userID string
	exp          time.Time
}

var pending = struct {
	sync.Mutex
	m map[string]pendingEntry
}{m: map[string]pendingEntry{}}

func pendingPut(kind, userID string) string {
	key := oidcRandom()
	pending.Lock()
	defer pending.Unlock()
	for k, e := range pending.m {
		if time.Now().After(e.exp) {
			delete(pending.m, k)
		}
	}
	pending.m[key] = pendingEntry{kind, userID, time.Now().Add(5 * time.Minute)}
	return key
}

func pendingTake(key, kind string) (userID string, ok bool) {
	pending.Lock()
	defer pending.Unlock()
	e, found := pending.m[key]
	delete(pending.m, key)
	return e.userID, found && e.kind == kind && time.Now().Before(e.exp)
}

// --- TOTP ---

func totpAt(secret string, step int64) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil {
		return ""
	}
	msg := make([]byte, 8)
	binary.BigEndian.PutUint64(msg, uint64(step))
	m := hmac.New(sha1.New, key)
	m.Write(msg)
	h := m.Sum(nil)
	o := h[len(h)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[o:o+4])&0x7fffffff)%1000000)
}

var totpFails = struct {
	sync.Mutex
	m map[string][]time.Time
}{m: map[string][]time.Time{}}

// totpCheck: current code ±30 s, each code once, at most 5 wrong codes per user in 5 minutes
func totpCheck(u *db.User, code string) bool {
	totpFails.Lock()
	defer totpFails.Unlock()
	recent := []time.Time{}
	for _, t := range totpFails.m[u.ID] {
		if time.Since(t) < 5*time.Minute {
			recent = append(recent, t)
		}
	}
	totpFails.m[u.ID] = recent
	code = strings.ReplaceAll(code, " ", "")
	if len(recent) >= 5 || len(code) != 6 {
		totpFails.m[u.ID] = append(recent, time.Now())
		return false
	}
	now := time.Now().Unix() / 30
	for step := now - 1; step <= now+1; step++ {
		if step > u.TotpLastStep && hmac.Equal([]byte(code), []byte(totpAt(u.TotpSecret, step))) {
			u.TotpLastStep = step
			db.DB.Model(&db.User{}).Where("id = ?", u.ID).Update("totp_last_step", step)
			return true
		}
	}
	totpFails.m[u.ID] = append(recent, time.Now())
	return false
}

// --- passkeys ---

// rpID: the host the browser uses (fuel.example.com), from X-Forwarded-Host behind a proxy
func rpID(c *gin.Context) string {
	h := location.Get(c).Host
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return h
}

func b64(s string) []byte {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return nil
	}
	return b
}

// checkClientData: the browser's signed-over JSON is for this ceremony, our challenge and our address
func checkClientData(c *gin.Context, raw []byte, typ, kind string) (userID string, err error) {
	var cd struct{ Type, Challenge, Origin string }
	if json.Unmarshal(raw, &cd) != nil || cd.Type != typ {
		return "", errors.New("invalid passkey response")
	}
	userID, ok := pendingTake(cd.Challenge, kind)
	if !ok {
		return "", errors.New("the passkey request expired, please try again")
	}
	u := location.Get(c)
	if cd.Origin != u.Scheme+"://"+u.Host {
		return "", errors.New("passkey response from another address")
	}
	return userID, nil
}

func passkeyAdd(c *gin.Context) {
	var req struct{ Name, ID, ClientDataJSON, PublicKey string }
	c.ShouldBindJSON(&req)
	userID, err := checkClientData(c, b64(req.ClientDataJSON), "webauthn.create", "passkey-add")
	if err == nil && userID != c.MustGet("userId") {
		err = errors.New("invalid passkey response")
	}
	pub := b64(req.PublicKey)
	if err == nil {
		if _, perr := x509.ParsePKIXPublicKey(pub); perr != nil || len(b64(req.ID)) == 0 {
			err = errors.New("this browser did not give the passkey's public key; try another browser")
		}
	}
	if err != nil {
		secFail(c, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 60 {
		name = "Passkey"
	}
	k := db.Passkey{UserID: userID, Name: name, RPID: rpID(c), CredID: req.ID, PublicKey: pub}
	if err := db.DB.Create(&k).Error; err != nil {
		secFail(c, "this passkey is already added")
		return
	}
	c.JSON(http.StatusCreated, k)
}

func passkeyLogin(c *gin.Context) {
	var req struct{ ID, ClientDataJSON, AuthenticatorData, Signature string }
	c.ShouldBindJSON(&req)
	fail := func(msg string) {
		c.JSON(http.StatusForbidden, gin.H{"errors": gin.H{"login": msg}})
	}
	clientData, authData := b64(req.ClientDataJSON), b64(req.AuthenticatorData)
	if _, err := checkClientData(c, clientData, "webauthn.get", "passkey-login"); err != nil {
		fail(err.Error())
		return
	}
	var k db.Passkey
	if req.ID == "" || db.DB.First(&k, "cred_id = ? AND rp_id = ?", req.ID, rpID(c)).Error != nil {
		fail("unknown passkey: add it in Settings first (each address needs its own)")
		return
	}
	rpHash := sha256.Sum256([]byte(k.RPID))
	// authenticator data: RP ID hash (32), flags (1: 0x01 user present, 0x04 user verified), sign count (4)
	if len(authData) < 37 || !hmac.Equal(authData[:32], rpHash[:]) || authData[32]&0x05 != 0x05 {
		fail("the passkey did not verify you (PIN, fingerprint or face needed)")
		return
	}
	cdHash := sha256.Sum256(clientData)
	if !verifySig(k.PublicKey, append(append([]byte{}, authData...), cdHash[:]...), b64(req.Signature)) {
		fail("invalid passkey signature")
		return
	}
	count := binary.BigEndian.Uint32(authData[33:37])
	if count != 0 && count <= k.SignCount { // synced passkeys always send 0
		fail("this passkey may have been copied; remove it in Settings")
		return
	}
	var u db.User
	if db.DB.First(&u, "id = ?", k.UserID).Error != nil || u.IsDisabled {
		fail("your user has been disabled by the admin")
		return
	}
	now := time.Now()
	db.DB.Model(&k).Updates(map[string]interface{}{"sign_count": count, "last_used_at": &now})
	token, refreshToken := common.GenToken(u.ID, u.Role)
	c.JSON(http.StatusOK, models.LoginResponse{Name: u.Name, Email: u.Email, Token: token, RefreshToken: refreshToken,
		Role: u.RoleDetail().Long})
}

func verifySig(spki, data, sig []byte) bool {
	pub, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		return false
	}
	h := sha256.Sum256(data)
	switch p := pub.(type) {
	case *ecdsa.PublicKey: // ES256
		return ecdsa.VerifyASN1(p, h[:], sig)
	case *rsa.PublicKey: // RS256
		return rsa.VerifyPKCS1v15(p, crypto.SHA256, h[:], sig) == nil
	case ed25519.PublicKey: // EdDSA
		return ed25519.Verify(p, data, sig)
	}
	return false
}
