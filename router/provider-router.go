package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"

	"github.com/gin-gonic/gin"
)

func registerProviderRoutes(apiRouter *gin.RouterGroup) {
	providerRoute := apiRouter.Group("/provider")
	providerRoute.Use(middleware.DisableCache())

	// Deployer API: the catalog is public, enrollment takes the one-time
	// token, and status takes the node's engine key.
	providerRoute.GET("/agent/models", controller.GetProviderCatalog)
	providerRoute.POST("/agent/enroll", middleware.CriticalRateLimit(), controller.EnrollProviderNode)
	providerRoute.GET("/agent/status", controller.GetProviderAgentStatus)

	ownRoute := providerRoute.Group("/nodes", middleware.UserAuth())
	ownRoute.GET("", controller.GetOwnProviderNodes)
	ownRoute.POST("", middleware.CriticalRateLimit(), controller.CreateOwnProviderNode)
	ownRoute.DELETE("/:id", controller.RevokeOwnProviderNode)

	ownEarningRoute := providerRoute.Group("/earnings", middleware.UserAuth())
	ownEarningRoute.GET("", controller.GetOwnProviderEarnings)
	ownEarningRoute.GET("/summary", controller.GetOwnProviderEarningSummary)

	adminRoute := providerRoute.Group("/admin", middleware.AdminAuth())
	adminRoute.GET("/nodes", controller.GetAllProviderNodes)
	adminRoute.POST("/nodes/:id/approve", controller.ApproveProviderNode)
	adminRoute.POST("/nodes/:id/revoke", controller.RevokeAnyProviderNode)
	adminRoute.GET("/earnings", controller.GetAllProviderEarnings)
	adminRoute.GET("/earners", controller.GetProviderEarners)
}
