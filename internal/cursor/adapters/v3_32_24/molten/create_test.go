package molten

import (
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

func TestCreateAndModelNames(t *testing.T) {
	s := Spec()
	if s.Create != (adapters.DaemonCreate{
		Session: "sessionId", Client: "clientInstanceId", Options: "sessionOptions",
		Paths: "workspacePaths", Policy: "interactionPolicy", PolicyUser: "SURFACE_TO_USER",
	}) {
		t.Fatalf("create %+v", s.Create)
	}
	if s.Models != (adapters.DaemonModels{
		Models: "models", ID: "modelId", Name: "displayName", Params: "parameters",
		ParamID: "id", Value: "value", Boolean: "isBoolean", Options: "options",
		MaxOnly: "maxModeOnly", Variants: "variants", VarMax: "isMaxMode",
		VarDefault: "isDefaultNonMax", Requested: "requestedModel", MaxMode: "maxMode",
		Default: "defaultModelId",
	}) {
		t.Fatalf("models %+v", s.Models)
	}
}
