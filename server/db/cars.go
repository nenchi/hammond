package db

import "time"

// CarAccount: a car maker login of a user (BMW CarData or the VW Group EU Data Act portal). hammond reads
// fuel/battery level and odometer of its cars itself (no Home Assistant needed); a VIN is linked to one
// of the user's vehicles. Secrets are write-only.
type CarAccount struct {
	Base
	UserID   string `gorm:"index" json:"userId"`
	Provider string `json:"provider"` // "bmw" | "vw" | "renault" | "toyota" | "ford"
	Brand    string `json:"brand"`    // vw: volkswagen, audi, skoda, seat, cupra; toyota: toyota, lexus
	Login    string `json:"login"`    // bmw, ford: client ID; vw, renault, toyota: e-mail
	Password string `json:"-"`        // vw, toyota; ford: client secret
	// bmw: tokens of the device login; GCID = the account id the MQTT stream needs
	RefreshToken string     `json:"-"`
	IDToken      string     `json:"-"`
	TokenAt      *time.Time `json:"-"`
	Gcid         string     `json:"-"`
	// renault: Gigya login token in RefreshToken; country, account id and remembered device ids here
	Extra map[string]string `gorm:"serializer:json" json:"-"`
	// VINs on the account and which hammond vehicle each one feeds ({vin: vehicleId}, "" = none)
	Vins  []string          `gorm:"serializer:json" json:"vins"`
	Links map[string]string `gorm:"serializer:json" json:"links"`
	// vw: minutes between downloads (the portal makes a new dataset every 15 at best)
	PollMinutes int `gorm:"default:15" json:"pollMinutes"`
	// a level jump of at least this many % is a fill-up / charge
	MinIncrease float32    `gorm:"default:10" json:"minIncrease"`
	LastDataAt  *time.Time `json:"lastDataAt"`
	LastError   string     `json:"lastError"`
}
