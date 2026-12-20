package routes

func SetupRoutes(d Deps) {
	initLimiterStorage(d.Redis)
	SetupMiscRoutes(d)
	SetupAuthRoutes(d)
	SetupInstanceRoutes(d)
	SetupApplicationRoutes(d)
	SetupOAuthRoutes(d)
	SetupUsersRoutes(d)
	SetupRoomsRoutes(d)
	SetupSpacesRoutes(d)
	SetupDiscoverRoutes(d)
	SetupDevicesRoutes(d)
	SetupMessagesRoutes(d)
	SetupFederationRoutes(d)
	SetupVoiceRoutes(d)
	SetupUnfurlRoutes(d)
	SetupMediaRoutes(d)
	SetupGifsRoutes(d)
	SetupPushRoutes(d)
	SetupConnectionsRoutes(d)
	SetupGamesRoutes(d)
}
