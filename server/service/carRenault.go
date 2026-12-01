package service

// Renault / Dacia / Alpine (My Renault app's API, unofficial, as the hacf-fr renault-api library behind
// Home Assistant's Renault integration uses it). Login: Gigya with e-mail + password, often with a code sent
// by e-mail (two-factor); hammond keeps only Gigya's login token, not the password. Data: Kamereon "cockpit"
// (odometer, fuel in litres → % with the vehicle's tank size) and "battery-status" (electric).
// ponytail: EU accounts only (one Gigya/Kamereon region); AU/US keys differ, add when someone asks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/akhilrex/hammond/db"
)

const (
	gigyaKey     = "3_VgdkgtIRH3AdHvJm-cjV2ug2EFE0lxt0IJzMC4MFqZjFpn_GYFXVdNZ19L7wZX0N"
	kamereonKey  = "YjkKtHmGfaceeuExUDKGxrLZGGvtVS0J"
	gigyaTFACode = 403101 // login needs the two-factor code
	gigyaBadPass = 403042
)

var renaultHTTP = &http.Client{Timeout: 20 * time.Second}

func gigyaURL() string { return carURL("RENAULT_GIGYA", "https://accounts.eu1.gigya.com") }
func kamereonURL() string {
	return carURL("RENAULT_KAMEREON", "https://api-wired-prod-1-euw1.wrd-aws.com")
}

type gigyaError struct {
	code int
	msg  string
	reg  string
}

func (e *gigyaError) Error() string { return fmt.Sprintf("Renault login: %s (%d)", e.msg, e.code) }

// gigya: a Gigya call (POST form or GET query); errors come as errorCode in an HTTP 200 body
func gigya(method, path string, params url.Values, device map[string]string) (map[string]interface{}, *http.Response, error) {
	params.Set("ApiKey", gigyaKey)
	u := gigyaURL() + path
	var body io.Reader
	if method == "GET" {
		u += "?" + params.Encode()
	} else {
		body = strings.NewReader(params.Encode())
	}
	req, _ := http.NewRequest(method, u, body)
	if method != "GET" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range device {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	resp, err := renaultHTTP.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("Renault not reachable: %v", err)
	}
	defer resp.Body.Close()
	var m map[string]interface{}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return nil, resp, fmt.Errorf("Renault login answered HTTP %d without data", resp.StatusCode)
	}
	if code, _ := m["errorCode"].(float64); code != 0 {
		msg, _ := m["errorDetails"].(string)
		if msg == "" {
			msg, _ = m["errorMessage"].(string)
		}
		reg, _ := m["regToken"].(string)
		return m, resp, &gigyaError{code: int(code), msg: msg, reg: reg}
	}
	return m, resp, nil
}

func jstr(m map[string]interface{}, path ...string) string {
	var cur interface{} = m
	for _, p := range path {
		mm, ok := cur.(map[string]interface{})
		if !ok {
			return ""
		}
		cur = mm[p]
	}
	s, _ := cur.(string)
	return s
}

// ---------- connect (with the e-mail code when Renault asks for it) ----------

type renaultPending struct {
	email, password, country, regToken, assertion, phv string
	device                                             map[string]string
	pollMinutes                                        int
	minIncrease                                        float32
}

var (
	renaultMu      sync.Mutex
	renaultWaiting = map[string]*renaultPending{} // by user id: waiting for the e-mail code
)

type RenaultConnectResult struct {
	Status  string         `json:"status"` // "done" | "code" (enter the code sent to Email)
	Email   string         `json:"email"`  // obfuscated, e.g. e***@example.com
	Account *db.CarAccount `json:"account,omitempty"`
}

func RenaultConnect(userID, email, password, country string, pollMinutes int, minIncrease float32) (*RenaultConnectResult, error) {
	email, country = strings.TrimSpace(email), strings.ToUpper(strings.TrimSpace(country))
	if email == "" || password == "" || len(country) != 2 {
		return nil, errors.New("e-mail, password and the country of your My Renault account needed")
	}
	p := &renaultPending{email: email, password: password, country: country, pollMinutes: pollMinutes, minIncrease: minIncrease}
	// device ids: Gigya remembers this "device" after the code, so later logins need none (about 30 days)
	var old db.CarAccount
	db.DB.Where("user_id = ? AND provider = ? AND login = ?", userID, "renault", email).Limit(1).Find(&old)
	if old.Extra["gmid"] != "" {
		p.device = map[string]string{"gmid": old.Extra["gmid"], "ucid": old.Extra["ucid"]}
	} else {
		_, resp, _ := gigya("GET", "/accounts.webSdkBootstrap", url.Values{}, nil)
		p.device = map[string]string{}
		if resp != nil {
			for _, c := range resp.Cookies() {
				if c.Name == "gmid" || c.Name == "ucid" {
					p.device[c.Name] = c.Value
				}
			}
		}
	}
	m, _, err := gigya("POST", "/accounts.login", url.Values{"loginID": {email}, "password": {password}}, p.device)
	var ge *gigyaError
	switch {
	case errors.As(err, &ge) && ge.code == gigyaBadPass:
		return nil, errors.New("Renault: wrong e-mail or password")
	case errors.As(err, &ge) && ge.code == gigyaTFACode && ge.reg != "":
		p.regToken = ge.reg
		return renaultSendCode(userID, p)
	case err != nil:
		return nil, err
	}
	a, err := renaultFinish(userID, p, jstr(m, "sessionInfo", "cookieValue"))
	if err != nil {
		return nil, err
	}
	return &RenaultConnectResult{Status: "done", Account: a}, nil
}

func renaultSendCode(userID string, p *renaultPending) (*RenaultConnectResult, error) {
	q := url.Values{"regToken": {p.regToken}, "provider": {"gigyaEmail"}, "mode": {"verify"}}
	for k, v := range p.device {
		q.Set(k, v)
	}
	m, _, err := gigya("GET", "/accounts.tfa.initTFA", q, p.device)
	if err != nil {
		return nil, err
	}
	p.assertion = jstr(m, "gigyaAssertion")
	m, _, err = gigya("GET", "/accounts.tfa.email.getEmails", url.Values{"gigyaAssertion": {p.assertion}}, p.device)
	if err != nil {
		return nil, err
	}
	emails, _ := m["emails"].([]interface{})
	if len(emails) == 0 {
		return nil, errors.New("Renault wants a login code but the account has no e-mail for it")
	}
	first, _ := emails[0].(map[string]interface{})
	m, _, err = gigya("GET", "/accounts.tfa.email.sendVerificationCode",
		url.Values{"gigyaAssertion": {p.assertion}, "emailID": {jstr(first, "id")}}, p.device)
	if err != nil {
		return nil, err
	}
	p.phv = jstr(m, "phvToken")
	renaultMu.Lock()
	renaultWaiting[userID] = p
	renaultMu.Unlock()
	return &RenaultConnectResult{Status: "code", Email: jstr(first, "obfuscated")}, nil
}

// RenaultCode: the code from the e-mail; finishes the login started by RenaultConnect
func RenaultCode(userID, code string) (*RenaultConnectResult, error) {
	renaultMu.Lock()
	p := renaultWaiting[userID]
	renaultMu.Unlock()
	if p == nil {
		return nil, errors.New("no Renault login waiting for a code: connect again")
	}
	m, _, err := gigya("GET", "/accounts.tfa.email.completeVerification", url.Values{"gigyaAssertion": {p.assertion},
		"phvToken": {p.phv}, "code": {strings.TrimSpace(code)}}, p.device)
	if err != nil {
		return nil, errors.New("Renault didn't accept the code (wrong or expired)")
	}
	if _, _, err := gigya("GET", "/accounts.tfa.finalizeTFA", url.Values{"gigyaAssertion": {p.assertion},
		"providerAssertion": {jstr(m, "providerAssertion")}, "regToken": {p.regToken}, "tempDevice": {"false"}}, p.device); err != nil {
		return nil, err
	}
	m, _, err = gigya("POST", "/accounts.login", url.Values{"loginID": {p.email}, "password": {p.password}}, p.device)
	if err != nil {
		return nil, err
	}
	renaultMu.Lock()
	delete(renaultWaiting, userID)
	renaultMu.Unlock()
	a, err := renaultFinish(userID, p, jstr(m, "sessionInfo", "cookieValue"))
	if err != nil {
		return nil, err
	}
	return &RenaultConnectResult{Status: "done", Account: a}, nil
}

// renaultFinish: person → My Renault account → its cars; saves the account (keeps links of an earlier one)
func renaultFinish(userID string, p *renaultPending, loginToken string) (*db.CarAccount, error) {
	if loginToken == "" {
		return nil, errors.New("Renault login gave no session")
	}
	m, _, err := gigya("POST", "/accounts.getAccountInfo", url.Values{"login_token": {loginToken}}, nil)
	if err != nil {
		return nil, err
	}
	personID := jstr(m, "data", "personId")
	a := db.CarAccount{UserID: userID, Provider: "renault", Brand: "renault", Login: p.email, RefreshToken: loginToken,
		PollMinutes: max(p.pollMinutes, 15), MinIncrease: p.minIncrease, Links: map[string]string{},
		Extra: map[string]string{"country": p.country, "gmid": p.device["gmid"], "ucid": p.device["ucid"]}}
	if a.MinIncrease <= 0 {
		a.MinIncrease = 10
	}
	var person struct {
		Accounts []struct {
			AccountID     string `json:"accountId"`
			AccountType   string `json:"accountType"`
			AccountStatus string `json:"accountStatus"`
		} `json:"accounts"`
	}
	if err := renaultGet(&a, "/commerce/v1/persons/"+personID, &person); err != nil {
		return nil, err
	}
	for _, acc := range person.Accounts {
		if (acc.AccountType == "MYRENAULT" || acc.AccountType == "MYDACIA") && acc.AccountStatus != "INACTIVE" {
			a.Extra["account"] = acc.AccountID
			break
		}
	}
	if a.Extra["account"] == "" {
		return nil, errors.New("no My Renault / My Dacia account found for this login")
	}
	var vehicles struct {
		VehicleLinks []struct {
			Vin string `json:"vin"`
		} `json:"vehicleLinks"`
	}
	if err := renaultGet(&a, "/commerce/v1/accounts/"+a.Extra["account"]+"/vehicles", &vehicles); err != nil {
		return nil, err
	}
	for _, v := range vehicles.VehicleLinks {
		a.Vins = append(a.Vins, v.Vin)
	}
	var old db.CarAccount
	db.DB.Where("user_id = ? AND provider = ? AND login = ?", userID, "renault", p.email).Limit(1).Find(&old)
	if old.ID != "" {
		a.ID, a.CreatedAt, a.Links = old.ID, old.CreatedAt, old.Links
		if a.Links == nil {
			a.Links = map[string]string{}
		}
	}
	return &a, db.DB.Save(&a).Error
}

// ---------- data ----------

var (
	renaultJWTMu sync.Mutex
	renaultJWTs  = map[string]struct { // by login token
		jwt string
		at  time.Time
	}{}
)

// renaultJWT: Kamereon wants a Gigya JWT (15 minutes) made from the long-lived login token
func renaultJWT(a *db.CarAccount) (string, error) {
	renaultJWTMu.Lock()
	defer renaultJWTMu.Unlock()
	if j, ok := renaultJWTs[a.RefreshToken]; ok && time.Since(j.at) < 10*time.Minute {
		return j.jwt, nil
	}
	m, _, err := gigya("POST", "/accounts.getJWT", url.Values{"login_token": {a.RefreshToken},
		"fields": {"data.personId,data.gigyaDataCenter"}, "expiration": {"900"}}, nil)
	if err != nil {
		return "", fmt.Errorf("%v: log in again (Settings → Car connections)", err)
	}
	jwt := jstr(m, "id_token")
	renaultJWTs[a.RefreshToken] = struct {
		jwt string
		at  time.Time
	}{jwt, time.Now()}
	return jwt, nil
}

func renaultGet(a *db.CarAccount, path string, out interface{}) error {
	jwt, err := renaultJWT(a)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest("GET", kamereonURL()+path+"?country="+url.QueryEscape(a.Extra["country"]), nil)
	req.Header.Set("Content-type", "application/vnd.api+json")
	req.Header.Set("apikey", kamereonKey)
	req.Header.Set("x-gigya-id_token", jwt)
	resp, err := renaultHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("Renault not reachable: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Renault %s: HTTP %d", path[strings.LastIndex(path, "/")+1:], resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func renaultPoll(a *db.CarAccount) error {
	var errs []string
	for vin, vid := range a.Links {
		if vid == "" {
			continue
		}
		var v db.Vehicle
		if db.DB.Where("id = ?", vid).Limit(1).Find(&v); v.ID == "" {
			continue
		}
		car := "/commerce/v1/accounts/" + a.Extra["account"] + "/kamereon/kca/car-adapter/"
		var cockpit struct {
			Data struct {
				Attributes struct {
					FuelQuantity *float64 `json:"fuelQuantity"` // litres
					TotalMileage *float64 `json:"totalMileage"`
				} `json:"attributes"`
			} `json:"data"`
		}
		if err := renaultGet(a, car+"v1/cars/"+vin+"/cockpit", &cockpit); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		var fuel, soc *float32
		if q := cockpit.Data.Attributes.FuelQuantity; q != nil && v.TankCapacity > 0 {
			p := float32(min(*q/float64(v.TankCapacity)*100, 100))
			fuel = &p
		}
		at := time.Now()
		if v.FuelType == db.ELECTRIC {
			var bat struct {
				Data struct {
					Attributes struct {
						Timestamp    *time.Time `json:"timestamp"`
						BatteryLevel *float32   `json:"batteryLevel"`
					} `json:"attributes"`
				} `json:"data"`
			}
			if err := renaultGet(a, car+"v2/cars/"+vin+"/battery-status", &bat); err != nil {
				errs = append(errs, err.Error())
			} else {
				soc = bat.Data.Attributes.BatteryLevel
				if t := bat.Data.Attributes.Timestamp; t != nil {
					at = *t
				}
			}
		}
		carReading(a, vin, fuel, soc, cockpit.Data.Attributes.TotalMileage, at)
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}
