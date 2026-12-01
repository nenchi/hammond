package service

// Toyota / Lexus Europe (MyToyota app's API, unofficial, as the pytoyoda library behind the ha_toyota Home
// Assistant integration uses it). Login: ForgeRock callbacks with e-mail + password → OAuth code → tokens;
// the password is kept because Toyota's refresh token runs out and a full login is the fallback (like the
// library does). Data: /v3/telemetry (odometer, fuel %, battery %), every 15 minutes or more.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/akhilrex/hammond/db"
	"github.com/google/uuid"
)

const (
	toyotaAppVersion = "2.14.0"
	toyotaAPIKey     = "tTZipv6liF74PwMfk9Ed68AQ0bISswwf3iHQdqcF"
	toyotaRedirect   = "com.toyota.oneapp:/oauth2Callback"
	toyotaBasicAuth  = "basic b25lYXBwOm9uZWFwcA==" // oneapp:oneapp
)

var toyotaHTTP = &http.Client{Timeout: 20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func toyotaLogin() string { return carURL("TOYOTA_AUTH", "https://b2c-login.toyota-europe.com") }
func toyotaAPI() string {
	return carURL("TOYOTA_API", "https://ctpa-oneapi.tceu-ctp-prd.toyotaconnectedeurope.io")
}

type toyotaTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// toyotaAuthenticate: e-mail + password through the ForgeRock callbacks, then the OAuth code for tokens
func toyotaAuthenticate(email, password string) (*toyotaTokens, error) {
	realm := toyotaLogin() + "/json/realms/root/realms/tme/authenticate?authIndexType=service&authIndexValue=oneapp"
	data := map[string]interface{}{}
	tokenID := ""
	for i := 0; i < 10 && tokenID == ""; i++ {
		if cbs, ok := data["callbacks"].([]interface{}); ok {
			for _, c := range cbs {
				cb, _ := c.(map[string]interface{})
				out := toyotaCbValue(cb, "output")
				switch {
				case cb["type"] == "NameCallback" && out == "User Name":
					toyotaCbSet(cb, email)
				case cb["type"] == "PasswordCallback":
					toyotaCbSet(cb, password)
				case cb["type"] == "TextOutputCallback" && out == "User Not Found":
					return nil, errors.New("Toyota: no account with this e-mail")
				}
			}
		}
		body, _ := json.Marshal(data)
		resp, err := toyotaHTTP.Post(realm, "application/json", strings.NewReader(string(body)))
		if err != nil {
			return nil, fmt.Errorf("Toyota not reachable: %v", err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, errors.New("Toyota: wrong e-mail or password")
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("Toyota login: HTTP %d", resp.StatusCode)
		}
		data = map[string]interface{}{}
		json.Unmarshal(raw, &data)
		tokenID, _ = data["tokenId"].(string)
	}
	if tokenID == "" {
		return nil, errors.New("Toyota login didn't finish (the login steps changed?)")
	}
	req, _ := http.NewRequest("GET", toyotaLogin()+"/oauth2/realms/root/realms/tme/authorize?client_id=oneapp&scope=openid+profile+write"+
		"&response_type=code&redirect_uri="+url.QueryEscape(toyotaRedirect)+"&code_challenge=plain&code_challenge_method=plain", nil)
	req.Header.Set("Cookie", "iPlanetDirectoryPro="+tokenID)
	resp, err := toyotaHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Toyota not reachable: %v", err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc == nil || loc.Query().Get("code") == "" {
		return nil, fmt.Errorf("Toyota authorization failed (HTTP %d)", resp.StatusCode)
	}
	return toyotaToken(url.Values{"code": {loc.Query().Get("code")}, "grant_type": {"authorization_code"}})
}

func toyotaCbValue(cb map[string]interface{}, key string) string {
	list, _ := cb[key].([]interface{})
	if len(list) == 0 {
		return ""
	}
	m, _ := list[0].(map[string]interface{})
	s, _ := m["value"].(string)
	return s
}

func toyotaCbSet(cb map[string]interface{}, v string) {
	if list, _ := cb["input"].([]interface{}); len(list) > 0 {
		if m, ok := list[0].(map[string]interface{}); ok {
			m["value"] = v
		}
	}
}

func toyotaToken(form url.Values) (*toyotaTokens, error) {
	form.Set("client_id", "oneapp")
	form.Set("redirect_uri", toyotaRedirect)
	form.Set("code_verifier", "plain")
	req, _ := http.NewRequest("POST", toyotaLogin()+"/oauth2/realms/root/realms/tme/access_token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", toyotaBasicAuth)
	resp, err := toyotaHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Toyota not reachable: %v", err)
	}
	defer resp.Body.Close()
	var t toyotaTokens
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil || resp.StatusCode != http.StatusOK || t.AccessToken == "" {
		return nil, fmt.Errorf("Toyota token: HTTP %d", resp.StatusCode)
	}
	return &t, nil
}

// toyotaUUID: the account id inside the id token (the API wants it in headers)
func toyotaUUID(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return ""
	}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	var claims struct {
		UUID string `json:"uuid"`
	}
	json.Unmarshal(raw, &claims)
	return claims.UUID
}

// toyotaSave: tokens into the account (access token in IDToken, refresh token, account uuid in Gcid)
func toyotaSave(a *db.CarAccount, t *toyotaTokens) {
	exp := time.Now().Add(time.Duration(t.ExpiresIn)*time.Second - time.Minute)
	a.IDToken, a.RefreshToken, a.TokenAt = t.AccessToken, t.RefreshToken, &exp
	if u := toyotaUUID(t.IDToken); u != "" {
		a.Gcid = u
	}
}

// toyotaAccess: a valid access token; refresh, else log in again with the password
func toyotaAccess(a *db.CarAccount) (string, error) {
	if a.TokenAt != nil && time.Now().Before(*a.TokenAt) && a.IDToken != "" {
		return a.IDToken, nil
	}
	t, err := toyotaToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.RefreshToken}})
	if err != nil {
		if t, err = toyotaAuthenticate(a.Login, a.Password); err != nil {
			return "", err
		}
	}
	toyotaSave(a, t)
	if a.ID != "" {
		db.DB.Select("id_token", "refresh_token", "token_at", "gcid").Save(a)
	}
	return a.IDToken, nil
}

func toyotaGet(a *db.CarAccount, path, vin string, out interface{}) error {
	token, err := toyotaAccess(a)
	if err != nil {
		return err
	}
	brand := "T"
	if a.Brand == "lexus" {
		brand = "L"
	}
	mac := hmac.New(sha256.New, []byte(toyotaAppVersion))
	mac.Write([]byte(a.Gcid))
	req, _ := http.NewRequest("GET", toyotaAPI()+path, nil)
	for k, v := range map[string]string{
		"x-api-key": toyotaAPIKey, "API_KEY": toyotaAPIKey, "x-guid": a.Gcid, "guid": a.Gcid,
		"x-client-ref": hex.EncodeToString(mac.Sum(nil)), "x-correlationid": uuid.NewString(),
		"x-appversion": toyotaAppVersion, "x-channel": "ONEAPP", "x-brand": brand, "x-region": "EU",
		"x-user-region": "EU", "authorization": "Bearer " + token, "user-agent": "okhttp/4.10.0",
	} {
		req.Header[k] = []string{v} // as written: API_KEY isn't a canonical header name
	}
	if brand == "L" {
		req.Header["x-appbrand"], req.Header["brand"] = []string{brand}, []string{brand}
	}
	if vin != "" {
		req.Header["vin"] = []string{vin}
	}
	resp, err := toyotaHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("Toyota not reachable: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized && a.ID != "" {
		a.TokenAt = nil // next time: refresh / log in again
		db.DB.Select("token_at").Save(a)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Toyota %s: HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out)
}

// ToyotaConnect: logs in, lists the cars, saves the account (keeps links of an earlier one)
func ToyotaConnect(userID, brand, email, password string, pollMinutes int, minIncrease float32) (*db.CarAccount, error) {
	email = strings.TrimSpace(email)
	if email == "" || password == "" {
		return nil, errors.New("e-mail and password of your MyToyota account needed")
	}
	t, err := toyotaAuthenticate(email, password)
	if err != nil {
		return nil, err
	}
	a := db.CarAccount{UserID: userID, Provider: "toyota", Brand: brand, Login: email, Password: password,
		PollMinutes: max(pollMinutes, 15), MinIncrease: minIncrease, Links: map[string]string{}}
	if a.MinIncrease <= 0 {
		a.MinIncrease = 10
	}
	toyotaSave(&a, t)
	var list struct {
		Payload []struct {
			Vin string `json:"vin"`
		} `json:"payload"`
	}
	if err := toyotaGet(&a, "/v2/vehicle/guid", "", &list); err != nil {
		return nil, err
	}
	for _, v := range list.Payload {
		if v.Vin != "" {
			a.Vins = append(a.Vins, v.Vin)
		}
	}
	var old db.CarAccount
	db.DB.Where("user_id = ? AND provider = ? AND login = ? AND brand = ?", userID, "toyota", email, brand).Limit(1).Find(&old)
	if old.ID != "" {
		a.ID, a.CreatedAt, a.Links = old.ID, old.CreatedAt, old.Links
		if a.Links == nil {
			a.Links = map[string]string{}
		}
	}
	return &a, db.DB.Save(&a).Error
}

func toyotaPoll(a *db.CarAccount) error {
	var errs []string
	for vin, vid := range a.Links {
		if vid == "" {
			continue
		}
		var tel struct {
			Payload struct {
				Odometer *struct {
					Value float64 `json:"value"`
				} `json:"odometer"`
				FuelLevel    *float32   `json:"fuelLevel"`
				BatteryLevel *float32   `json:"batteryLevel"`
				Timestamp    *time.Time `json:"timestamp"`
			} `json:"payload"`
		}
		if err := toyotaGet(a, "/v3/telemetry", vin, &tel); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		p := tel.Payload
		var odo *float64
		if p.Odometer != nil && p.Odometer.Value > 0 {
			odo = &p.Odometer.Value
		}
		at := time.Now()
		if p.Timestamp != nil {
			at = *p.Timestamp
		}
		carReading(a, vin, p.FuelLevel, p.BatteryLevel, odo, at)
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}
