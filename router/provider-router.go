package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"

	"github.com/gin-gonic/gin"
)

func registerProviderRoutes(apiRouter *gin.RouterGroup) {
	providerRoute := apiRouter.Group("/provider")
	providerRoute.Use(middleware.DisableCache())

	// The agent authenticates with its one-time enrollment token.
	providerRoute.POST("/agent/enroll", middleware.CriticalRateLimit(), controller.EnrollProviderNode)

	ownRoute := providerRoute.Group("/nodes", middleware.UserAuth())
	ownRoute.GET("", controller.GetOwnProviderNodes)
	ownRoute.POST("", middleware.CriticalRateLimit(), controller.CreateOwnProviderNode)
	ownRoute.DELETE("/:id", controller.RevokeOwnProviderNode)

	adminRoute := providerRoute.Group("/admin/nodes", middleware.AdminAuth())
	adminRoute.GET("", controller.GetAllProviderNodes)
	adminRoute.POST("/:id/approve", controller.ApproveProviderNode)
	adminRoute.POST("/:id/revoke", controller.RevokeAnyProviderNode)
}
