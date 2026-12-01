package service

// Car connections (Settings → Car connections): hammond reads fuel/battery level and odometer straight from
// the car maker, without Home Assistant. BMW/MINI: CarData MQTT stream (live). VW, Audi, Škoda, SEAT, CUPRA:
// the EU Data Act portal's datasets (every 15 minutes at best). A level jump becomes a detection, like the
// Home Assistant blueprint does it: wait until the level stops rising, then detect once.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/akhilrex/hammond/db"
	"github.com/akhilrex/hammond/models"
)

// carURL: the maker's address, or a test server's (CARS_<NAME>, e.g. CARS_BMW_AUTH=http://127.0.0.1:3998)
func carURL(name, def string) string {
	if v := os.Getenv("CARS_" + name); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}

var carSources = map[string]string{"bmw": "BMW CarData", "vw": "EU Data Act", "renault": "My Renault", "toyota": "MyToyota", "ford": "FordConnect"}

// minutes the level must stop rising before the detection is made (still filling, or the next dataset)
const carSettle = 10 * time.Minute

type carJump struct {
	userID, source string
	before, after  float32
	odoBefore, odo int
	at, lastRise   time.Time
}

var (
	carMu      sync.Mutex
	carPending = map[string]*carJump{} // by vehicle id
)

// carReading: new values for a VIN of an account; nil = not in this message. fuel % or battery % by the
// vehicle's fuel type (a plug-in hybrid sends both).
// ponytail: pending jumps live in memory, a restart within the 10 minutes loses that one detection
func carReading(acc *db.CarAccount, vin string, fuel, soc *float32, odo *float64, at time.Time) {
	vid := acc.Links[vin]
	if vid == "" {
		return
	}
	var v db.Vehicle
	if db.DB.Where("id = ?", vid).Limit(1).Find(&v); v.ID == "" {
		return
	}
	level := fuel
	if v.FuelType == db.ELECTRIC {
		level = soc
	}
	if level == nil && odo == nil {
		return
	}
	upd := map[string]interface{}{"car_data_at": at}
	if odo != nil && *odo > 0 {
		upd["car_odo"] = *odo
	}
	if level != nil {
		upd["car_level"] = *level
	}
	db.DB.Model(&db.Vehicle{}).Where("id = ?", vid).Updates(upd)
	db.DB.Model(&db.CarAccount{}).Where("id = ?", acc.ID).Updates(map[string]interface{}{"last_data_at": time.Now(), "last_error": ""})

	cur := 0
	if odo != nil {
		cur = int(*odo)
	} else if v.CarOdo != nil {
		cur = int(*v.CarOdo)
	}
	carMu.Lock()
	defer carMu.Unlock()
	if j := carPending[vid]; j != nil {
		if level != nil && *level > j.after {
			j.after, j.lastRise = *level, time.Now()
		}
		if cur > 0 {
			j.odo = cur
		}
		return
	}
	if level == nil || v.CarLevel == nil || *level-*v.CarLevel < acc.MinIncrease {
		return
	}
	before := 0
	if v.CarOdo != nil {
		before = int(*v.CarOdo)
	}
	carPending[vid] = &carJump{userID: acc.UserID, source: carSources[acc.Provider], before: *v.CarLevel, after: *level,
		odoBefore: before, odo: cur, at: at, lastRise: time.Now()}
}

// carSettled: jumps that stopped rising become detections (+ a notification on the user's channels)
func carSettled(now time.Time) {
	carMu.Lock()
	var done = map[string]*carJump{}
	for vid, j := range carPending {
		if now.Sub(j.lastRise) >= carSettle {
			done[vid] = j
			delete(carPending, vid)
		}
	}
	carMu.Unlock()
	for vid, j := range done {
		if j.odo <= 0 {
			log.Printf("cars: level jump on %s without an odometer, no detection", vid)
			continue
		}
		at, before, after, odoBefore := j.at, j.before, j.after, j.odoBefore
		req := models.CreateDetectionRequest{OdoReading: j.odo, Date: &at, LevelBefore: &before, LevelAfter: &after, Source: j.source}
		if odoBefore > 0 {
			req.OdoAtBefore = &odoBefore
		}
		res, err := CreateDetection(j.userID, vid, req)
		if err != nil {
			log.Printf("cars: detection for %s: %s", vid, err)
			continue
		}
		if res.Result != "ignored" {
			if u, err := db.GetUserById(j.userID); err == nil && alertsOn(u) {
				SendAlert(u, "Fill-up detected", res.Message, "")
			}
		}
	}
}

// CarTimer: VW downloads when due, BMW streams kept up, settled jumps detected
func CarTimer() {
	for range time.Tick(time.Minute) {
		var accs []db.CarAccount
		db.DB.Find(&accs)
		for i := range accs {
			a := &accs[i]
			switch a.Provider {
			case "bmw":
				if err := bmwEnsureStream(a); err != nil {
					carError(a.ID, err)
				}
			default:
				if poll := carPollers[a.Provider]; poll != nil && time.Since(carLastPoll[a.ID]) >= time.Duration(max(a.PollMinutes, 15))*time.Minute {
					carLastPoll[a.ID] = time.Now()
					if err := poll(a); err != nil {
						carError(a.ID, err)
					}
				}
			}
		}
		carSettled(time.Now())
	}
}

// providers read on a schedule (BMW streams instead)
var carPollers = map[string]func(*db.CarAccount) error{"vw": vwPoll, "renault": renaultPoll, "toyota": toyotaPoll, "ford": fordPoll}

var carLastPoll = map[string]time.Time{} // by account; only CarTimer's goroutine

func carError(id string, err error) {
	log.Printf("cars %s: %s", id, err)
	db.DB.Model(&db.CarAccount{}).Where("id = ?", id).Update("last_error", err.Error())
}

func carAccount(userID, id string) (*db.CarAccount, error) {
	var a db.CarAccount
	if db.DB.Where("id = ? AND user_id = ?", id, userID).Limit(1).Find(&a); a.ID == "" {
		return nil, errors.New("car connection not found")
	}
	return &a, nil
}

func ListCarAccounts(userID string) ([]db.CarAccount, error) {
	var accs []db.CarAccount
	err := db.DB.Where("user_id = ?", userID).Order("created_at").Find(&accs).Error
	return accs, err
}

// UpdateCarAccount: settings and VIN → vehicle links (only the user's own vehicles)
func UpdateCarAccount(userID, id string, req models.UpdateCarAccountRequest) (*db.CarAccount, error) {
	a, err := carAccount(userID, id)
	if err != nil {
		return nil, err
	}
	links := map[string]string{}
	for vin, vid := range req.Links {
		if vid == "" {
			continue
		}
		if !UserCanAccessVehicle(userID, vid) {
			return nil, fmt.Errorf("vehicle %s not found", vid)
		}
		links[vin] = vid
	}
	a.Links = links
	if req.PollMinutes != nil {
		a.PollMinutes = max(*req.PollMinutes, 15)
	}
	if req.MinIncrease != nil {
		a.MinIncrease = *req.MinIncrease
	}
	return a, db.DB.Select("links", "poll_minutes", "min_increase").Save(a).Error
}

func DeleteCarAccount(userID, id string) error {
	a, err := carAccount(userID, id)
	if err != nil {
		return err
	}
	bmwStopStream(a.ID)
	return db.DB.Delete(a).Error
}

// RefreshCarAccount: "Fetch now" (VW) / reconnect (BMW); returns the account with its new state
func RefreshCarAccount(userID, id string) (*db.CarAccount, error) {
	a, err := carAccount(userID, id)
	if err != nil {
		return nil, err
	}
	if a.Provider == "bmw" {
		bmwStopStream(a.ID)
		err = bmwEnsureStream(a)
	} else if poll := carPollers[a.Provider]; poll != nil {
		err = poll(a)
	}
	if err != nil {
		carError(a.ID, err)
		return nil, err
	}
	return carAccount(userID, id)
}
