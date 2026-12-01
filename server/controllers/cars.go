package controllers

import (
	"net/http"

	"github.com/akhilrex/hammond/models"
	"github.com/akhilrex/hammond/service"
	"github.com/gin-gonic/gin"
)

// RegisterCarController: the user's car maker logins (BMW CarData, VW EU Data Act, My Renault, MyToyota, FordConnect) and VIN → vehicle links
func RegisterCarController(router *gin.RouterGroup) {
	fail := func(c *gin.Context, err error) { c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()}) }
	router.GET("/me/cars", func(c *gin.Context) {
		accs, err := service.ListCarAccounts(c.MustGet("userId").(string))
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, accs)
	})
	router.POST("/me/cars/bmw/login", func(c *gin.Context) {
		var req models.BmwLoginRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, err)
			return
		}
		l, err := service.BmwStartLogin(c.MustGet("userId").(string), req.ClientID)
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, l)
	})
	router.GET("/me/cars/bmw/login", func(c *gin.Context) {
		c.JSON(http.StatusOK, service.BmwLoginStatus(c.MustGet("userId").(string)))
	})
	router.POST("/me/cars/vw", func(c *gin.Context) {
		var req models.VwConnectRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, err)
			return
		}
		a, err := service.VwConnect(c.MustGet("userId").(string), req.Brand, req.Email, req.Password, req.PollMinutes, req.MinIncrease)
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, a)
	})
	router.POST("/me/cars/renault", func(c *gin.Context) {
		var req models.RenaultConnectRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, err)
			return
		}
		r, err := service.RenaultConnect(c.MustGet("userId").(string), req.Email, req.Password, req.Country, req.PollMinutes, req.MinIncrease)
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, r)
	})
	router.POST("/me/cars/renault/code", func(c *gin.Context) {
		var req models.RenaultCodeRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, err)
			return
		}
		r, err := service.RenaultCode(c.MustGet("userId").(string), req.Code)
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, r)
	})
	router.POST("/me/cars/toyota", func(c *gin.Context) {
		var req models.ToyotaConnectRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, err)
			return
		}
		a, err := service.ToyotaConnect(c.MustGet("userId").(string), req.Brand, req.Email, req.Password, req.PollMinutes, req.MinIncrease)
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, a)
	})
	router.POST("/me/cars/ford/login", func(c *gin.Context) {
		var req models.FordLoginRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, err)
			return
		}
		u, err := service.FordStart(c.MustGet("userId").(string), req.ClientID, req.ClientSecret, req.RedirectURL)
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"url": u})
	})
	router.POST("/me/cars/ford/code", func(c *gin.Context) {
		var req models.FordCodeRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, err)
			return
		}
		a, err := service.FordFinish(c.MustGet("userId").(string), req.URL)
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, a)
	})
	router.PUT("/me/cars/:id", func(c *gin.Context) {
		var req models.UpdateCarAccountRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, err)
			return
		}
		a, err := service.UpdateCarAccount(c.MustGet("userId").(string), c.Param("id"), req)
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, a)
	})
	router.POST("/me/cars/:id/refresh", func(c *gin.Context) {
		a, err := service.RefreshCarAccount(c.MustGet("userId").(string), c.Param("id"))
		if err != nil {
			fail(c, err)
			return
		}
		c.JSON(http.StatusOK, a)
	})
	router.DELETE("/me/cars/:id", func(c *gin.Context) {
		if err := service.DeleteCarAccount(c.MustGet("userId").(string), c.Param("id")); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusNoContent, gin.H{})
	})
}
