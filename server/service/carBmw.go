package service

// BMW / MINI CarData (the owner's own, free): the user creates a CarData client in the My BMW portal (client
// ID, with CarData API + CarData Stream on), logs in once with a device code, and picks the stream's data
// points there (fuel level, mileage, battery). hammond then holds the MQTT stream: values arrive as the car
// sends them. Only one client may hold an account's stream at a time.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akhilrex/hammond/db"
	mqtt "github.com/eclipse/paho.mqtt.golang"
)

const (
	bmwScope        = "authenticate_user openid cardata:api:read cardata:streaming:read"
	bmwFuelLevel    = "vehicle.drivetrain.fuelSystem.level"
	bmwBattery      = "vehicle.powertrain.electric.battery.stateOfCharge.displayed"
	bmwMileage      = "vehicle.vehicle.travelledDistance"
	bmwTokenMaxAge  = 45 * time.Minute // id tokens last an hour
	bmwLoginTimeout = 15 * time.Minute
)

var bmwMinInterval = 5 // seconds between token polls at least (tests: 0)

var bmwHTTP = &http.Client{Timeout: 15 * time.Second}

type bmwTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	Gcid         string `json:"gcid"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

func bmwPost(endpoint string, form url.Values) (*bmwTokens, int, error) {
	resp, err := bmwHTTP.PostForm(carURL("BMW_AUTH", "https://customer.bmwgroup.com")+endpoint, form)
	if err != nil {
		return nil, 0, fmt.Errorf("BMW not reachable: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var t bmwTokens
	json.Unmarshal(body, &t)
	return &t, resp.StatusCode, nil
}

// ---------- device login ----------

type BmwLogin struct {
	UserCode        string `json:"userCode"`
	VerificationURL string `json:"verificationUrl"`
	ExpiresIn       int    `json:"expiresIn"`
	Status          string `json:"status"` // waiting | done | error
	Error           string `json:"error"`
}

var (
	bmwLoginMu sync.Mutex
	bmwLogins  = map[string]*BmwLogin{} // by user id, the running or last login
)

// BmwStartLogin: asks BMW for a device code; the user opens the link, logs in and approves. A goroutine
// waits for that and creates the account (or adds the new tokens to an existing one with this client ID).
func BmwStartLogin(userID, clientID string) (*BmwLogin, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, errors.New("client ID missing (My BMW portal → CarData → Create CarData client)")
	}
	buf := make([]byte, 32)
	rand.Read(buf)
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	resp, err := bmwHTTP.PostForm(carURL("BMW_AUTH", "https://customer.bmwgroup.com")+"/gcdm/oauth/device/code", url.Values{
		"client_id": {clientID}, "scope": {bmwScope}, "response_type": {"device_code"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	})
	if err != nil {
		return nil, fmt.Errorf("BMW not reachable: %v", err)
	}
	defer resp.Body.Close()
	var dc struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&dc); err != nil || resp.StatusCode != http.StatusOK || dc.DeviceCode == "" {
		return nil, fmt.Errorf("BMW refused the client ID (HTTP %d): is CarData API and Stream on for this client?", resp.StatusCode)
	}
	link := dc.VerificationURIComplete
	if link == "" {
		link = dc.VerificationURI
	}
	l := &BmwLogin{UserCode: dc.UserCode, VerificationURL: link, ExpiresIn: dc.ExpiresIn, Status: "waiting"}
	bmwLoginMu.Lock()
	bmwLogins[userID] = l
	bmwLoginMu.Unlock()
	go func() {
		err := bmwWaitLogin(userID, clientID, dc.DeviceCode, verifier, max(dc.Interval, bmwMinInterval))
		bmwLoginMu.Lock()
		defer bmwLoginMu.Unlock()
		if err != nil {
			l.Status, l.Error = "error", err.Error()
		} else {
			l.Status = "done"
		}
	}()
	return l, nil
}

func BmwLoginStatus(userID string) *BmwLogin {
	bmwLoginMu.Lock()
	defer bmwLoginMu.Unlock()
	if l := bmwLogins[userID]; l != nil {
		c := *l
		return &c
	}
	return &BmwLogin{}
}

func bmwWaitLogin(userID, clientID, deviceCode, verifier string, interval int) error {
	deadline := time.Now().Add(bmwLoginTimeout)
	for time.Now().Before(deadline) {
		time.Sleep(time.Duration(interval) * time.Second)
		t, status, err := bmwPost("/gcdm/oauth/token", url.Values{"client_id": {clientID}, "device_code": {deviceCode},
			"code_verifier": {verifier}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}})
		if err != nil || status >= 500 {
			continue // BMW's login is flaky now and then
		}
		switch {
		case t.Error == "authorization_pending":
			continue
		case t.Error == "slow_down":
			interval += 5
			continue
		case status != http.StatusOK || t.IDToken == "":
			return fmt.Errorf("BMW login failed: %s %s", t.Error, t.Description)
		}
		vins, err := bmwVins(t.AccessToken)
		if err != nil {
			return err
		}
		now := time.Now()
		var a db.CarAccount
		db.DB.Where("user_id = ? AND provider = ? AND login = ?", userID, "bmw", clientID).Limit(1).Find(&a)
		a.UserID, a.Provider, a.Login, a.Vins = userID, "bmw", clientID, vins
		a.RefreshToken, a.IDToken, a.Gcid, a.TokenAt, a.LastError = t.RefreshToken, t.IDToken, t.Gcid, &now, ""
		if a.Links == nil {
			a.Links = map[string]string{}
		}
		if a.MinIncrease == 0 {
			a.MinIncrease = 10
		}
		if err := db.DB.Save(&a).Error; err != nil {
			return err
		}
		bmwStopStream(a.ID) // new tokens: connect again with them
		return nil
	}
	return errors.New("BMW login not approved within 15 minutes, start again")
}

// bmwVins: the account's own cars (PRIMARY mappings; a shared car's secondary users get no stream)
func bmwVins(accessToken string) ([]string, error) {
	req, _ := http.NewRequest("GET", carURL("BMW_API", "https://api-cardata.bmwgroup.com")+"/customers/vehicles/mappings", nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("x-version", "v1")
	resp, err := bmwHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("BMW CarData not reachable: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("BMW CarData vehicle list: HTTP %d", resp.StatusCode)
	}
	var list []struct {
		Vin         string `json:"vin"`
		MappingType string `json:"mappingType"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&list); err != nil {
		return nil, errors.New("BMW CarData sent no vehicle list")
	}
	vins := []string{}
	for _, m := range list {
		if m.Vin != "" && (m.MappingType == "" || strings.EqualFold(m.MappingType, "PRIMARY")) {
			vins = append(vins, m.Vin)
		}
	}
	return vins, nil
}

// bmwIDToken: the stream's password, refreshed when older than 45 minutes
func bmwIDToken(id string) (gcid, token string, err error) {
	var a db.CarAccount
	if db.DB.Where("id = ?", id).Limit(1).Find(&a); a.ID == "" {
		return "", "", errors.New("car connection deleted")
	}
	if a.TokenAt != nil && time.Since(*a.TokenAt) < bmwTokenMaxAge && a.IDToken != "" {
		return a.Gcid, a.IDToken, nil
	}
	t, status, err := bmwPost("/gcdm/oauth/token", url.Values{"client_id": {a.Login}, "grant_type": {"refresh_token"},
		"refresh_token": {a.RefreshToken}, "scope": {bmwScope}})
	if err != nil {
		return "", "", err
	}
	if status != http.StatusOK || t.IDToken == "" {
		return "", "", fmt.Errorf("BMW refused the token refresh (HTTP %d %s): log in again", status, t.Error)
	}
	now := time.Now()
	upd := map[string]interface{}{"id_token": t.IDToken, "token_at": &now}
	if t.RefreshToken != "" {
		upd["refresh_token"] = t.RefreshToken
	}
	if t.Gcid != "" {
		upd["gcid"], a.Gcid = t.Gcid, t.Gcid
	}
	db.DB.Model(&db.CarAccount{}).Where("id = ?", id).Updates(upd)
	return a.Gcid, t.IDToken, nil
}

// ---------- stream ----------

var (
	bmwStreamMu sync.Mutex
	bmwStreams  = map[string]mqtt.Client{} // by account id
)

func bmwStopStream(id string) {
	bmwStreamMu.Lock()
	defer bmwStreamMu.Unlock()
	if c := bmwStreams[id]; c != nil {
		c.Disconnect(250)
		delete(bmwStreams, id)
	}
}

// bmwEnsureStream: connects the account's stream unless it's up (or reconnecting by itself)
func bmwEnsureStream(a *db.CarAccount) error {
	if a.RefreshToken == "" {
		return errors.New("not logged in to BMW")
	}
	bmwStreamMu.Lock()
	defer bmwStreamMu.Unlock()
	if c := bmwStreams[a.ID]; c != nil && c.IsConnected() {
		return nil
	} else if c != nil {
		c.Disconnect(0)
		delete(bmwStreams, a.ID)
	}
	gcid, _, err := bmwIDToken(a.ID)
	if err != nil {
		return err
	}
	id := a.ID
	opts := mqtt.NewClientOptions().AddBroker(carURL("BMW_MQTT", "ssl://customer.streaming-cardata.bmwgroup.com:9000")).
		SetClientID(gcid).SetConnectTimeout(10 * time.Second).SetKeepAlive(30 * time.Second).
		SetAutoReconnect(true).SetMaxReconnectInterval(5 * time.Minute).
		// asked on every (re)connect: an expired id token is the usual reason BMW drops the connection
		SetCredentialsProvider(func() (string, string) {
			g, t, err := bmwIDToken(id)
			if err != nil {
				carError(id, err)
			}
			return g, t
		}).
		SetOnConnectHandler(func(c mqtt.Client) {
			c.Subscribe(gcid+"/+", 1, func(_ mqtt.Client, m mqtt.Message) { bmwMessage(id, m.Payload()) })
		})
	c := mqtt.NewClient(opts)
	if t := c.Connect(); !t.WaitTimeout(12*time.Second) || t.Error() != nil {
		c.Disconnect(0)
		if t.Error() != nil {
			return fmt.Errorf("BMW stream: %v", t.Error())
		}
		return errors.New("BMW stream: no answer")
	}
	bmwStreams[a.ID] = c
	return nil
}

type bmwValue struct {
	Value     json.RawMessage `json:"value"`
	Timestamp *time.Time      `json:"timestamp"`
}

func (v bmwValue) float() *float64 {
	s := strings.Trim(string(v.Value), `"`)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &f
}

// bmwMessage: {"vin": "...", "data": {"vehicle.vehicle.travelledDistance": {"value": 12345, "timestamp": "..."}, ...}}
func bmwMessage(accountID string, payload []byte) {
	var m struct {
		Vin  string              `json:"vin"`
		Data map[string]bmwValue `json:"data"`
	}
	if json.Unmarshal(payload, &m) != nil || m.Vin == "" {
		return
	}
	var a db.CarAccount
	if db.DB.Where("id = ?", accountID).Limit(1).Find(&a); a.ID == "" {
		return
	}
	at := time.Now()
	pct := func(key string) *float32 {
		v, ok := m.Data[key]
		if !ok {
			return nil
		}
		if v.Timestamp != nil && v.Timestamp.Before(at) {
			at = *v.Timestamp
		}
		if f := v.float(); f != nil && *f >= 0 && *f <= 100 {
			p := float32(*f)
			return &p
		}
		return nil
	}
	fuel, soc := pct(bmwFuelLevel), pct(bmwBattery)
	var odo *float64
	if v, ok := m.Data[bmwMileage]; ok {
		odo = v.float()
	}
	if fuel == nil && soc == nil && odo == nil {
		return
	}
	if !strings.Contains(strings.Join(a.Vins, ","), m.Vin) {
		a.Vins = append(a.Vins, m.Vin) // a car added later: offer it for linking
		db.DB.Select("vins").Save(&a)
	}
	log.Printf("cars: BMW %s…: fuel %v soc %v odo %v", m.Vin[:min(len(m.Vin), 6)], fuel != nil, soc != nil, odo != nil)
	carReading(&a, m.Vin, fuel, soc, odo, at)
}
