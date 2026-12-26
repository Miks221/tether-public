package v3_32_24

import (
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
)

// LoginMapping is the desktop credential layout verified for this version.
func LoginMapping() db.Mapping {
	m := db.V3_32_24
	m.AuthAccessTokenKey = "cursorAuth/accessToken"
	m.AuthRefreshTokenKey = "cursorAuth/refreshToken"
	m.AuthEmailKey = "cursorAuth/cachedEmail"
	return m
}

// LoginShape is the desktop token layout verified for 3.32.24 and 3.32.25.
// A running desktop of these versions does not accept a deeplink that carries
// tokens. The membership row is the subject when it continues SubjectPrefix.
// The cached email is a display name, not an id.
func LoginShape() adapters.LoginShape {
	return adapters.LoginShape{
		EncryptedPrefix:          "cursor-safe-storage:v1:",
		DeviceBoundRefreshPrefix: "session_rt_",
		IdentityKeys:             []string{"cursorAuth/stripeMembershipAuthId"},
		SubjectPrefix:            "auth0|user_",
		DeviceKeyRows:            []string{"cursorAuth/dpopKey", "cursorAuth/dpopJkt"},
		TokenDeeplink:            false,
		LoginHost:                "cursor.com",
		LoginPath:                "/loginDeepControl",
	}
}

// LoginPage is the browser login link 3.32.24 and 3.32.25 open.
func LoginPage() adapters.LoginPage {
	return adapters.LoginPage{Host: "cursor.com", Path: "/loginDeepControl"}
}
