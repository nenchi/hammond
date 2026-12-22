package controllers

// OIDC login (Authentik, Keycloak, ...): authorization code + PKCE. Only for users who linked their provider
// account in Settings → Login security (stores the provider's "sub"); no accounts are created, no matching by
// email (a provider user could change their own email). 2FA/passkeys at the provider are the provider's job.
//
// Config (env): OIDC_ISSUER (e.g. https://auth.example.com/application/o/hammond/), OIDC_CLIENT_ID,
// OIDC_CLIENT_SECRET, OIDC_NAME (button label, default "SSO"). Redirect URI to register at the provider:
// https://<host>/api/auth/oidc/callback
//
// ponytail: no OIDC library and no ID token signature check: code, tokens and userinfo come straight from
// the provider's endpoints over TLS (OIDC Core 3.1.3.7), so the email from userinfo is trusted.
// Discovery runs on every login (2 small requests); cache it if logins ever get frequent.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/akhilrex/hammond/common"
	"github.com/akhilrex/hammond/db"
	"github.com/akhilrex/hammond/models"
	"github.com/gin-contrib/location/v2"
	"github.com/gin-gonic/gin"
)

const oidcCookie = "hammond_oidc"
const oidcCookiePath = "/api/auth/oidc"

var oidcHTTP = &http.Client{Timeout: 15 * time.Second}

// OIDCName is the login button label, "" when OIDC is not configured.
func OIDCName() string {
	if os.Getenv("OIDC_ISSUER") == "" || os.Getenv("OIDC_CLIENT_ID") == "" {
		return ""
	}
	if n := os.Getenv("OIDC_NAME"); n != "" {
		return n
	}
	return "SSO"
}

func RegisterOIDCController(router *gin.RouterGroup) {
	router.GET("/auth/oidc/login", oidcLogin)
	router.GET("/auth/oidc/callback", oidcCallback)
}

type oidcEndpoints struct {
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
	Userinfo      string `json:"userinfo_endpoint"`
}

func oidcDiscover() (oidcEndpoints, error) {
	var e oidcEndpoints
	err := oidcGetJSON(strings.TrimSuffix(os.Getenv("OIDC_ISSUER"), "/")+"/.well-known/openid-configuration", "", &e)
	if err == nil && (e.Authorization == "" || e.Token == "" || e.Userinfo == "") {
		err = errors.New("discovery document without authorization/token/userinfo endpoint")
	}
	return e, err
}

func oidcGetJSON(u, bearer string, out interface{}) error {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return oidcDo(req, out)
}

func oidcDo(req *http.Request, out interface{}) error {
	resp, err := oidcHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: HTTP %d", req.Method, req.URL.Path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func oidcRandom() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func oidcRedirectURI(c *gin.Context) string {
	u := location.Get(c) // scheme + host, honours X-Forwarded-Proto/Host from the reverse proxy
	return u.Scheme + "://" + u.Host + oidcCookiePath + "/callback"
}

// back to the login page with a message (shown there)
func oidcFail(c *gin.Context, msg string) {
	c.Redirect(http.StatusFound, "/login?oidcError="+url.QueryEscape(msg))
}

func oidcState(cookie string) (state, verifier, link string) {
	p := strings.Split(cookie+"..", ".")
	return p[0], p[1], p[2]
}

func oidcLogin(c *gin.Context) {
	if OIDCName() == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "OIDC login is not configured"})
		return
	}
	ep, err := oidcDiscover()
	if err != nil {
		oidcFail(c, "login provider unreachable: "+err.Error())
		return
	}
	state, verifier := oidcRandom(), oidcRandom()
	c.SetSameSite(http.SameSiteLaxMode) // the provider's redirect back is a top-level GET: Lax still sends it
	// link=<token from POST /api/me/oidc/link>: link this provider user to the logged-in Hammond user
	c.SetCookie(oidcCookie, state+"."+verifier+"."+c.Query("link"), 600, oidcCookiePath, "", true, true)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {os.Getenv("OIDC_CLIENT_ID")},
		"redirect_uri":          {oidcRedirectURI(c)},
		"scope":                 {"openid profile"},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	c.Redirect(http.StatusFound, ep.Authorization+"?"+q.Encode())
}

func oidcCallback(c *gin.Context) {
	cookie, _ := c.Cookie(oidcCookie)
	c.SetCookie(oidcCookie, "", -1, oidcCookiePath, "", true, true) // one use only
	state, verifier, link := oidcState(cookie)
	if state == "" || verifier == "" || c.Query("state") != state {
		oidcFail(c, "the login took too long or came from somewhere else, please try again")
		return
	}
	if e := c.Query("error"); e != "" {
		oidcFail(c, "login provider: "+e)
		return
	}
	ep, err := oidcDiscover()
	if err != nil {
		oidcFail(c, "login provider unreachable: "+err.Error())
		return
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {c.Query("code")},
		"redirect_uri":  {oidcRedirectURI(c)},
		"client_id":     {os.Getenv("OIDC_CLIENT_ID")},
		"client_secret": {os.Getenv("OIDC_CLIENT_SECRET")},
		"code_verifier": {verifier},
	}
	req, _ := http.NewRequest(http.MethodPost, ep.Token, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := oidcDo(req, &tok); err != nil || tok.AccessToken == "" {
		oidcFail(c, "login provider refused the login code")
		return
	}
	var info struct {
		Sub string `json:"sub"`
	}
	if err := oidcGetJSON(ep.Userinfo, tok.AccessToken, &info); err != nil || info.Sub == "" {
		oidcFail(c, "login provider: no user info")
		return
	}
	if link != "" {
		userID, ok := pendingTake(link, "oidc-link")
		var n int64
		db.DB.Model(&db.User{}).Where("oidc_sub = ? AND id <> ?", info.Sub, userID).Count(&n)
		if !ok || n > 0 {
			oidcFail(c, "linking failed: expired, or this login is already linked to another Hammond user")
			return
		}
		db.DB.Model(&db.User{}).Where("id = ?", userID).Update("oidc_sub", info.Sub)
		c.Redirect(http.StatusFound, "/settings?oidcLinked=1")
		return
	}
	var user db.User
	if db.DB.First(&user, "oidc_sub = ?", info.Sub).Error != nil {
		oidcFail(c, "this login is not linked to a Hammond user: log in with your password, then link it in Settings")
		return
	}
	if user.IsDisabled {
		oidcFail(c, "your user has been disabled by the admin")
		return
	}
	token, refreshToken := common.GenToken(user.ID, user.Role)
	b, _ := json.Marshal(models.LoginResponse{
		Name: user.Name, Email: user.Email, Token: token, RefreshToken: refreshToken, Role: user.RoleDetail().Long,
	})
	// in the fragment: never sent to a server, the login page stores it like a password login and clears it
	c.Redirect(http.StatusFound, "/login#oidc="+url.QueryEscape(string(b)))
}
