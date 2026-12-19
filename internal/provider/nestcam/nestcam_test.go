package nestcam

import (
	"testing"

	"github.com/uug-ai/doorbell/internal/google"
)

const cameraTrait = "action.devices.traits.CameraStream"

func TestFromHomeGraph(t *testing.T) {
	devices := []google.Device{
		{ID: "l1", Name: "Hall", Model: "Hue", Traits: []string{"action.devices.traits.OnOff"}},
		{ID: "AVP1", Name: "Front door", Model: "Nest Doorbell (battery)", Traits: []string{cameraTrait}},
		{ID: "AVP2", Name: "Garage", Model: "Nest Cam (wired)", Traits: []string{cameraTrait}},
		{ID: "x1", Name: "Porch", Model: "Arlo", Traits: []string{cameraTrait}},
	}
	cams := FromHomeGraph(devices)
	if len(cams) != 2 || cams[0].ID != "AVP1" || cams[0].Name != "Front door" || !cams[0].Battery || cams[1].ID != "AVP2" || cams[1].Battery {
		t.Fatalf("%+v", cams)
	}
}
