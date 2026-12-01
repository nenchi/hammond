package service

// Ford / Lincoln: FordConnect Query, Ford's official API (as marq24's ha-fordconnect-query uses it). The user
// registers an application on developer.ford.com (EU/UK/NA portal) → client ID + secret, with a redirect URL
// Ford can reach (hammond's Settings page if hammond is public, else any reachable https page: the user then
// pastes the address the browser ends on). One login = one car. Data: /telemetry (odometer, fuel %, battery %).
// Ford asks for a new login once a year.

import (
	"crypto/rand"
	"encoding/hex"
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

func fordBase() string { return carURL("FORD_API", "https://api.vehicle.ford.com") }

const fordTokenPath = "/dah2vb2cprod.onmicrosoft.com/oauth2/v2.0/token?p=B2C_1A_FCON_AUTHORIZE"

var fordHTTP = &http.Client{Timeout: 20 * time.Second}

type fordLogin struct{ clientID, secret, redirect, state string }

var (
	fordMu     sync.Mutex
	fordLogins = map[string]*fordLogin{} // by user id: started, waiting for the code
)

// FordStart: the address of Ford's login page for this user's application
func FordStart(userID, clientID, secret, redirect string) (string, error) {
	clientID, secret, redirect = strings.TrimSpace(clientID), strings.TrimSpace(secret), strings.TrimSpace(redirect)
	if clientID == "" || secret == "" || !strings.HasPrefix(redirect, "http") {
		return "", errors.New("client ID, client secret and the redirect URL of your Ford application needed")
	}
	b := make([]byte, 8)
	rand.Read(b)
	l := &fordLogin{clientID: clientID, secret: secret, redirect: redirect, state: hex.EncodeToString(b)} // Ford: state ≤ 16
	fordMu.Lock()
	fordLogins[userID] = l
	fordMu.Unlock()
	q := url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirect}, "state": {l.state}}
	return fordBase() + "/fcon-public/v1/auth/init?" + q.Encode(), nil
}

// FordFinish: the address Ford sent the browser to (or just the code); exchanges it, reads the car, saves
func FordFinish(userID, returned string) (*db.CarAccount, error) {
	fordMu.Lock()
	l := fordLogins[userID]
	fordMu.Unlock()
	if l == nil {
		return nil, errors.New("no Ford login started: click \"Log in at Ford\" first")
	}
	code := strings.TrimSpace(returned)
	if u, err := url.Parse(code); err == nil && u.RawQuery != "" {
		q := u.Query()
		if e := q.Get("error_description"); e != "" {
			return nil, errors.New("Ford: " + e)
		}
		if s := q.Get("state"); s != "" && s != l.state {
			return nil, errors.New("this Ford answer belongs to another login: start again")
		}
		code = q.Get("code")
	}
	if code == "" {
		return nil, errors.New("no code in that address")
	}
	a := db.CarAccount{UserID: userID, Provider: "ford", Brand: "ford", Login: l.clientID, Password: l.secret,
		PollMinutes: 15, MinIncrease: 10, Links: map[string]string{}, Extra: map[string]string{"redirect": l.redirect}}
	if err := fordToken(&a, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {l.redirect}}); err != nil {
		return nil, err
	}
	var garage struct {
		Vin         string `json:"vin"`
		VehicleType string `json:"vehicleType"`
		ModelName   string `json:"modelName"`
	}
	if err := fordGet(&a, "/garage", &garage); err != nil {
		return nil, err
	}
	if garage.Vin == "" {
		return nil, errors.New("Ford gave no car for this login (is it activated in the FordPass app?)")
	}
	a.Vins = []string{garage.Vin}
	// one login per car: the same VIN again = a new login for that account (links stay)
	var accs []db.CarAccount
	db.DB.Where("user_id = ? AND provider = ?", userID, "ford").Find(&accs)
	for _, old := range accs {
		if len(old.Vins) == 1 && old.Vins[0] == garage.Vin {
			a.ID, a.CreatedAt, a.Links, a.PollMinutes, a.MinIncrease = old.ID, old.CreatedAt, old.Links, old.PollMinutes, old.MinIncrease
		}
	}
	if err := db.DB.Save(&a).Error; err != nil {
		return nil, err
	}
	fordMu.Lock()
	delete(fordLogins, userID)
	fordMu.Unlock()
	return &a, nil
}

// fordToken: code or refresh token → tokens into the account (access token in IDToken, its expiry in TokenAt)
func fordToken(a *db.CarAccount, form url.Values) error {
	form.Set("client_id", a.Login)
	form.Set("client_secret", a.Password)
	resp, err := fordHTTP.PostForm(fordBase()+fordTokenPath, form)
	if err != nil {
		return fmt.Errorf("Ford not reachable: %v", err)
	}
	defer resp.Body.Close()
	var t struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Description  string `json:"error_description"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t)
	if resp.StatusCode != http.StatusOK || t.AccessToken == "" {
		msg := strings.SplitN(t.Description, "\n", 2)[0]
		return fmt.Errorf("Ford refused the login (HTTP %d %s): log in again (Settings → Car connections)", resp.StatusCode, msg)
	}
	exp := time.Now().Add(time.Duration(t.ExpiresIn)*time.Second - time.Minute)
	a.IDToken, a.TokenAt = t.AccessToken, &exp
	if t.RefreshToken != "" {
		a.RefreshToken = t.RefreshToken
	}
	return nil
}

func fordGet(a *db.CarAccount, path string, out interface{}) error {
	if a.TokenAt == nil || time.Now().After(*a.TokenAt) {
		if err := fordToken(a, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.RefreshToken}}); err != nil {
			return err
		}
		if a.ID != "" {
			db.DB.Select("id_token", "refresh_token", "token_at").Save(a)
		}
	}
	req, _ := http.NewRequest("GET", fordBase()+"/fcon-query/v1"+path, nil)
	req.Header.Set("Authorization", "Bearer "+a.IDToken)
	req.Header.Set("Accept", "application/json")
	resp, err := fordHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("Ford not reachable: %v", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out)
	case http.StatusTooManyRequests:
		return errors.New("Ford: too many requests, trying again later")
	case http.StatusUnauthorized:
		a.TokenAt = nil // next time: refresh first
		if a.ID != "" {
			db.DB.Select("token_at").Save(a)
		}
	}
	return fmt.Errorf("Ford %s: HTTP %d", path, resp.StatusCode)
}

type fordMetric struct {
	Value json.RawMessage `json:"value"`
}

func (m *fordMetric) number() *float64 {
	var f float64
	if m == nil || json.Unmarshal(m.Value, &f) != nil {
		return nil
	}
	return &f
}

func fordPoll(a *db.CarAccount) error {
	if len(a.Vins) == 0 || a.Links[a.Vins[0]] == "" {
		return nil
	}
	var tel struct {
		UpdateTime *time.Time `json:"updateTime"`
		Metrics    struct {
			Odometer  *fordMetric `json:"odometer"`
			FuelLevel *fordMetric `json:"fuelLevel"`
			Battery   *fordMetric `json:"xevBatteryStateOfCharge"`
		} `json:"metrics"`
	}
	if err := fordGet(a, "/telemetry", &tel); err != nil {
		return err
	}
	pct := func(m *fordMetric) *float32 {
		if f := m.number(); f != nil && *f >= 0 && *f <= 100 {
			p := float32(*f)
			return &p
		}
		return nil
	}
	at := time.Now()
	if tel.UpdateTime != nil {
		at = *tel.UpdateTime
	}
	carReading(a, a.Vins[0], pct(tel.Metrics.FuelLevel), pct(tel.Metrics.Battery), tel.Metrics.Odometer.number(), at)
	return nil
}
