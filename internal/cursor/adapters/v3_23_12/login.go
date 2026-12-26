package v3_23_12

import "github.com/Miks221/tether-public/internal/cursor/db"

// LoginMapping is the desktop credential layout verified for this version.
func LoginMapping() db.Mapping {
	m := db.V3_23_12
	m.AuthAccessTokenKey = "cursorAuth/accessToken"
	m.AuthRefreshTokenKey = "cursorAuth/refreshToken"
	m.AuthEmailKey = "cursorAuth/cachedEmail"
	return m
}
