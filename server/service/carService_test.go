package service

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
