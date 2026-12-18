package service

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akhilrex/hammond/db"
	"github.com/akhilrex/hammond/models"
)

// fake Tankerkönig list.php: two stations, one without E10 (false), like the real API
func fakeTankerkoenig(t *testing.T, calls *int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		q := r.URL.Query()
		if r.URL.Path != "/json/list.php" || q.Get("type") != "all" || q.Get("sort") != "dist" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if q.Get("apikey") != "good-key" {
			json.NewEncoder(w).Encode(map[string]interface{}{"ok": false, "message": "apikey nicht angegeben, falsch, oder im falschen Format"})
			return
		}
		w.Write([]byte(`{"ok":true,"license":"CC BY 4.0 -  https:\/\/creativecommons.tankerkoenig.de","data":"MTS-K","status":"ok","stations":[
		  {"id":"a","name":"ARAL Tankstelle","brand":"ARAL","street":"Frankfurter Str.","houseNumber":"12","postCode":63067,"place":"Offenbach","lat":50.1,"lng":8.76,"dist":1.4,"diesel":1.629,"e5":1.799,"e10":1.739,"isOpen":true},
		  {"id":"b","name":"Freie Tankstelle","brand":"","street":"Hafen","houseNumber":"","postCode":63067,"place":"Offenbach","lat":50.1,"lng":8.75,"dist":0.3,"diesel":1.599,"e5":1.769,"e10":false,"isOpen":true},
		  {"id":"c","name":"Shell","brand":"Shell","street":"Main","houseNumber":"1","postCode":63065,"place":"Offenbach","lat":50.1,"lng":8.77,"dist":0.9,"diesel":1.619,"e5":1.789,"e10":1.729,"isOpen":false}]}`))
	}))
}

func TestNearbyStationsTankerkoenigFormat(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 43)
	var calls int32
	srv := fakeTankerkoenig(t, &calls)
	defer srv.Close()

	v.FuelType, v.FuelGrade = db.PETROL, ""
	if _, err := NearbyStations(u.ID, &v, 50.1, 8.76, 2, ""); err == nil || !strings.Contains(err.Error(), "Tankerkönig key") {
		t.Fatalf("want 'not set up' without a provider, got %v", err)
	}
	custom := func(key string) []db.PriceProfile {
		return []db.PriceProfile{{ID: "c1", Name: "My TK", Kind: "custom", URL: srv.URL + "/json", APIKey: key}}
	}
	if err := UpdatePriceProfiles(custom("bad-key")); err != nil {
		t.Fatal(err)
	}
	if _, err := NearbyStations(u.ID, &v, 50.1, 8.76, 2, ""); err == nil || !strings.Contains(err.Error(), "apikey") || !strings.Contains(err.Error(), "My TK") {
		t.Fatalf("want the provider's message for a wrong key, got %v", err)
	}
	if err := UpdatePriceProfiles(custom("good-key")); err != nil {
		t.Fatal(err)
	}

	v.FuelGrade = "e10"
	res, err := NearbyStations(u.ID, &v, 50.1, 8.76, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Grades) != 1 || res.Grades[0] != "e10" || len(res.Stations) != 3 || res.Profile != "c1" || res.ProfileName != "My TK" || res.Attribution != "MTS-K · CC BY 4.0 -  https://creativecommons.tankerkoenig.de" {
		t.Fatalf("unexpected result %+v", res)
	}
	// stations selling E10 first (by distance), the one without E10 last
	first, second, last := res.Stations[0], res.Stations[1], res.Stations[2]
	if first.ID != "c" || *first.Price != 1.729 || first.IsOpen || second.ID != "a" || last.ID != "b" || last.Price != nil {
		t.Fatalf("order/prices wrong: %+v %+v %+v", first, second, last)
	}
	if second.Address != "Frankfurter Str. 12, 63067 Offenbach" || second.Brand != "ARAL" || second.Lat != 50.1 || second.Lng != 8.76 {
		t.Fatalf("address/brand: %+v", second)
	}

	// cached: a second lookup at the same place doesn't call the service again
	before := atomic.LoadInt32(&calls)
	v.FuelGrade = "diesel"
	res, _ = NearbyStations(u.ID, &v, 50.1, 8.76, 2, "")
	if atomic.LoadInt32(&calls) != before || res.Stations[0].ID != "b" || *res.Stations[0].Price != 1.599 {
		t.Fatalf("want cached diesel prices without a new call: calls %d→%d %+v", before, calls, res.Stations[0])
	}

	// several accepted grades, preferred first: E10, else E5 — the station without E10 gets its E5 price
	v.FuelGrade = "e10,e5"
	res, _ = NearbyStations(u.ID, &v, 50.1, 8.76, 2, "")
	byID := map[string]Station{}
	for _, st := range res.Stations {
		byID[st.ID] = st
	}
	free := byID["b"]
	if res.Stations[0].ID != "b" {
		t.Fatalf("with E5 accepted the nearest station (E5 only) comes first: %+v", res.Stations[0])
	}
	if free.Grade != "e5" || *free.Price != 1.769 || len(free.Prices) != 1 {
		t.Fatalf("station without E10 should offer its E5 price: %+v", free)
	}
	if a := byID["c"]; a.Grade != "e10" || a.Prices["e5"] != 1.789 || a.Prices["e10"] != 1.729 {
		t.Fatalf("both prices, preferred E10 first: %+v", a)
	}

	// the grade follows the fuel type when the vehicle has none
	v.FuelGrade, v.FuelType = "", db.DIESEL
	if g := VehicleFuelGrades(&v); len(g) != 1 || g[0] != "diesel" {
		t.Fatalf("diesel vehicle → %v", g)
	}
	v.FuelType = db.ELECTRIC
	if _, err := NearbyStations(u.ID, &v, 50.1, 8.76, 2, ""); err == nil {
		t.Fatal("electric vehicles have no fuel price")
	}
}

func TestFuelPriceKeyNeverSent(t *testing.T) {
	setupDB(t)
	tk := []db.PriceProfile{{ID: "tk", Name: "Germany", Kind: "tankerkoenig", APIKey: "secret-key-123"}}
	if err := UpdatePriceProfiles(tk); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(GetSettings(true))
	if strings.Contains(string(b), "secret-key-123") || !strings.Contains(string(b), `"keySet":true`) {
		t.Fatalf("settings JSON must hide the key but say it's set: %s", b)
	}
	tk[0].APIKey = "" // empty = keep
	UpdatePriceProfiles(tk)
	if PriceProfiles(db.GetOrCreateSetting())[0].APIKey != "secret-key-123" {
		t.Fatal("empty apiKey must keep the stored key")
	}
	tk[0].APIKey = "-" // "-" = remove
	UpdatePriceProfiles(tk)
	if PriceProfiles(db.GetOrCreateSetting())[0].APIKey != "" {
		t.Fatal(`"-" must remove the key`)
	}
	for _, bad := range []db.PriceProfile{{Name: "x", Kind: "custom"}, {Name: "", Kind: "econtrol"}, {Name: "x", Kind: "nope"},
		{Name: "x", Kind: "custom", URL: "file:///etc/passwd"}} {
		if err := UpdatePriceProfiles([]db.PriceProfile{bad}); err == nil {
			t.Fatalf("must be refused: %+v", bad)
		}
	}
	// a new profile gets an id; an empty list stays empty (doesn't bring back the old provider)
	UpdatePriceProfiles([]db.PriceProfile{{Name: "AT", Kind: "econtrol"}})
	if p := PriceProfiles(db.GetOrCreateSetting()); len(p) != 1 || p[0].ID == "" {
		t.Fatalf("want an id: %+v", p)
	}
	s := db.GetOrCreateSetting()
	s.FuelPriceProvider = "tankerkoenig"
	db.UpdateSettings(s)
	UpdatePriceProfiles(nil)
	if p := PriceProfiles(db.GetOrCreateSetting()); len(p) != 0 {
		t.Fatalf("emptied list must stay empty: %+v", p)
	}
}

// a v1.5 single provider shows up as the first profile, key kept
func TestOldProviderBecomesProfile(t *testing.T) {
	setupDB(t)
	s := db.GetOrCreateSetting()
	s.FuelPriceProvider, s.FuelPriceAPIKey = "tankerkoenig", "old-key"
	db.UpdateSettings(s)
	p := PriceProfiles(db.GetOrCreateSetting())
	if len(p) != 1 || p[0].Kind != "tankerkoenig" || p[0].APIKey != "old-key" {
		t.Fatalf("want the old provider as a profile: %+v", p)
	}
	p[0].APIKey = "" // saving the list as the browser sends it keeps the key and clears the old fields
	if err := UpdatePriceProfiles(p); err != nil {
		t.Fatal(err)
	}
	s = db.GetOrCreateSetting()
	if s.FuelPriceProvider != "" || PriceProfiles(s)[0].APIKey != "old-key" {
		t.Fatalf("converted badly: %+v", s)
	}
}

// fake E-Control: Super 95 / Diesel per request, 10 nearest however far, prices only for some
func fakeEControl(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/sprit/1.0/search/gas-stations/by-address" || q.Get("latitude") == "" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if q.Get("latitude") != "47.07" { // outside Austria: nothing
			w.Write([]byte(`[]`))
			return
		}
		ft := q.Get("fuelType")
		price := map[string]float64{"SUP": 1.579, "DIE": 1.599}[ft]
		fmt.Fprintf(w, `[{"id":4176,"name":"F. LEITNER","location":{"address":"Kärntner Straße 4","postalCode":"8020","city":"Graz"},
		  "open":true,"distance":1.5,"prices":[{"fuelType":%q,"amount":%v,"label":"x"}]},
		  {"id":7,"name":"Far away","location":{"address":"A","postalCode":"8000","city":"Graz"},"open":true,"distance":9.5,"prices":[]},
		  {"id":8,"name":"No price","location":{"address":"B","postalCode":"8020","city":"Graz"},"open":false,"distance":0.9,"prices":[]}]`, ft, price)
	}))
}

func TestEControlAndAutoPick(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 43)
	var calls int32
	tk, ec := fakeTankerkoenig(t, &calls), fakeEControl(t)
	defer tk.Close()
	defer ec.Close()
	// order: Austria first, then the German one (the fake answers stations everywhere)
	if err := UpdatePriceProfiles([]db.PriceProfile{
		{ID: "at", Name: "Austria", Kind: "econtrol", URL: ec.URL + "/sprit/1.0"},
		{ID: "de", Name: "Germany", Kind: "custom", URL: tk.URL + "/json", APIKey: "good-key"}}); err != nil {
		t.Fatal(err)
	}
	v.FuelGrade = "e10,e5,diesel"
	res, err := NearbyStations(u.ID, &v, 47.07, 15.44, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Profile != "at" || len(res.Stations) != 2 || !strings.Contains(res.Attribution, "E-Control") {
		t.Fatalf("in Graz Austria answers, 9.5 km station dropped: %+v", res)
	}
	st := res.Stations[0]
	if st.ID != "4176" || st.Grade != "e10" || st.Prices["e10"] != 1.579 || st.Prices["diesel"] != 1.599 || len(st.Prices) != 2 ||
		st.Address != "Kärntner Straße 4, 8020 Graz" {
		t.Fatalf("Super 95 → first petrol grade, diesel merged: %+v", st)
	}
	if res.Stations[1].ID != "8" || res.Stations[1].Price != nil || res.Stations[1].IsOpen {
		t.Fatalf("station without price last: %+v", res.Stations[1])
	}
	// outside Austria the next profile answers
	res, err = NearbyStations(u.ID, &v, 50.1, 8.76, 2, "")
	if err != nil || res.Profile != "de" || len(res.Stations) != 3 {
		t.Fatalf("want the German profile: %+v %v", res, err)
	}
	// a chosen profile only asks that one
	res, err = NearbyStations(u.ID, &v, 50.1, 8.76, 2, "at")
	if err != nil || res.Profile != "at" || len(res.Stations) != 0 {
		t.Fatalf("chosen Austria in Germany = no stations: %+v %v", res, err)
	}
	if _, err := NearbyStations(u.ID, &v, 50.1, 8.76, 2, "nope"); err == nil {
		t.Fatal("unknown profile must fail")
	}
	// diesel only: one request type
	if got := eControlTypes([]string{"diesel"}); len(got) != 1 || got[0] != "DIE" {
		t.Fatalf("diesel → DIE: %v", got)
	}
}

func TestHomeAssistantOdometer(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 43)
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ha-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/states/sensor.a180_odometer":
			w.Write([]byte(`{"entity_id":"sensor.a180_odometer","state":"21345.0","attributes":{"unit_of_measurement":"km"},
			  "last_changed":"2026-11-08T08:00:00Z","last_updated":"2026-11-08T08:00:00Z","last_reported":"2026-11-08T09:30:00Z"}`))
		case "/api/config":
			w.Write([]byte(`{"location_name":"Home","version":"2026.11.1"}`))
		case "/api/states/sensor.offline":
			w.Write([]byte(`{"state":"unavailable","attributes":{},"last_updated":"2026-11-08T08:00:00Z"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ha.Close()

	if o, err := CurrentOdometer(u.ID, &v); err != nil || o.Configured {
		t.Fatalf("not set up = not configured, no error: %+v %v", o, err)
	}
	if r := TestHomeAssistant(u.ID); r.OK {
		t.Fatal("test without settings must fail")
	}
	if _, err := CheckHAEntity(u.ID, "sensor.a180_odometer"); err == nil || !strings.Contains(err.Error(), "Settings → Home Assistant") {
		t.Fatalf("check without HA: %v", err)
	}
	UpdateHomeAssistantSettings(u.ID, ha.URL+"/", "ha-token")
	v.OdometerEntity = "sensor.a180_odometer"
	db.DB.Save(&v)
	if r := TestHomeAssistant(u.ID); !r.OK || r.Name != "Home" || r.Version != "2026.11.1" || !strings.Contains(r.Odometer, "= 21345 km") {
		t.Fatalf("test connection: %+v", r)
	}
	o, err := CurrentOdometer(u.ID, &v)
	if err != nil || !o.Configured || o.Value != 21345 || o.Unit != "km" || o.UpdatedAt.Format(time.RFC3339) != "2026-11-08T09:30:00Z" {
		t.Fatalf("want 21345 km reported 09:30: %+v %v", o, err)
	}
	me, _ := db.GetUserById(u.ID)
	b, _ := json.Marshal(me)
	if strings.Contains(string(b), "ha-token") || !strings.Contains(string(b), `"haTokenSet":true`) {
		t.Fatalf("token must stay hidden: %s", b)
	}
	if o, err := CheckHAEntity(u.ID, "sensor.a180_odometer"); err != nil || o.Value != 21345 || o.Unit != "km" {
		t.Fatalf("check entity: %+v %v", o, err)
	}
	if _, err := CheckHAEntity(u.ID, "sensor.missing"); err == nil || !strings.Contains(err.Error(), "no entity") {
		t.Fatalf("check missing entity: %v", err)
	}
	if _, err := CheckHAEntity(u.ID, "../api"); err == nil {
		t.Fatal("check must refuse non-entity ids")
	}
	v.OdometerEntity = "sensor.offline"
	if _, err := CurrentOdometer(u.ID, &v); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("unavailable must be an error: %v", err)
	}
	v.OdometerEntity = "sensor.missing"
	if _, err := CurrentOdometer(u.ID, &v); err == nil || !strings.Contains(err.Error(), "no entity") {
		t.Fatalf("missing entity: %v", err)
	}
	UpdateHomeAssistantSettings(u.ID, ha.URL, "wrong")
	v.OdometerEntity = "sensor.a180_odometer"
	if _, err := CurrentOdometer(u.ID, &v); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("wrong token: %v", err)
	}
	if r := TestHomeAssistant(u.ID); r.OK || !strings.Contains(r.Error, "401") {
		t.Fatalf("test with a wrong token: %+v", r)
	}
	for _, bad := range []string{"../config", "sensor.x/../../api", "Sensor.X", "sensor"} {
		if ValidEntityID(bad) {
			t.Fatalf("entity %q must be refused", bad)
		}
	}
}

func TestDetectionKeepsLocation(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 43)
	lat, lng := 50.1, 8.76
	res, err := CreateDetection(u.ID, v.ID, models.CreateDetectionRequest{OdoReading: 81068, FuelQuantity: f32(11), Lat: &lat, Lng: &lng})
	if err != nil || res.Detection.Lat == nil || *res.Detection.Lat != lat || *res.Detection.Lng != lng {
		t.Fatalf("location not stored: %+v %v", res, err)
	}
}

func TestNormalizeGradesAndSubtypes(t *testing.T) {
	if g, err := NormalizeFuelGrades(" E10, e5,e10 "); err != nil || g != "e10,e5" {
		t.Fatalf("got %q %v", g, err)
	}
	if _, err := NormalizeFuelGrades("e10,hbuzg"); err == nil {
		t.Fatal("unknown grade must be refused")
	}
	if got := NormalizeFuelSubtypes(" Q Max 95 \nMaxxMotion 100, q max 95\n\n"); got != "Q Max 95\nMaxxMotion 100" {
		t.Fatalf("got %q", got)
	}
}

// users see their own profiles first, then the shared site ones; private site profiles only admins
func TestPriceProfileSharing(t *testing.T) {
	setupDB(t)
	u, _ := mkUserVehicle(t, "", 43)
	admin := db.User{Email: "admin@example.com", Name: "a", Role: db.ADMIN}
	db.DB.Create(&admin)
	if err := UpdatePriceProfiles([]db.PriceProfile{{Name: "Shared DE", Kind: "tankerkoenig", APIKey: "site-key"},
		{Name: "Admin only", Kind: "econtrol", Private: true}}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateUserPriceProfiles(u.ID, []db.PriceProfile{{Name: "My proxy", Kind: "custom", URL: "http://x.example/json", APIKey: "mine"}}); err != nil {
		t.Fatal(err)
	}
	names := func(ps []db.PriceProfile) (out []string) {
		for _, p := range ps {
			out = append(out, p.Name)
		}
		return
	}
	if got := names(AvailablePriceProfiles(u.ID)); strings.Join(got, ",") != "My proxy,Shared DE" {
		t.Fatalf("user: own first, then shared, no private: %v", got)
	}
	if got := names(AvailablePriceProfiles(admin.ID)); strings.Join(got, ",") != "Shared DE,Admin only" {
		t.Fatalf("admin: all site profiles: %v", got)
	}
	if got := names(PublicPriceProfiles(db.GetOrCreateSetting(), false)); strings.Join(got, ",") != "Shared DE" {
		t.Fatalf("site settings for users: %v", got)
	}
	b, _ := json.Marshal(PublicAvailableProfiles(u.ID))
	if strings.Contains(string(b), "mine") || strings.Contains(string(b), "site-key") || !strings.Contains(string(b), `"own":true`) {
		t.Fatalf("keys hidden, own marked: %s", b)
	}
	// a user can't take over a site profile by sending its id: it becomes a new own profile
	siteID := PriceProfiles(db.GetOrCreateSetting())[0].ID
	UpdateUserPriceProfiles(u.ID, []db.PriceProfile{{ID: siteID, Name: "Copy", Kind: "tankerkoenig"}})
	if own := UserPriceProfiles(u.ID); len(own) != 1 || own[0].ID == siteID || own[0].KeySet {
		t.Fatalf("no id/key takeover: %+v", own)
	}
	if _, err := NearbyStations(u.ID, &db.Vehicle{FuelGrade: "e10"}, 48.2, 16.37, 2, PriceProfiles(db.GetOrCreateSetting())[1].ID); err == nil {
		t.Fatal("a user can't use the admin's private profile")
	}
}

// the v1.6 site-wide Home Assistant becomes the first admin's own
func TestMoveSiteConnectionsToAdmin(t *testing.T) {
	setupDB(t)
	admin := db.User{Email: "admin@example.com", Name: "a", Role: db.ADMIN}
	db.DB.Create(&admin)
	s := db.GetOrCreateSetting()
	s.HAURL, s.HAToken = "http://ha.local:8123", "old-token"
	db.UpdateSettings(s)
	MoveSiteConnectionsToAdmin()
	u, _ := db.GetUserById(admin.ID)
	if u.HAURL != "http://ha.local:8123" || u.HAToken != "old-token" || db.GetOrCreateSetting().HAURL != "" {
		t.Fatalf("moved: %+v", u)
	}
	MoveSiteConnectionsToAdmin() // twice: nothing happens
}

// fake goriva.si (Slovenia) and mzoe-gor.hr (Croatia, gzipped, lat/long swapped like the real file)
func fakeSIHR(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/search/":
			if r.URL.Query().Get("position") == "" || r.URL.Query().Get("radius") != "2000" {
				t.Errorf("unexpected request %s", r.URL)
			}
			if !strings.HasPrefix(r.URL.Query().Get("position"), "46.05") {
				w.Write([]byte(`{"count":0,"results":[]}`))
				return
			}
			w.Write([]byte(`{"count":2,"results":[
			  {"pk":2048,"name":"PETROL LJUBLJANA - TIVOLSKA","address":"TIVOLSKA CESTA 43","zip_code":"1000","distance":936.2,"lat":46.058,"lng":14.503,
			   "prices":{"95":1.626,"dizel":1.949,"98":null,"100":1.996}},
			  {"pk":7,"name":"OMV","address":"X","zip_code":"1000","distance":1500,"prices":{"95":null,"dizel":1.9}}]}`))
		case "/data.gz":
			gz := gzip.NewWriter(w)
			gz.Write([]byte(`{"postajas":[
			  {"id":1223,"naziv":"BP ZAGREB","adresa":"ILICA 1","mjesto":"ZAGREB","obveznik_id":5,"long":"45.8150","lat":"15.9819",
			   "cjenici":[{"gorivo_id":10,"cijena":1.55},{"gorivo_id":11,"cijena":1.49},{"gorivo_id":12,"cijena":1.6},{"gorivo_id":13,"cijena":0.9},{"gorivo_id":14,"cijena":1.7},{"gorivo_id":15,"cijena":1.65}]},
			  {"id":2,"naziv":"Not swapped","adresa":"A","mjesto":"ZAGREB","obveznik_id":9,"lat":"45.8200","long":"15.9819","cjenici":[]},
			  {"id":3,"naziv":"DMS","adresa":"B","mjesto":"ZAGREB","obveznik_id":9,"lat":"15° 31.2440' E","long":"45.8150","cjenici":[]},
			  {"id":4,"naziv":"Split","adresa":"C","mjesto":"SPLIT","obveznik_id":9,"lat":"16.44","long":"43.51","cjenici":[]}],
			 "gorivos":[{"id":10,"vrsta_goriva_id":1},{"id":11,"vrsta_goriva_id":2},{"id":12,"vrsta_goriva_id":8},{"id":13,"vrsta_goriva_id":9},{"id":14,"vrsta_goriva_id":7},{"id":15,"vrsta_goriva_id":7}],
			 "obvezniks":[{"id":5,"naziv":"Tifon d.o.o."}]}`))
			gz.Close()
		case "/broken/search/gas-stations/by-address":
			http.Error(w, "down", http.StatusBadGateway)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
}

func TestSloveniaCroatia(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 43)
	srv := fakeSIHR(t)
	defer srv.Close()
	if err := UpdatePriceProfiles([]db.PriceProfile{
		{ID: "si", Name: "Slovenia", Kind: "goriva", URL: srv.URL + "/api/v1"},
		{ID: "hr", Name: "Croatia", Kind: "mzoe", URL: srv.URL + "/data.gz"}}); err != nil {
		t.Fatal(err)
	}
	v.FuelGrade = "e10,e5,diesel"
	res, err := NearbyStations(u.ID, &v, 46.05, 14.5, 2, "")
	if err != nil || res.Profile != "si" || len(res.Stations) != 2 || res.Attribution != "Prices: goriva.si" {
		t.Fatalf("Ljubljana: Slovenia answers: %+v %v", res, err)
	}
	st := res.Stations[0]
	if st.ID != "2048" || st.Grade != "e10" || st.Prices["e10"] != 1.626 || st.Prices["diesel"] != 1.949 || len(st.Prices) != 2 ||
		st.Dist != 0.9362 || st.Address != "TIVOLSKA CESTA 43, 1000" || !st.IsOpen || st.Lat != 46.058 || st.Lng != 14.503 {
		t.Fatalf("95 → first petrol grade, dizel → diesel, m → km: %+v", st)
	}
	if res.Stations[1].Price == nil || res.Stations[1].Grade != "diesel" || len(res.Stations[1].Prices) != 1 {
		t.Fatalf("null 95 skipped: %+v", res.Stations[1])
	}

	// Zagreb: Slovenia has nothing, Croatia answers; swapped and unswapped coordinates both work, DMS and Split dropped
	res, err = NearbyStations(u.ID, &v, 45.8150, 15.9819, 2, "")
	if err != nil || res.Profile != "hr" || len(res.Stations) != 2 || !strings.Contains(res.Attribution, "mzoe") {
		t.Fatalf("Zagreb: Croatia answers: %+v %v", res, err)
	}
	st = res.Stations[0]
	if st.ID != "1223" || st.Brand != "Tifon d.o.o." || st.Dist > 0.01 || st.Prices["e10"] != 1.49 || st.Prices["diesel"] != 1.6 ||
		len(st.Prices) != 2 || st.Address != "ILICA 1, ZAGREB" || st.Lat != 45.815 || st.Lng != 15.9819 {
		t.Fatalf("cheaper Eurosuper 95 wins, LPG ignored: %+v", st)
	}
	if res.Stations[1].ID != "2" || res.Stations[1].Price != nil || res.Stations[1].Dist < 0.5 || res.Stations[1].Dist > 0.6 {
		t.Fatalf("unswapped station ~0.56 km, no price: %+v", res.Stations[1])
	}

	// same place, other vehicle grades: not served from the first vehicle's cache
	v.FuelGrade = "e5"
	res, err = NearbyStations(u.ID, &v, 45.8150, 15.9819, 2, "hr")
	if err != nil || res.Stations[0].Grade != "e5" || res.Stations[0].Prices["e5"] != 1.49 {
		t.Fatalf("cache must be per grade list: %+v %v", res, err)
	}

	// 98/100, premium diesel and LPG: SI "100", HR Eurosuper 100 / dearest Eurodizel with additives / UNP
	v.FuelGrade = "plus,diesel_premium,lpg"
	res, err = NearbyStations(u.ID, &v, 46.05, 14.5, 2, "si")
	if err != nil || res.Stations[0].Prices["plus"] != 1.996 || len(res.Stations[0].Prices) != 1 {
		t.Fatalf("Slovenia 100 → plus: %+v %v", res, err)
	}
	res, err = NearbyStations(u.ID, &v, 45.8150, 15.9819, 2, "hr")
	if p := res.Stations[0].Prices; err != nil || p["lpg"] != 0.9 || p["diesel_premium"] != 1.7 || p["plus"] != 0 || len(p) != 2 {
		t.Fatalf("Croatia LPG + premium diesel: %+v %v", res, err)
	}
	v.FuelGrade = "e5"

	// nowhere near: the empty answer names every profile asked, not just the first
	res, err = NearbyStations(u.ID, &v, 48.2, 16.37, 2, "")
	if err != nil || len(res.Stations) != 0 || res.ProfileName != "Slovenia, Croatia" || res.Errors != nil {
		t.Fatalf("empty answer must name every profile asked: %+v %v", res, err)
	}
	// a failing profile shows up next to the empty answer instead of being hidden
	if err := UpdatePriceProfiles([]db.PriceProfile{
		{ID: "at", Name: "Austria", Kind: "econtrol", URL: srv.URL + "/broken"},
		{ID: "si", Name: "Slovenia", Kind: "goriva", URL: srv.URL + "/api/v1"}}); err != nil {
		t.Fatal(err)
	}
	res, err = NearbyStations(u.ID, &v, 48.2, 16.37, 2, "")
	if err != nil || res.ProfileName != "Slovenia" || len(res.Errors) != 1 || !strings.HasPrefix(res.Errors[0], "Austria: ") {
		t.Fatalf("Austria's error must be reported: %+v %v", res, err)
	}
}

// fake Nominatim: Graz → Austria, Ljubljana → Slovenia, Rome → Italy, else sea
func fakeNominatim(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" || r.URL.Query().Get("zoom") != "3" {
			t.Errorf("unexpected request %s", r.URL)
		}
		switch r.URL.Query().Get("lat") {
		case "47.07":
			w.Write([]byte(`{"address":{"country":"Austria","country_code":"at"}}`))
		case "46.05":
			w.Write([]byte(`{"address":{"country":"Slovenia","country_code":"si"}}`))
		case "41.9":
			w.Write([]byte(`{"address":{"country":"Italy","country_code":"it"}}`))
		default:
			w.Write([]byte(`{"error":"Unable to geocode"}`))
		}
	}))
}

func TestCountryPicksProfile(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 43)
	var calls int32
	tk, ec, sihr, geo := fakeTankerkoenig(t, &calls), fakeEControl(t), fakeSIHR(t), fakeNominatim(t)
	defer tk.Close()
	defer ec.Close()
	defer sihr.Close()
	defer geo.Close()
	GeocodeURL = geo.URL
	countryCache = map[string][2]string{}
	// Germany first: its fake answers stations everywhere, so without the country it would always win
	if err := UpdatePriceProfiles([]db.PriceProfile{
		{ID: "de", Name: "Germany", Kind: "tankerkoenig", URL: tk.URL + "/json", APIKey: "good-key"},
		{ID: "si", Name: "Slovenia", Kind: "goriva", URL: sihr.URL + "/api/v1"}}); err != nil {
		t.Fatal(err)
	}
	v.FuelGrade = "e10,e5,diesel"
	res, err := NearbyStations(u.ID, &v, 46.05, 14.5, 2, "")
	if err != nil || res.Profile != "si" || res.Country != "Slovenia" {
		t.Fatalf("in Slovenia only the Slovenian profile: %+v %v", res, err)
	}
	// Austria without an Austrian profile: say so, don't answer with German stations
	_, err = NearbyStations(u.ID, &v, 47.07, 15.44, 2, "")
	if err == nil || !strings.Contains(err.Error(), "Austria") || !strings.Contains(err.Error(), "Austria – E-Control") {
		t.Fatalf("want 'add Austria – E-Control': %v", err)
	}
	// with the Austrian profile it answers, and an empty answer names the country
	UpdatePriceProfiles([]db.PriceProfile{
		{ID: "de", Name: "Germany", Kind: "tankerkoenig", URL: tk.URL + "/json", APIKey: "good-key"},
		{ID: "at", Name: "Austria", Kind: "econtrol", URL: ec.URL + "/sprit/1.0"}})
	res, err = NearbyStations(u.ID, &v, 47.07, 15.44, 2, "")
	if err != nil || res.Profile != "at" || res.Country != "Austria" {
		t.Fatalf("in Graz Austria: %+v %v", res, err)
	}
	// a country without any source
	if _, err = NearbyStations(u.ID, &v, 41.9, 12.5, 2, ""); err == nil || !strings.Contains(err.Error(), "Italy") {
		t.Fatalf("want 'no station prices for Italy': %v", err)
	}
	// unknown country (sea, Nominatim down): every profile in order, as before
	res, err = NearbyStations(u.ID, &v, 50.1, 8.76, 2, "")
	if err != nil || res.Profile != "de" || res.Country != "" {
		t.Fatalf("unknown country: all profiles: %+v %v", res, err)
	}
	// a chosen profile: no country check
	res, err = NearbyStations(u.ID, &v, 47.07, 15.44, 2, "de")
	if err != nil || res.Profile != "de" {
		t.Fatalf("chosen profile is asked: %+v %v", res, err)
	}
}

// Austria, Slovenia, Croatia, France, Portugal and Italy need no key: they work without any profile, in their
// country; a profile of the same kind replaces the built-in one; Germany still needs its key
func TestBuiltinSources(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 43)
	ec, sihr, geo := fakeEControl(t), fakeSIHR(t), fakeNominatim(t)
	defer ec.Close()
	defer sihr.Close()
	defer geo.Close()
	GeocodeURL, BuiltinSources = geo.URL, true
	countryCache = map[string][2]string{}
	oldEC, oldSI := priceKinds["econtrol"], priceKinds["goriva"]
	priceKinds["econtrol"], priceKinds["goriva"] = ec.URL+"/sprit/1.0", sihr.URL+"/api/v1"
	defer func() { priceKinds["econtrol"], priceKinds["goriva"], BuiltinSources = oldEC, oldSI, false }()
	clearStationCache()
	v.FuelGrade = "e10,e5,diesel"

	res, err := NearbyStations(u.ID, &v, 46.05, 14.5, 2, "") // no profiles at all
	if err != nil || res.Profile != "builtin-goriva" || res.ProfileName != "Slovenia – goriva.si" || len(res.Stations) == 0 {
		t.Fatalf("Slovenia without a profile: %+v %v", res, err)
	}
	res, err = NearbyStations(u.ID, &v, 47.07, 15.44, 2, "")
	if err != nil || res.Profile != "builtin-econtrol" || len(res.Stations) == 0 {
		t.Fatalf("Austria without a profile: %+v %v", res, err)
	}
	// Italy is built in too (a fake that's down here: no real download in tests)
	down := httptest.NewServer(http.NotFoundHandler())
	defer down.Close()
	oldIT := priceKinds["italy"]
	priceKinds["italy"] = down.URL
	defer func() { priceKinds["italy"] = oldIT }()
	italyList = countryList{}
	if _, err = NearbyStations(u.ID, &v, 41.9, 12.5, 2, ""); err == nil || !strings.Contains(err.Error(), "Italy – MIMIT") {
		t.Fatalf("Italy asks its built-in source: %v", err)
	}
	// the list shows them (for the switch), a same-kind profile replaces the built-in one
	names := func() (out []string) {
		for _, p := range PublicAvailableProfiles(u.ID) {
			out = append(out, p.ID)
		}
		return
	}
	if got := strings.Join(names(), ","); got != "builtin-econtrol,builtin-goriva,builtin-mzoe,builtin-france,builtin-portugal,builtin-italy,builtin-spain" {
		t.Fatalf("built-ins: %s", got)
	}
	UpdateUserPriceProfiles(u.ID, []db.PriceProfile{{Name: "My SI", Kind: "goriva", URL: sihr.URL + "/api/v1"}})
	if got := names(); len(got) != 7 || strings.Contains(strings.Join(got, ","), "builtin-goriva") {
		t.Fatalf("own Slovenia profile replaces the built-in: %v", got)
	}
}

// a detection with a position keeps the price of the station it was made at, at that moment
func TestDetectionTakesStationPriceAtCreation(t *testing.T) {
	setupDB(t)
	u, v := mkUserVehicle(t, "", 43)
	var calls int32
	srv := fakeTankerkoenig(t, &calls)
	defer srv.Close()
	if err := UpdatePriceProfiles([]db.PriceProfile{{ID: "c1", Name: "My TK", Kind: "custom", URL: srv.URL + "/json", APIKey: "good-key"}}); err != nil {
		t.Fatal(err)
	}
	db.DB.Model(&v).Updates(map[string]interface{}{"fuel_type": db.PETROL, "fuel_grade": "e5"})
	lat, lng := 50.1, 8.75
	res, err := CreateDetection(u.ID, v.ID, models.CreateDetectionRequest{OdoReading: 100, FuelQuantity: f32(30), Lat: &lat, Lng: &lng})
	if err != nil {
		t.Fatal(err)
	}
	d := res.Detection
	if d.PerUnitPrice == nil || *d.PerUnitPrice != float32(1.769) || d.Station != "Freie Tankstelle, Hafen, 63067 Offenbach" {
		t.Fatalf("want the station 300 m away (b, e5 1.769), got %q %v", d.Station, d.PerUnitPrice)
	}
}
