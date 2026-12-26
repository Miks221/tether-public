package v3_32_24

import "github.com/Miks221/tether-public/internal/cursor/adapters"

// SignOrder is the inside-out codesign order for the builds this package
// serves. A bundle that lacks a slot is not signed. The Libraries slot
// lists the directory; only Mach-O members of it are signed. A file such
// as vk_swiftshader_icd.json stays unsigned and is sealed with the framework.
func SignOrder() []adapters.SignSlot {
	return []adapters.SignSlot{
		{Rel: "Contents/Frameworks/Electron Framework.framework/Versions/A/Libraries", Files: true},
		{Rel: "Contents/Frameworks/Electron Framework.framework/Versions/A/Helpers/chrome_crashpad_handler"},
		{Rel: "Contents/Frameworks/Squirrel.framework/Versions/A/Resources/ShipIt"},
		{Rel: "Contents/Frameworks/Electron Framework.framework"},
		{Rel: "Contents/Frameworks/Mantle.framework"},
		{Rel: "Contents/Frameworks/ReactiveObjC.framework"},
		{Rel: "Contents/Frameworks/Squirrel.framework"},
		{Rel: "Contents/Frameworks/Cursor Helper.app"},
		{Rel: "Contents/Frameworks/Cursor Helper (GPU).app"},
		{Rel: "Contents/Frameworks/Cursor Helper (Plugin).app"},
		{Rel: "Contents/Frameworks/Cursor Helper (Renderer).app"},
		{Rel: "."},
	}
}
