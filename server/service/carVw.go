package service

// VW Group EU Data Act portal (Volkswagen, Audi, Škoda, SEAT, CUPRA), free for the owner. The user turns on a
// continuous data request (15 minutes, "All Data") for the car on the portal first; hammond logs in with the
// brand ID like a browser and downloads the newest dataset (a ZIP with JSON). Not live: a new dataset every
// 15 minutes at best, often later while the car sleeps, the first one can take hours.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akhilrex/hammond/db"
	"golang.org/x/net/html"
)

// OIDC clients of the portal per brand (the portal's own, as its login page uses them)
var vwBrands = map[string]struct{ clientID, state string }{
	"volkswagen": {"9b58543e-1c15-4193-91d5-8a14145bebb0@apps_vw-dilab_com", "VOLKSWAGEN_PASSENGER_CARS"},
	"audi":       {"cc29b87a-5e9a-4362-aecf-5adea6b01bbb@apps_vw-dilab_com", "AUDI"},
	"skoda":      {"3ea88bf9-1d4e-4a68-b3ad-4098c1f1d246@apps_vw-dilab_com", "SKODA"},
	"seat":       {"f85e5b69-e3b2-43aa-9c0d-1b7d0e0b576f@apps_vw-dilab_com", "SEAT"},
	"cupra":      {"f85e5b69-e3b2-43aa-9c0d-1b7d0e0b576f@apps_vw-dilab_com", "CUPRA"},
}

const vwUserAgent = "hammond (EU Data Act)"

func vwPortal() string { return carURL("VW_PORTAL", "https://eu-data-act.vwgroup-datahub.com") }

// the redirect URI registered for the portal's clients is still on the old host
func vwLegacyPortal() string {
	return carURL("VW_LEGACY", "https://eu-data-act.drivesomethinggreater.com")
}

type vwSession struct {
	client *http.Client // follows redirects
	manual *http.Client // same cookies, doesn't follow (login chain)
	ok     bool
}

var (
	vwMu       sync.Mutex // one portal call at a time (timer + "Fetch now" + connect)
	vwSessions = map[string]*vwSession{}
)

func newVwSession() *vwSession {
	jar, _ := cookiejar.New(nil)
	return &vwSession{
		client: &http.Client{Jar: jar, Timeout: 30 * time.Second},
		manual: &http.Client{Jar: jar, Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (s *vwSession) do(c *http.Client, method, u string, form url.Values, headers map[string]string) (*http.Response, []byte, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", vwUserAgent)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("VW portal not reachable: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	return resp, b, nil
}

// ---------- login (identity.vwgroup.io, as the browser does it) ----------

var (
	vwCsrfRe       = regexp.MustCompile(`csrf_token\s*[:=]\s*['"]([^'"]+)['"]`)
	errVwTransient = errors.New("VW sign-in is not available right now, trying again later")
)

// vwForm: the first form's hidden inputs + action, plus what the JS templateModel holds (hmac, relayState)
func vwForm(page []byte) (map[string]string, string, string) {
	fields, action := map[string]string{}, ""
	z := html.NewTokenizer(bytes.NewReader(page))
	inForm := false
loop:
	for {
		switch z.Next() {
		case html.ErrorToken:
			break loop
		case html.StartTagToken, html.SelfClosingTagToken:
			t := z.Token()
			attr := map[string]string{}
			for _, a := range t.Attr {
				attr[a.Key] = a.Val
			}
			if t.Data == "form" && action == "" && !inForm {
				inForm, action = true, attr["action"]
			} else if t.Data == "input" && inForm && attr["name"] != "" {
				fields[attr["name"]] = attr["value"]
			}
		case html.EndTagToken:
			if t := z.Token(); t.Data == "form" && inForm {
				break loop
			}
		}
	}
	model := vwTemplateModel(page)
	for _, k := range []string{"hmac", "relayState"} {
		if v, ok := model[k].(string); ok && v != "" {
			fields[k] = v
		}
	}
	if m := vwCsrfRe.FindSubmatch(page); m != nil && fields["_csrf"] == "" {
		fields["_csrf"] = string(m[1])
	}
	errText := ""
	switch e := model["error"].(type) {
	case string:
		errText = e
	case map[string]interface{}:
		errText = fmt.Sprint(e["text"])
	}
	return fields, action, errText
}

// vwTemplateModel: window._IDK = { templateModel: {...} } in the sign-in pages
func vwTemplateModel(page []byte) map[string]interface{} {
	i := bytes.Index(page, []byte("templateModel"))
	if i < 0 {
		return nil
	}
	start := bytes.IndexByte(page[i:], '{')
	if start < 0 {
		return nil
	}
	start += i
	depth := 0
	for j := start; j < len(page); j++ {
		switch page[j] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				var m map[string]interface{}
				json.Unmarshal(page[start:j+1], &m)
				return m
			}
		}
	}
	return nil
}

func vwIsCallback(u *url.URL) bool {
	for _, base := range []string{vwPortal(), vwLegacyPortal()} {
		if b, _ := url.Parse(base); b != nil && b.Host == u.Host && strings.HasPrefix(u.Path, "/services/callbacklogin") {
			return true
		}
	}
	return false
}

func (s *vwSession) login(brand, email, password string) error {
	b, ok := vwBrands[brand]
	if !ok {
		return fmt.Errorf("unknown brand %q", brand)
	}
	q := url.Values{"client_id": {b.clientID}, "response_type": {"code"}, "scope": {"openid cars profile"},
		"state": {"de__en__" + b.state}, "redirect_uri": {vwLegacyPortal() + "/login"}, "prompt": {"login"}}
	resp, page, err := s.do(s.client, "GET", carURL("VW_IDENTITY", "https://identity.vwgroup.io")+"/oidc/v1/authorize?"+q.Encode(), nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 500 || resp.StatusCode == 404 || resp.StatusCode == 429 {
		return errVwTransient
	}
	// 1. e-mail
	signin := resp.Request.URL
	fields, action, _ := vwForm(page)
	if fields["hmac"] == "" || fields["_csrf"] == "" {
		return errors.New("VW sign-in page changed (no login form found)")
	}
	fields["email"] = email
	resp, page, err = s.do(s.client, "POST", signin.ResolveReference(mustURL(action)).String(), vwValues(fields), map[string]string{"Referer": signin.String()})
	if err != nil {
		return err
	}
	if resp.StatusCode >= 500 || resp.StatusCode == 404 || resp.StatusCode == 429 {
		return errVwTransient
	}
	// 2. password (posted to the clean URL: relayState is in the body, twice = HTTP 400)
	auth := resp.Request.URL
	fields, action, errText := vwForm(page)
	if fields["hmac"] == "" || fields["_csrf"] == "" {
		if errText != "" {
			return errors.New("VW sign-in: " + errText)
		}
		return errors.New("VW sign-in didn't ask for the password: check the e-mail address")
	}
	fields["email"], fields["password"] = email, password
	target := *auth
	target.RawQuery = ""
	if action != "" {
		target = *auth.ResolveReference(mustURL(action))
	}
	// 3. follow the redirects by hand up to the portal's callback, which sets the session cookie
	next, method, form, referer := target.String(), "POST", vwValues(fields), auth.String()
	for hop := 0; hop < 10; hop++ {
		resp, page, err = s.do(s.manual, method, next, form, map[string]string{"Referer": referer})
		if err != nil {
			return err
		}
		u := resp.Request.URL
		if vwIsCallback(u) {
			if resp.StatusCode >= 400 {
				return errVwTransient
			}
			for _, c := range s.client.Jar.Cookies(u) {
				if c.Name == "access_token" && c.Value != "" {
					s.ok = true
					return nil
				}
			}
			return errors.New("VW portal login didn't start a session")
		}
		loc := resp.Header.Get("Location")
		if (resp.StatusCode != 301 && resp.StatusCode != 302 && resp.StatusCode != 303) || loc == "" {
			if resp.StatusCode >= 500 || resp.StatusCode == 404 || resp.StatusCode == 429 {
				return errVwTransient
			}
			if _, _, e := vwForm(page); e != "" {
				return errors.New("VW sign-in: " + e)
			}
			return errors.New("VW login failed: check e-mail and password (and that you accepted the portal's terms once in the browser)")
		}
		referer, next, method, form = u.String(), u.ResolveReference(mustURL(loc)).String(), "GET", nil
	}
	return errors.New("VW login: too many redirects")
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		return &url.URL{}
	}
	return u
}

func vwValues(m map[string]string) url.Values {
	v := url.Values{}
	for k, x := range m {
		v.Set(k, x)
	}
	return v
}

// vwGet: portal JSON/bytes, logging in (again) when needed
func vwGet(a *db.CarAccount, path string, headers map[string]string) ([]byte, error) {
	s := vwSessions[a.ID]
	if s == nil {
		s = newVwSession()
		vwSessions[a.ID] = s
	}
	for try := 0; try < 2; try++ {
		if !s.ok {
			if err := s.login(a.Brand, a.Login, a.Password); err != nil {
				return nil, err
			}
		}
		resp, body, err := s.do(s.client, "GET", vwPortal()+path, nil, headers)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			s.ok = false
			continue
		}
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("VW portal %s: HTTP %d", strings.SplitN(path, "/vehicles/", 2)[0], resp.StatusCode)
		}
		return body, nil
	}
	return nil, errors.New("VW portal refused the session after a new login")
}

// vwVins: VINs anywhere in the consent list (its shape isn't documented)
func vwVins(a *db.CarAccount) ([]string, error) {
	body, err := vwGet(a, "/proxy_api/consent/me/vehicles?viewPosition=FRONT_LEFT", nil)
	if err != nil {
		return nil, err
	}
	var doc interface{}
	if json.Unmarshal(body, &doc) != nil {
		return nil, errors.New("VW portal sent no vehicle list")
	}
	seen, vins := map[string]bool{}, []string{}
	var walk func(interface{})
	walk = func(n interface{}) {
		switch x := n.(type) {
		case map[string]interface{}:
			for _, k := range []string{"vin", "vehicleIdentificationNumber"} {
				if v, ok := x[k].(string); ok && len(v) == 17 && !seen[v] {
					seen[v] = true
					vins = append(vins, v)
				}
			}
			for _, v := range x {
				walk(v)
			}
		case []interface{}:
			for _, v := range x {
				walk(v)
			}
		}
	}
	walk(doc)
	return vins, nil
}

// VwConnect: checks the login, lists the cars, saves the account
func VwConnect(userID, brand, email, password string, pollMinutes int, minIncrease float32) (*db.CarAccount, error) {
	vwMu.Lock()
	defer vwMu.Unlock()
	email = strings.TrimSpace(email)
	if email == "" || password == "" {
		return nil, errors.New("e-mail and password of your brand ID needed")
	}
	a := db.CarAccount{UserID: userID, Provider: "vw", Brand: brand, Login: email, Password: password,
		PollMinutes: max(pollMinutes, 15), MinIncrease: minIncrease, Links: map[string]string{}}
	if a.MinIncrease <= 0 {
		a.MinIncrease = 10
	}
	s := newVwSession()
	if err := s.login(brand, email, password); err != nil {
		return nil, err
	}
	a.ID = "new"
	vwSessions["new"] = s
	vins, err := vwVins(&a)
	delete(vwSessions, "new")
	if err != nil {
		return nil, err
	}
	if len(vins) == 0 {
		return nil, errors.New("no car on this account in the EU Data Act portal: connect it there first")
	}
	var old db.CarAccount
	db.DB.Where("user_id = ? AND provider = ? AND login = ? AND brand = ?", userID, "vw", email, brand).Limit(1).Find(&old)
	a.ID, a.Vins = old.ID, vins
	if old.ID != "" {
		a.Links, a.CreatedAt = old.Links, old.CreatedAt
	}
	if err := db.DB.Save(&a).Error; err != nil {
		return nil, err
	}
	vwSessions[a.ID] = s
	return &a, nil
}

type vwPoint struct {
	Key   string `json:"key"`
	Field string `json:"dataFieldName"`
	Value string `json:"value"`
}

// vwPoll: newest dataset of every linked VIN
func vwPoll(a *db.CarAccount) error {
	vwMu.Lock()
	defer vwMu.Unlock()
	var errs []string
	for vin, vid := range a.Links {
		if vid == "" {
			continue
		}
		if err := vwPollVin(a, vin); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func vwPollVin(a *db.CarAccount, vin string) error {
	body, err := vwGet(a, "/proxy_api/euda-apim/datarequest/vehicles/"+vin+"/metadata/partial", nil)
	if err != nil {
		return err
	}
	var meta map[string]interface{}
	json.Unmarshal(body, &meta)
	id, _ := meta["Identifier"].(string)
	if id == "" {
		id, _ = meta["identifier"].(string)
	}
	if id == "" {
		return errors.New("no continuous data request for " + vin + " on the EU Data Act portal")
	}
	base := "/proxy_api/euda-apim/datadelivery/vehicles/" + vin + "/" + id
	body, err = vwGet(a, base+"/list", map[string]string{"type": "partial"})
	if err != nil {
		return err
	}
	var files []struct {
		Name      string `json:"name"`
		CreatedOn string `json:"createdOn"`
	}
	if json.Unmarshal(body, &files) != nil {
		var wrapped struct {
			Files []struct {
				Name      string `json:"name"`
				CreatedOn string `json:"createdOn"`
			} `json:"files"`
		}
		json.Unmarshal(body, &wrapped)
		files = wrapped.Files
	}
	newest := ""
	sort.Slice(files, func(i, j int) bool { return files[i].CreatedOn < files[j].CreatedOn })
	for _, f := range files {
		if f.Name != "" && !strings.HasSuffix(f.Name, "_no_content_found.zip") {
			newest = f.Name
		}
	}
	if newest == "" {
		return nil // nothing yet: the first dataset can take hours
	}
	raw, err := vwGet(a, base+"/download", map[string]string{"filename": newest, "type": "partial"})
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return fmt.Errorf("VW dataset %s is not a ZIP", newest)
	}
	for _, f := range zr.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), ".json") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		data, _ := io.ReadAll(io.LimitReader(rc, 20<<20))
		rc.Close()
		var ds struct {
			Data []vwPoint `json:"Data"`
		}
		if err := json.Unmarshal(data, &ds); err != nil {
			return fmt.Errorf("VW dataset %s: %v", newest, err)
		}
		fuel, soc, odo, at := vwDataset(ds.Data)
		carReading(a, vin, fuel, soc, odo, at)
		return nil
	}
	return fmt.Errorf("VW dataset %s without JSON", newest)
}

// vwDataset: fuel %, battery %, odometer and when the car sent them, from a dataset's points.
// ponytail: "mileage.value" appears several times (other distances too): the largest is the odometer
func vwDataset(points []vwPoint) (fuel, soc *float32, odo *float64, at time.Time) {
	at = time.Now()
	pct := func(v string) *float32 {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 32)
		if err != nil || f < 0 || f > 100 {
			return nil
		}
		p := float32(f)
		return &p
	}
	var captured time.Time
	for _, p := range points {
		switch p.Field {
		case "fuel_level_current_level":
			if fuel == nil {
				fuel = pct(p.Value)
			}
		case "state_of_charge", "battery_state_report.soc":
			if soc == nil {
				soc = pct(p.Value)
			}
		case "mileage", "mileage.value":
			if f, err := strconv.ParseFloat(strings.TrimSpace(p.Value), 64); err == nil && f > 0 && (odo == nil || f > *odo) {
				odo = &f
			}
		case "car_captured_time":
			if t, err := time.Parse(time.RFC3339, p.Value); err == nil && t.After(captured) {
				captured = t
			}
		}
	}
	if !captured.IsZero() {
		at = captured
	}
	return
}
