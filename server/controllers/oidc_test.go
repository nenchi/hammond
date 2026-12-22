package controllers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/akhilrex/hammond/db"
	"github.com/akhilrex/hammond/models"
	"github.com/gin-contrib/location/v2"
	"github.com/gin-gonic/gin"
)

// fake provider: discovery, token (checks code, secret and PKCE presence), userinfo with the given sub
func fakeOIDC(t *testing.T, sub string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/o/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"authorization_endpoint": srv.URL + "/authorize",
				"token_endpoint": srv.URL + "/token", "userinfo_endpoint": srv.URL + "/userinfo"})
		case "/token":
			r.ParseForm()
			if r.Form.Get("code") != "good-code" || r.Form.Get("client_secret") != "s3cret" || r.Form.Get("code_verifier") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"access_token": "at"})
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer at" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"sub": sub, "email": "anyone@example.com"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testDB(t *testing.T) db.User {
	t.Helper()
	t.Setenv("CONFIG", t.TempDir())
	var err error
	if db.DB, err = db.Init(); err != nil {
		t.Fatal(err)
	}
	db.Migrate()
	u := db.User{Email: "nenad@example.com", Name: "n", Role: db.ADMIN}
	u.SetPassword("secret-pass1")
	db.DB.Create(&u)
	return u
}

func oidcSetup(t *testing.T, sub string) (*gin.Engine, db.User) {
	t.Helper()
	u := testDB(t)
	t.Setenv("OIDC_ISSUER", fakeOIDC(t, sub).URL+"/o/")
	t.Setenv("OIDC_CLIENT_ID", "hammond")
	t.Setenv("OIDC_CLIENT_SECRET", "s3cret")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(location.Default())
	RegisterOIDCController(r.Group("/api"))
	return r, u
}

// login → provider → callback; returns where the callback sends the browser
func oidcRun(t *testing.T, r *gin.Engine, link, code string, forgeState bool) string {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/auth/oidc/login?link="+link, nil))
	auth, _ := url.Parse(w.Header().Get("Location"))
	q := auth.Query()
	if w.Code != http.StatusFound || q.Get("client_id") != "hammond" || q.Get("code_challenge_method") != "S256" ||
		!strings.HasSuffix(q.Get("redirect_uri"), "/api/auth/oidc/callback") {
		t.Fatalf("login redirect: %d %s", w.Code, auth)
	}
	state := q.Get("state")
	if forgeState {
		state = "someone-elses-state"
	}
	req := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/callback?code="+code+"&state="+url.QueryEscape(state), nil)
	for _, ck := range w.Result().Cookies() {
		req.AddCookie(ck)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Header().Get("Location")
}

func TestOIDCLogin(t *testing.T) {
	r, u := oidcSetup(t, "ak-sub-1")
	if loc := oidcRun(t, r, "", "good-code", false); !strings.HasPrefix(loc, "/login?oidcError=") {
		t.Fatalf("not linked yet → %s", loc) // no matching by email
	}
	if loc := oidcRun(t, r, "made-up-link", "good-code", false); !strings.HasPrefix(loc, "/login?oidcError=") {
		t.Fatalf("unknown link token → %s", loc)
	}
	if loc := oidcRun(t, r, pendingPut("oidc-link", u.ID), "good-code", false); loc != "/settings?oidcLinked=1" {
		t.Fatalf("link → %s", loc)
	}
	loc := oidcRun(t, r, "", "good-code", false)
	if !strings.HasPrefix(loc, "/login#oidc=") {
		t.Fatalf("good login → %s", loc)
	}
	raw, _ := url.QueryUnescape(strings.TrimPrefix(loc, "/login#oidc="))
	var got models.LoginResponse
	if json.Unmarshal([]byte(raw), &got) != nil || got.Token == "" || got.RefreshToken == "" || got.Email != "nenad@example.com" {
		t.Fatalf("login response: %s", raw)
	}

	other := db.User{Email: "other@example.com", Name: "o", Role: db.USER}
	db.DB.Create(&other)
	for name, run := range map[string]func() string{
		"forged state":            func() string { return oidcRun(t, r, "", "good-code", true) },
		"bad code":                func() string { return oidcRun(t, r, "", "stolen-code", false) },
		"sub already linked else": func() string { return oidcRun(t, r, pendingPut("oidc-link", other.ID), "good-code", false) },
	} {
		if loc := run(); !strings.HasPrefix(loc, "/login?oidcError=") {
			t.Errorf("%s → %s", name, loc)
		}
	}
}

func TestOIDCEmptySub(t *testing.T) {
	r, _ := oidcSetup(t, "")
	db.DB.Model(&db.User{}).Where("1 = 1").Update("oidc_sub", "") // an empty sub must never match an unlinked user
	if loc := oidcRun(t, r, "", "good-code", false); !strings.HasPrefix(loc, "/login?oidcError=") {
		t.Errorf("empty sub → %s", loc)
	}
}

func TestOIDCOff(t *testing.T) {
	t.Setenv("OIDC_ISSUER", "")
	r := gin.New()
	RegisterOIDCController(r.Group("/api"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/auth/oidc/login", nil))
	if w.Code != http.StatusNotFound || OIDCName() != "" {
		t.Fatalf("OIDC off: %d %q", w.Code, OIDCName())
	}
}
