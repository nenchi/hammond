package service

import (
	"archive/zip"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/akhilrex/hammond/db"
	"github.com/akhilrex/hammond/models"
)

const testVin = "WBA00000000000001"

func bmwMsg(level, odo float64) []byte {
	return []byte(fmt.Sprintf(`{"vin":%q,"data":{%q:{"value":%v,"timestamp":"2026-12-01T10:00:00Z"},%q:{"value":%v,"unit":null}}}`,
		testVin, bmwFuelLevel, level, bmwMileage, odo))
}

// stream messages → stored values → a level jump that stops rising → one detection
func TestCarDetection(t *testing.T) {
	setupDB(t)
	carPending = map[string]*carJump{}
	u, v := mkUserVehicle(t, "", 50)
	a := db.CarAccount{UserID: u.ID, Provider: "bmw", MinIncrease: 10, Links: map[string]string{}}
	db.DB.Create(&a)

	bmwMessage(a.ID, bmwMsg(20, 1000)) // not linked yet: only the VIN is offered
	db.DB.First(&a, "id = ?", a.ID)
	db.DB.First(&v, "id = ?", v.ID)
	if len(a.Vins) != 1 || a.Vins[0] != testVin || v.CarLevel != nil {
		t.Fatalf("unlinked VIN offered, nothing stored: %v %v", a.Vins, v.CarLevel)
	}
	if _, err := UpdateCarAccount(u.ID, a.ID, models.UpdateCarAccountRequest{Links: map[string]string{testVin: v.ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateCarAccount(u.ID, a.ID, models.UpdateCarAccountRequest{Links: map[string]string{testVin: "someone-elses"}}); err == nil {
		t.Fatal("linking a vehicle the user can't access must fail")
	}

	bmwMessage(a.ID, bmwMsg(20, 1000))
	bmwMessage(a.ID, bmwMsg(25, 1010)) // +5: noise
	bmwMessage(a.ID, bmwMsg(60, 1012)) // jump
	bmwMessage(a.ID, bmwMsg(97, 1012)) // still filling
	carSettled(time.Now())             // not settled yet
	var n int64
	if db.DB.Model(&db.FillupDetection{}).Count(&n); n != 0 {
		t.Fatal("no detection while the level still rises")
	}
	carSettled(time.Now().Add(carSettle))
	var ds []db.FillupDetection
	db.DB.Find(&ds)
	if len(ds) != 1 {
		t.Fatalf("one detection: %d", len(ds))
	}
	d := ds[0]
	if d.Source != "BMW CarData" || d.OdoReading != 1012 || *d.LevelBefore != 25 || *d.LevelAfter != 97 || *d.OdoAtBefore != 1010 ||
		!d.IsTankFull || d.FuelQuantity < 35 || d.FuelQuantity > 37 {
		t.Fatalf("detection: %+v", d)
	}
	db.DB.First(&v, "id = ?", v.ID)
	if *v.CarLevel != 97 || *v.CarOdo != 1012 {
		t.Fatalf("stored: %v %v", *v.CarLevel, *v.CarOdo)
	}
	if o, _ := CurrentOdometer(u.ID, &v); !o.Configured || o.Value != 1012 || o.Entity != "car" {
		t.Fatalf("odometer for the fill-up form from the car: %+v", o)
	}

	// electric: battery %, not the (absent) fuel level
	v.FuelType = db.ELECTRIC
	db.DB.Save(&v)
	bmwMessage(a.ID, []byte(fmt.Sprintf(`{"vin":%q,"data":{%q:{"value":"30"}}}`, testVin, bmwBattery)))
	if db.DB.First(&v, "id = ?", v.ID); *v.CarLevel != 30 {
		t.Fatalf("battery level stored: %v", *v.CarLevel)
	}
}

func TestVwDataset(t *testing.T) {
	fuel, soc, odo, at := vwDataset([]vwPoint{
		{Field: "fuel_level_current_level", Value: "63"},
		{Field: "mileage.value", Value: "450"}, // another distance
		{Field: "mileage.value", Value: "116803"},
		{Field: "car_captured_time", Value: "2026-05-29T22:59:27Z"},
	})
	if fuel == nil || *fuel != 63 || soc != nil || odo == nil || *odo != 116803 || at.Format(time.RFC3339) != "2026-05-29T22:59:27Z" {
		t.Fatalf("%v %v %v %v", fuel, soc, odo, at)
	}
}

func zipJSON(t *testing.T, v interface{}) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("data.json")
	json.NewEncoder(w).Encode(v)
	zw.Close()
	return buf.Bytes()
}

// a fake identity.vwgroup.io + portal, as the HA integration sees the real one
func fakeVw(t *testing.T) *httptest.Server {
	const vin = "WVWZZZ1KZAW000001"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		authed := func() bool {
			c, err := r.Cookie("access_token")
			return err == nil && c.Value == "tok"
		}
		switch {
		case r.URL.Path == "/oidc/v1/authorize":
			if !strings.HasSuffix(r.FormValue("redirect_uri"), "/login") {
				t.Errorf("redirect_uri %q", r.FormValue("redirect_uri"))
			}
			http.Redirect(w, r, "/signin-service/v1/signin/x?relayState=rs", http.StatusFound)
		case r.URL.Path == "/signin-service/v1/signin/x":
			fmt.Fprint(w, `<html><form method="post" action="/signin-service/v1/x/login/identifier">
				<input type="hidden" name="_csrf" value="c1"/><input type="hidden" name="relayState" value="rs"/>
				<input type="hidden" name="hmac" value="h1"/><input type="email" name="email"/></form></html>`)
		case r.URL.Path == "/signin-service/v1/x/login/identifier":
			if r.FormValue("hmac") != "h1" || r.FormValue("_csrf") != "c1" || r.FormValue("email") != "me@example.com" {
				fmt.Fprint(w, `<script>window._IDK = { templateModel: {"error": "unknown account"} }</script>`)
				return
			}
			http.Redirect(w, r, "/signin-service/v1/x/login/authenticate?relayState=rs&email=me", http.StatusSeeOther)
		case r.URL.Path == "/signin-service/v1/x/login/authenticate" && r.Method == "GET":
			fmt.Fprint(w, `<script>window._IDK = { templateModel: {"hmac":"h2","relayState":"rs","emailPasswordForm":{"email":"me"}}, csrf_token: 'c2' };</script>`)
		case r.URL.Path == "/signin-service/v1/x/login/authenticate":
			if r.URL.RawQuery != "" || r.FormValue("hmac") != "h2" || r.FormValue("_csrf") != "c2" {
				w.WriteHeader(400)
				return
			}
			if r.FormValue("password") != "secret" {
				fmt.Fprint(w, `<script>window._IDK = { templateModel: {"error": {"text": "wrong password"}}, csrf_token: 'c3' };</script>`)
				return
			}
			http.Redirect(w, r, "/oidc/callback", http.StatusFound)
		case r.URL.Path == "/oidc/callback":
			http.Redirect(w, r, srv.URL+"/login?code=abc", http.StatusFound)
		case r.URL.Path == "/login":
			http.Redirect(w, r, "/services/callbacklogin?code=abc", http.StatusMovedPermanently)
		case r.URL.Path == "/services/callbacklogin":
			http.SetCookie(w, &http.Cookie{Name: "access_token", Value: "tok", Path: "/"})
			http.Redirect(w, r, "/missing-cms-page.html", http.StatusFound)
		case !authed():
			w.WriteHeader(401)
		case r.URL.Path == "/proxy_api/consent/me/vehicles":
			fmt.Fprintf(w, `{"vehicles":[{"vehicle":{"vin":%q}}]}`, vin)
		case r.URL.Path == "/proxy_api/euda-apim/datarequest/vehicles/"+vin+"/metadata/partial":
			fmt.Fprint(w, `{"Identifier":"id1"}`)
		case r.URL.Path == "/proxy_api/euda-apim/datadelivery/vehicles/"+vin+"/id1/list" && r.Header.Get("type") == "partial":
			fmt.Fprint(w, `[{"name":"b_no_content_found.zip","createdOn":"2026-12-01T10:15:00Z"},{"name":"a.zip","createdOn":"2026-12-01T10:00:00Z"},{"name":"old.zip","createdOn":"2026-12-01T09:45:00Z"}]`)
		case r.URL.Path == "/proxy_api/euda-apim/datadelivery/vehicles/"+vin+"/id1/download" && r.Header.Get("filename") == "a.zip":
			w.Write(zipJSON(t, map[string]interface{}{"vin": vin, "Data": []map[string]string{
				{"key": "k1", "dataFieldName": "fuel_level_current_level", "value": "41"},
				{"key": "k2", "dataFieldName": "mileage", "value": "54321"},
			}}))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	for _, k := range []string{"CARS_VW_IDENTITY", "CARS_VW_PORTAL", "CARS_VW_LEGACY"} {
		t.Setenv(k, srv.URL)
	}
	return srv
}

func TestVwConnectAndPoll(t *testing.T) {
	setupDB(t)
	srv := fakeVw(t)
	defer srv.Close()
	u, v := mkUserVehicle(t, "", 50)

	if _, err := VwConnect(u.ID, "skoda", "me@example.com", "wrong", 15, 10); err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Fatalf("wrong password: %v", err)
	}
	a, err := VwConnect(u.ID, "skoda", "me@example.com", "secret", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Vins) != 1 || a.PollMinutes != 15 || a.MinIncrease != 10 {
		t.Fatalf("account: %+v", a)
	}
	if _, err := UpdateCarAccount(u.ID, a.ID, models.UpdateCarAccountRequest{Links: map[string]string{a.Vins[0]: v.ID}}); err != nil {
		t.Fatal(err)
	}
	delete(vwSessions, a.ID) // a restart: logs in again by itself
	if _, err := RefreshCarAccount(u.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	db.DB.First(&v, "id = ?", v.ID)
	if v.CarLevel == nil || *v.CarLevel != 41 || *v.CarOdo != 54321 {
		t.Fatalf("newest dataset with content read: %v %v", v.CarLevel, v.CarOdo)
	}
	// connecting again keeps the links
	if a2, err := VwConnect(u.ID, "skoda", "me@example.com", "secret", 30, 15); err != nil || a2.ID != a.ID || a2.Links[a.Vins[0]] != v.ID {
		t.Fatalf("reconnect: %+v %v", a2, err)
	}
}

func TestBmwLogin(t *testing.T) {
	setupDB(t)
	bmwMinInterval = 0
	u, _ := mkUserVehicle(t, "", 50)
	polls, refreshed := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch r.URL.Path {
		case "/gcdm/oauth/device/code":
			if r.FormValue("client_id") != "cid" || r.FormValue("code_challenge_method") != "S256" || r.FormValue("code_challenge") == "" {
				w.WriteHeader(400)
				return
			}
			fmt.Fprint(w, `{"device_code":"dc","user_code":"ABCD-1234","verification_uri_complete":"https://bmw.example/verify?code=ABCD-1234","expires_in":900,"interval":0}`)
		case "/gcdm/oauth/token":
			switch r.FormValue("grant_type") {
			case "refresh_token":
				refreshed++
				fmt.Fprint(w, `{"id_token":"id2","refresh_token":"rt2","access_token":"at2"}`)
			default:
				if polls++; polls < 2 {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"error":"authorization_pending"}`)
					return
				}
				if r.FormValue("code_verifier") == "" || r.FormValue("device_code") != "dc" {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"error":"invalid_grant"}`)
					return
				}
				fmt.Fprint(w, `{"id_token":"id1","refresh_token":"rt1","access_token":"at1","gcid":"g-123"}`)
			}
		case "/customers/vehicles/mappings":
			if r.Header.Get("Authorization") != "Bearer at1" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprintf(w, `[{"vin":%q,"mappingType":"PRIMARY"},{"vin":"WBA00000000000002","mappingType":"SECONDARY"}]`, testVin)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("CARS_BMW_AUTH", srv.URL)
	t.Setenv("CARS_BMW_API", srv.URL)

	l, err := BmwStartLogin(u.ID, "cid")
	if err != nil || l.UserCode != "ABCD-1234" || !strings.Contains(l.VerificationURL, "verify") {
		t.Fatalf("%+v %v", l, err)
	}
	for i := 0; i < 50 && BmwLoginStatus(u.ID).Status == "waiting"; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if s := BmwLoginStatus(u.ID); s.Status != "done" {
		t.Fatalf("login: %+v", s)
	}
	var a db.CarAccount
	db.DB.First(&a, "user_id = ?", u.ID)
	if a.Gcid != "g-123" || a.IDToken != "id1" || len(a.Vins) != 1 || a.Vins[0] != testVin {
		t.Fatalf("account: %+v", a)
	}
	if g, tok, err := bmwIDToken(a.ID); err != nil || g != "g-123" || tok != "id1" || refreshed != 0 {
		t.Fatalf("fresh token reused: %s %s %v", g, tok, err)
	}
	old := time.Now().Add(-time.Hour)
	db.DB.Model(&a).Update("token_at", &old)
	if g, tok, err := bmwIDToken(a.ID); err != nil || g != "g-123" || tok != "id2" || refreshed != 1 {
		t.Fatalf("old token refreshed: %s %s %v", g, tok, err)
	}
	if _, err := BmwStartLogin(u.ID, "bad"); err == nil {
		t.Fatal("refused client ID must fail")
	}
}

// fake Gigya + Kamereon: login needs the e-mail code once, then the cockpit gives litres + odometer
func TestRenaultConnectAndPoll(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 40)
	const vin = "VF1AAAAA555777123"
	tfaDone, litres := false, 10.0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		ok := func(body string) { fmt.Fprint(w, `{"errorCode":0,`+body+`}`) }
		if strings.HasPrefix(r.URL.Path, "/accounts.") && r.FormValue("ApiKey") != gigyaKey {
			fmt.Fprint(w, `{"errorCode":400093,"errorDetails":"Invalid ApiKey"}`)
			return
		}
		switch r.URL.Path {
		case "/accounts.webSdkBootstrap":
			http.SetCookie(w, &http.Cookie{Name: "gmid", Value: "gm"})
			http.SetCookie(w, &http.Cookie{Name: "ucid", Value: "uc"})
			ok(`"x":1`)
		case "/accounts.login":
			if r.FormValue("password") != "secret" {
				fmt.Fprint(w, `{"errorCode":403042,"errorDetails":"invalid loginID or password"}`)
			} else if c, _ := r.Cookie("gmid"); !tfaDone || c == nil || c.Value != "gm" {
				fmt.Fprint(w, `{"errorCode":403101,"errorDetails":"Pending Two-Factor Authentication","regToken":"reg"}`)
			} else {
				ok(`"sessionInfo":{"cookieValue":"login-token"}`)
			}
		case "/accounts.tfa.initTFA":
			ok(`"gigyaAssertion":"ga"`)
		case "/accounts.tfa.email.getEmails":
			ok(`"emails":[{"id":"e1","obfuscated":"m***@example.com"}]`)
		case "/accounts.tfa.email.sendVerificationCode":
			ok(`"phvToken":"phv"`)
		case "/accounts.tfa.email.completeVerification":
			if r.FormValue("code") != "123456" || r.FormValue("phvToken") != "phv" {
				fmt.Fprint(w, `{"errorCode":400006,"errorDetails":"Invalid parameter value"}`)
				return
			}
			ok(`"providerAssertion":"pa"`)
		case "/accounts.tfa.finalizeTFA":
			tfaDone = r.FormValue("providerAssertion") == "pa" && r.FormValue("regToken") == "reg" && r.FormValue("tempDevice") == "false"
			ok(`"x":1`)
		case "/accounts.getAccountInfo":
			ok(`"data":{"personId":"p1"}`)
		case "/accounts.getJWT":
			ok(`"id_token":"jwt"`)
		default:
			if r.Header.Get("x-gigya-id_token") != "jwt" || r.Header.Get("apikey") != kamereonKey || r.FormValue("country") != "DE" {
				w.WriteHeader(401)
				return
			}
			switch r.URL.Path {
			case "/commerce/v1/persons/p1":
				fmt.Fprint(w, `{"accounts":[{"accountId":"sfdc","accountType":"SFDC"},{"accountId":"acc1","accountType":"MYRENAULT","accountStatus":"ACTIVE"}]}`)
			case "/commerce/v1/accounts/acc1/vehicles":
				fmt.Fprintf(w, `{"vehicleLinks":[{"vin":%q}]}`, vin)
			case "/commerce/v1/accounts/acc1/kamereon/kca/car-adapter/v1/cars/" + vin + "/cockpit":
				fmt.Fprintf(w, `{"data":{"attributes":{"fuelQuantity":%v,"totalMileage":5566.78}}}`, litres)
			default:
				t.Errorf("unexpected %s", r.URL)
				w.WriteHeader(404)
			}
		}
	}))
	defer srv.Close()
	t.Setenv("CARS_RENAULT_GIGYA", srv.URL)
	t.Setenv("CARS_RENAULT_KAMEREON", srv.URL)

	if _, err := RenaultConnect(u.ID, "me@example.com", "wrong", "de", 0, 0); err == nil || !strings.Contains(err.Error(), "wrong e-mail or password") {
		t.Fatalf("wrong password: %v", err)
	}
	r, err := RenaultConnect(u.ID, "me@example.com", "secret", "de", 0, 0)
	if err != nil || r.Status != "code" || r.Email != "m***@example.com" {
		t.Fatalf("code asked: %+v %v", r, err)
	}
	if _, err := RenaultCode(u.ID, "000000"); err == nil {
		t.Fatal("wrong code must fail")
	}
	r, err = RenaultCode(u.ID, " 123456 ")
	if err != nil || r.Status != "done" {
		t.Fatalf("code: %+v %v", r, err)
	}
	a := r.Account
	if a.RefreshToken != "login-token" || a.Extra["account"] != "acc1" || a.Extra["gmid"] != "gm" || len(a.Vins) != 1 || a.Password != "" {
		t.Fatalf("account (token, no password): %+v", a)
	}
	// later logins on this "device" need no code
	if r, err := RenaultConnect(u.ID, "me@example.com", "secret", "DE", 0, 0); err != nil || r.Status != "done" || r.Account.ID != a.ID {
		t.Fatalf("remembered device: %+v %v", r, err)
	}
	if _, err := UpdateCarAccount(u.ID, a.ID, models.UpdateCarAccountRequest{Links: map[string]string{vin: v.ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshCarAccount(u.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	db.DB.First(&v, "id = ?", v.ID)
	if v.CarLevel == nil || *v.CarLevel != 25 || *v.CarOdo != 5566.78 {
		t.Fatalf("10 of 40 l = 25 %%, odometer: %v %v", v.CarLevel, v.CarOdo)
	}
}

// fake Toyota login (ForgeRock callbacks → code → tokens) + telemetry
func TestToyotaConnectAndPoll(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 45)
	const vin = "JTDKB000000000001"
	idToken := "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"uuid":"u-1"}`)) + ".s"
	logins, refreshes, refreshOK := 0, 0, true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens := func() {
			fmt.Fprintf(w, `{"access_token":"at%d","refresh_token":"rt","id_token":%q,"expires_in":3600}`, logins+refreshes, idToken)
		}
		switch r.URL.Path {
		case "/json/realms/root/realms/tme/authenticate":
			var d map[string]interface{}
			json.NewDecoder(r.Body).Decode(&d)
			if d["callbacks"] == nil {
				fmt.Fprint(w, `{"authId":"a","callbacks":[{"type":"NameCallback","output":[{"name":"prompt","value":"User Name"}],"input":[{"name":"IDToken1","value":""}]},
					{"type":"PasswordCallback","output":[{"name":"prompt","value":"Password"}],"input":[{"name":"IDToken2","value":""}]}]}`)
				return
			}
			b, _ := json.Marshal(d)
			if !strings.Contains(string(b), `"value":"me@example.com"`) || !strings.Contains(string(b), `"value":"secret"`) {
				w.WriteHeader(401)
				fmt.Fprint(w, `{"code":401,"reason":"Unauthorized","message":"Login failure"}`)
				return
			}
			fmt.Fprint(w, `{"tokenId":"tid","successUrl":"/"}`)
		case "/oauth2/realms/root/realms/tme/authorize":
			if c, _ := r.Cookie("iPlanetDirectoryPro"); c == nil || c.Value != "tid" || r.URL.Query().Get("client_id") != "oneapp" {
				w.WriteHeader(400)
				return
			}
			w.Header().Set("Location", "com.toyota.oneapp:/oauth2Callback?code=c1&iss=x")
			w.WriteHeader(http.StatusFound)
		case "/oauth2/realms/root/realms/tme/access_token":
			r.ParseForm()
			if r.Header.Get("Authorization") != toyotaBasicAuth {
				w.WriteHeader(401)
				return
			}
			switch r.FormValue("grant_type") {
			case "authorization_code":
				if r.FormValue("code") != "c1" {
					w.WriteHeader(400)
					return
				}
				logins++
				tokens()
			case "refresh_token":
				if !refreshOK {
					w.WriteHeader(400)
					return
				}
				refreshes++
				tokens()
			}
		default:
			mac := hmac.New(sha256.New, []byte(toyotaAppVersion))
			mac.Write([]byte("u-1"))
			if r.Header.Get("x-guid") != "u-1" || r.Header.Get("API_KEY") != toyotaAPIKey || r.Header.Get("x-brand") != "T" ||
				r.Header.Get("x-client-ref") != hex.EncodeToString(mac.Sum(nil)) || !strings.HasPrefix(r.Header.Get("authorization"), "Bearer at") {
				w.WriteHeader(401)
				return
			}
			switch r.URL.Path {
			case "/v2/vehicle/guid":
				fmt.Fprintf(w, `{"payload":[{"vin":%q,"brand":"T"}],"status":"SUCCESS"}`, vin)
			case "/v3/telemetry":
				if r.Header.Get("vin") != vin {
					w.WriteHeader(400)
					return
				}
				fmt.Fprint(w, `{"payload":{"fuelType":"B","odometer":{"value":30420,"unit":"km"},"fuelLevel":62,"timestamp":"2026-12-01T09:45:40Z"},"status":"SUCCESS"}`)
			default:
				t.Errorf("unexpected %s", r.URL)
				w.WriteHeader(404)
			}
		}
	}))
	defer srv.Close()
	t.Setenv("CARS_TOYOTA_AUTH", srv.URL)
	t.Setenv("CARS_TOYOTA_API", srv.URL)

	if _, err := ToyotaConnect(u.ID, "toyota", "me@example.com", "wrong", 0, 0); err == nil || !strings.Contains(err.Error(), "wrong e-mail or password") {
		t.Fatalf("wrong password: %v", err)
	}
	a, err := ToyotaConnect(u.ID, "toyota", "me@example.com", "secret", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a.Gcid != "u-1" || len(a.Vins) != 1 || a.Vins[0] != vin || logins != 1 {
		t.Fatalf("account: %+v (logins %d)", a, logins)
	}
	if _, err := UpdateCarAccount(u.ID, a.ID, models.UpdateCarAccountRequest{Links: map[string]string{vin: v.ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshCarAccount(u.ID, a.ID); err != nil || logins != 1 || refreshes != 0 {
		t.Fatalf("valid token reused: %v (logins %d, refreshes %d)", err, logins, refreshes)
	}
	db.DB.First(&v, "id = ?", v.ID)
	if v.CarLevel == nil || *v.CarLevel != 62 || *v.CarOdo != 30420 || v.CarDataAt.Format(time.RFC3339) != "2026-12-01T09:45:40Z" {
		t.Fatalf("telemetry stored: %v %v %v", v.CarLevel, v.CarOdo, v.CarDataAt)
	}
	// expired: refresh; refresh refused: full login with the saved password
	db.DB.Model(&db.CarAccount{}).Where("id = ?", a.ID).Update("token_at", nil)
	if _, err := RefreshCarAccount(u.ID, a.ID); err != nil || refreshes != 1 || logins != 1 {
		t.Fatalf("refresh: %v (logins %d, refreshes %d)", err, logins, refreshes)
	}
	refreshOK = false
	db.DB.Model(&db.CarAccount{}).Where("id = ?", a.ID).Update("token_at", nil)
	if _, err := RefreshCarAccount(u.ID, a.ID); err != nil || logins != 2 {
		t.Fatalf("login again: %v (logins %d)", err, logins)
	}
}

// fake Ford: OAuth code → tokens, /garage (one car per login), /telemetry
func TestFordConnectAndPoll(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 52)
	const vin = "WF0TK3R7ABCD01234"
	refreshes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dah2vb2cprod.onmicrosoft.com/oauth2/v2.0/token":
			r.ParseForm()
			if r.URL.Query().Get("p") != "B2C_1A_FCON_AUTHORIZE" || r.FormValue("client_id") != "cid" || r.FormValue("client_secret") != "sec" {
				w.WriteHeader(401)
				fmt.Fprint(w, `{"error":"invalid_client","error_description":"AADB2C90081: The specified client_secret does not match.\nCorrelation ID: x"}`)
				return
			}
			switch r.FormValue("grant_type") {
			case "authorization_code":
				if r.FormValue("code") != "c1" || r.FormValue("redirect_uri") != "https://fuel.example/settings" {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"error":"invalid_grant"}`)
					return
				}
				fmt.Fprint(w, `{"access_token":"at1","refresh_token":"rt1","expires_in":1800}`)
			case "refresh_token":
				refreshes++
				fmt.Fprint(w, `{"access_token":"at2","refresh_token":"rt2","expires_in":1800}`)
			}
		case "/fcon-query/v1/garage":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer at") {
				w.WriteHeader(401)
				return
			}
			fmt.Fprintf(w, `{"vin":%q,"vehicleType":"2023 Kuga","modelName":"Kuga"}`, vin)
		case "/fcon-query/v1/telemetry":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer at") {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"updateTime":"2026-12-01T05:34:24.902Z","metrics":{"odometer":{"value":20123.4,"unit":"KILOMETER"},"fuelLevel":{"value":47.5},"position":{"value":{"location":{"lat":1}}}}}`)
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("CARS_FORD_API", srv.URL)

	if _, err := FordFinish(u.ID, "https://fuel.example/settings?code=c1&state=x"); err == nil {
		t.Fatal("finish without start must fail")
	}
	login, err := FordStart(u.ID, "cid", "sec", "https://fuel.example/settings")
	lu, _ := url.Parse(login)
	state := lu.Query().Get("state")
	if err != nil || lu.Path != "/fcon-public/v1/auth/init" || len(state) != 16 || lu.Query().Get("redirect_uri") != "https://fuel.example/settings" {
		t.Fatalf("login address: %s %v", login, err)
	}
	if _, err := FordFinish(u.ID, "https://fuel.example/settings?code=c1&state=0000000000000000"); err == nil || !strings.Contains(err.Error(), "another login") {
		t.Fatalf("foreign state: %v", err)
	}
	a, err := FordFinish(u.ID, "https://fuel.example/settings?code=c1&state="+state)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Vins) != 1 || a.Vins[0] != vin || a.RefreshToken != "rt1" || a.Extra["redirect"] != "https://fuel.example/settings" {
		t.Fatalf("account: %+v", a)
	}
	if _, err := UpdateCarAccount(u.ID, a.ID, models.UpdateCarAccountRequest{Links: map[string]string{vin: v.ID}}); err != nil {
		t.Fatal(err)
	}
	db.DB.Model(&db.CarAccount{}).Where("id = ?", a.ID).Update("token_at", nil) // expired
	if _, err := RefreshCarAccount(u.ID, a.ID); err != nil || refreshes != 1 {
		t.Fatalf("refresh + telemetry: %v (%d)", err, refreshes)
	}
	db.DB.First(&v, "id = ?", v.ID)
	if v.CarLevel == nil || *v.CarLevel != 47.5 || *v.CarOdo != 20123.4 {
		t.Fatalf("telemetry stored: %v %v", v.CarLevel, v.CarOdo)
	}
	// the yearly new login (bare code pasted): same car → same account, links kept
	FordStart(u.ID, "cid", "sec", "https://fuel.example/settings")
	if a2, err := FordFinish(u.ID, " c1 "); err != nil || a2.ID != a.ID || a2.Links[vin] != v.ID {
		t.Fatalf("new login for the same car: %+v %v", a2, err)
	}
	var n int64
	if db.DB.Model(&db.CarAccount{}).Count(&n); n != 1 {
		t.Fatalf("one account: %d", n)
	}
	FordStart(u.ID, "cid", "wrong", "https://fuel.example/settings")
	if _, err := FordFinish(u.ID, "c1"); err == nil || !strings.Contains(err.Error(), "AADB2C90081") {
		t.Fatalf("wrong secret: %v", err)
	}
}
