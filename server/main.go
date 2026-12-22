package main

import (
	"fmt"
	"log"
	"os"
	"time"

	"github.com/akhilrex/hammond/chat"
	"github.com/akhilrex/hammond/controllers"
	"github.com/akhilrex/hammond/db"
	"github.com/akhilrex/hammond/service"
	"github.com/gin-contrib/location/v2"
	"github.com/gin-contrib/static"
	"github.com/gin-gonic/gin"
	_ "github.com/joho/godotenv/autoload"
)

func main() {
	var err error
	db.DB, err = db.Init()
	if err != nil {
		fmt.Println("status: ", err)
	} else {
		db.Migrate()
		service.MoveSiteConnectionsToAdmin() // v1.6 site-wide Home Assistant → the admin's own
		service.MoveGotifyToChannels()       // before v2.1 Gotify was a setting: now the first notification channel
	}
	r := gin.Default()

	r.Use(setupSettings())
	r.Use(gin.Recovery())
	r.Use(location.Default())
	r.Use(static.Serve("/", static.LocalFile("./dist", true)))
	r.NoRoute(func(c *gin.Context) {
		//fmt.'Println(c.Request.URL.Path)
		c.File("dist/index.html")
	})
	// external API (API keys), registered before the UI API's JWT middleware
	controllers.RegisterApiV1(r.Group("/api/v1"))
	router := r.Group("/api")

	dataPath := os.Getenv("DATA")

	router.Static("/assets/", dataPath)

	controllers.RegisterAnonController(router)
	controllers.RegisterOIDCController(router) // login via Authentik etc., only when OIDC_* is set
	controllers.RegisterSecurityAnonController(router) // passkey login
	controllers.RegisterAnonMasterConroller(router)
	controllers.RegisterSetupController(router)

	router.Use(controllers.AuthMiddleware(true))
	router.Use(controllers.AccessMiddleware()) // ID routes: only the caller's own data
	controllers.RegisterUserController(router)
	controllers.RegisterMastersController(router)
	controllers.RegisterAuthController(router)
	controllers.RegisterVehicleController(router)
	controllers.RegisterFilesController(router)
	controllers.RegisteImportController(router)
	controllers.RegisterReportsController(router)
	controllers.RegisterDetectionController(router)
	controllers.RegisterTripController(router)
	controllers.RegisterExportController(router)
	controllers.RegisterFuelPriceController(router)
	controllers.RegisterHomeAssistantController(router)
	controllers.RegisterChargingController(router)
	controllers.RegisterEvccController(router)
	controllers.RegisterCarController(router)
	controllers.RegisterSecurityController(router) // 2FA, passkeys, OIDC link

	go assetEnv()
	go intiCron()
	go service.EvccTimer()
	go service.CarTimer()
	go service.PriceWatchTimer()
	go service.TripTimer()
	go service.MqttTimer()
	go service.TelegramTimer()
	go service.MatrixTimer()
	chat.Handler = r // the chat commands call /api/v1 in-process

	r.Run(":3000") // listen and serve on 0.0.0.0:8080 (for windows "localhost:8080")

}
func setupSettings() gin.HandlerFunc {
	return func(c *gin.Context) {

		setting := db.GetOrCreateSetting()
		c.Set("setting", setting)
		c.Writer.Header().Set("X-Clacks-Overhead", "GNU Terry Pratchett")

		c.Next()
	}
}

func intiCron() {

	// ponytail: stdlib ticker replaces the abandoned gocron; same schedule (every 2 days, first run 2 days after start)
	for range time.Tick(48 * time.Hour) {
		service.CreateBackup()
	}
}

func assetEnv() {
	log.Println("Config Dir: ", os.Getenv("CONFIG"))
	log.Println("Assets Dir: ", os.Getenv("DATA"))
}
